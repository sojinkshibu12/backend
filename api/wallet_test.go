package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestWalletSessionExpiry(t *testing.T) {
	session := sessions{key: []byte("a test signing key with thirty-two bytes")}
	user := uuid.New()
	now := time.Now().Truncate(time.Second)
	jwt := session.issue(user, now)
	if id := session.verify(jwt, now.Add(time.Minute)); id != user {
		t.Fatalf("valid token resolved to %v", id)
	}
	if id := session.verify(jwt, now.Add(sessionDuration)); id != uuid.Nil {
		t.Fatal("accepted an expired token")
	}
	wrongKey := sessions{key: []byte("a different test signing key with enough bytes")}
	if id := wrongKey.verify(jwt, now); id != uuid.Nil {
		t.Fatal("accepted a token signed with the wrong key")
	}
}

func TestConversionRoundsMinorUnits(t *testing.T) {
	minor, ok := convertMinor(25, "0.5")
	if !ok || minor != 13 {
		t.Fatalf("conversion got %d, %t; want 13, true", minor, ok)
	}
}

type stripeTestTransport func(*http.Request) (*http.Response, error)

func (f stripeTestTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestStripeCheckoutAndRefundWithDatabase(t *testing.T) {
	dsn := os.Getenv("PAYMENTS_DATABASE_URL")
	if dsn == "" {
		t.Skip("set PAYMENTS_DATABASE_URL and apply payments migrations")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	p := stripePayments{db: pool, key: "sk_test_placeholder", secret: "whsec_placeholder", origin: "http://localhost:8080"}
	owner, requestID := uuid.New(), uuid.New()
	intent := "pi_" + requestID.String()
	session := "cs_" + requestID.String()
	refund := "re_" + requestID.String()
	remoteCalls := 0
	checkoutCalls := 0
	p.client = &http.Client{Transport: stripeTestTransport(func(r *http.Request) (*http.Response, error) {
		remoteCalls++
		if err := r.ParseForm(); err != nil {
			return nil, err
		}
		var body string
		switch r.URL.Path {
		case "/v1/checkout/sessions":
			if r.FormValue("line_items[0][price_data][unit_amount]") != "1200" || r.Header.Get("Idempotency-Key") == "" {
				return nil, fmt.Errorf("invalid checkout request")
			}
			checkoutCalls++
			sessionID := session
			if checkoutCalls == 2 {
				sessionID += "_cancel"
			}
			body = fmt.Sprintf(`{"id":%q,"url":"https://checkout.stripe.com/c/pay/example"}`, sessionID)
		case "/v1/refunds":
			if r.FormValue("payment_intent") != intent || r.FormValue("amount") != "1200" {
				return nil, fmt.Errorf("invalid refund request")
			}
			body = fmt.Sprintf(`{"id":%q,"amount":1200,"currency":"usd","payment_intent":%q,"status":"succeeded"}`, refund, intent)
		case "/v1/checkout/sessions/" + session + "_cancel/expire":
			body = fmt.Sprintf(`{"id":%q,"status":"expired"}`, session+"_cancel")
		default:
			return nil, fmt.Errorf("unexpected Stripe path %q", r.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}

	checkout := httptest.NewRequest(http.MethodPost, "/api/payments", strings.NewReader(fmt.Sprintf(`{"request_id":%q,"currency":"USD","amount_minor":1200}`, requestID)))
	checkout.Header.Set("X-Wallet-Request", "1")
	res := httptest.NewRecorder()
	p.checkout(res, checkout, owner)
	if res.Code != 201 {
		t.Fatalf("checkout returned %d: %s", res.Code, res.Body)
	}
	var paymentID uuid.UUID
	if err := pool.QueryRow(ctx, "SELECT id FROM payments WHERE customer_id=$1", owner).Scan(&paymentID); err != nil {
		t.Fatal(err)
	}
	payload := fmt.Sprintf(`{"type":"checkout.session.completed","livemode":false,"data":{"object":{"id":%q,"payment_status":"paid","payment_intent":%q,"amount_total":1200,"currency":"usd","metadata":{"payment_id":%q}}}}`, session, intent, paymentID)
	event := httptest.NewRequest(http.MethodPost, "/api/webhooks/stripe", strings.NewReader(payload))
	ts := time.Now().Unix()
	mac := hmac.New(sha256.New, []byte(p.secret))
	fmt.Fprintf(mac, "%d.%s", ts, payload)
	event.Header.Set("Stripe-Signature", fmt.Sprintf("t=%d,v1=%s", ts, hex.EncodeToString(mac.Sum(nil))))
	res = httptest.NewRecorder()
	p.webhook(res, event)
	if res.Code != 204 {
		t.Fatalf("webhook returned %d: %s", res.Code, res.Body)
	}
	refundRequest := httptest.NewRequest(http.MethodPost, "/api/payments/"+paymentID.String()+"/refund", nil)
	refundRequest.SetPathValue("id", paymentID.String())
	res = httptest.NewRecorder()
	p.refund(res, refundRequest, uuid.New())
	if res.Code != 404 {
		t.Fatalf("unrelated user refund returned %d", res.Code)
	}
	for range 2 {
		res = httptest.NewRecorder()
		p.refund(res, refundRequest, owner)
		if res.Code != 200 || !strings.Contains(res.Body.String(), "succeeded") {
			t.Fatalf("refund returned %d: %s", res.Code, res.Body)
		}
	}
	if remoteCalls != 2 {
		t.Fatalf("expected one checkout and one refund request, sent %d", remoteCalls)
	}

	cancelOwner := uuid.New()
	checkout = httptest.NewRequest(http.MethodPost, "/api/payments", strings.NewReader(fmt.Sprintf(`{"request_id":%q,"currency":"USD","amount_minor":1200}`, uuid.New())))
	checkout.Header.Set("X-Wallet-Request", "1")
	res = httptest.NewRecorder()
	p.checkout(res, checkout, cancelOwner)
	if res.Code != 201 {
		t.Fatalf("second checkout returned %d: %s", res.Code, res.Body)
	}
	if err := pool.QueryRow(ctx, "SELECT id FROM payments WHERE customer_id=$1", cancelOwner).Scan(&paymentID); err != nil {
		t.Fatal(err)
	}
	cancelRequest := httptest.NewRequest(http.MethodPost, "/api/payments/"+paymentID.String()+"/cancel", nil)
	cancelRequest.SetPathValue("id", paymentID.String())
	for range 2 {
		res = httptest.NewRecorder()
		p.cancel(res, cancelRequest, cancelOwner)
		if res.Code != 200 || !strings.Contains(res.Body.String(), "canceled") {
			t.Fatalf("cancel returned %d: %s", res.Code, res.Body)
		}
	}
	if remoteCalls != 4 {
		t.Fatalf("expected one extra checkout and one cancel, sent %d total requests", remoteCalls)
	}
}
