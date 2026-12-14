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
	"github.com/sojinkshibu/go-backend/api/internal/psp"
	"github.com/sojinkshibu/go-backend/payments/walletfunding"
)

func TestConversionRoundsMinorUnits(t *testing.T) {
	minor, ok := convertMinor(25, "0.5")
	if !ok || minor != 13 {
		t.Fatalf("conversion got %d, %t; want 13, true", minor, ok)
	}
}

func TestReadCheckoutJSON(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		contentType string
		status      int
	}{
		{"valid", `{"amount_minor":250,"currency":"usd"}`, "application/json", http.StatusOK},
		{"malformed", `{"amount_minor":}`, "application/json", http.StatusBadRequest},
		{"unknown field", `{"user_id":"other"}`, "application/json", http.StatusBadRequest},
		{"trailing object", `{} {}`, "application/json", http.StatusBadRequest},
		{"oversized", strings.Repeat(" ", 8193) + `{}`, "application/json", http.StatusRequestEntityTooLarge},
		{"unsupported content type", `{}`, "text/plain", http.StatusUnsupportedMediaType},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/api/payments", strings.NewReader(tt.body))
			request.Header.Set("Content-Type", tt.contentType)
			request.Header.Set("X-Wallet-Request", "1")
			response := httptest.NewRecorder()
			var payload checkoutRequest
			if ok := readCheckoutJSON(response, request, &payload); ok != (tt.status == http.StatusOK) {
				t.Fatalf("decode result = %t, status = %d", ok, response.Code)
			}
			if response.Code != tt.status {
				t.Fatalf("HTTP status = %d, want %d", response.Code, tt.status)
			}
			if tt.status != http.StatusOK && response.Header().Get("Content-Type") != "application/problem+json" {
				t.Fatalf("expected an RFC 7807 response, got %s", response.Header().Get("Content-Type"))
			}
		})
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
	p := stripePayments{db: pool, secret: "whsec_placeholder", origin: "http://localhost:8020", funding: walletfunding.New(pool, nil)}
	owner, requestID := uuid.New(), uuid.New()
	intent := "pi_" + requestID.String()
	session := "cs_" + requestID.String()
	refund := "re_" + requestID.String()
	remoteCalls := 0
	checkoutCalls := 0
	statusChecks := 0
	var paymentID uuid.UUID
	p.provider = psp.NewStripe("sk_test_placeholder", &http.Client{Transport: stripeTestTransport(func(r *http.Request) (*http.Response, error) {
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
		case "/v1/checkout/sessions/" + session:
			if r.Method != http.MethodGet {
				return nil, fmt.Errorf("status checks must retrieve the existing checkout")
			}
			statusChecks++
			amount, state := 1200, "paid"
			if statusChecks == 1 {
				state = "unpaid"
			} else if statusChecks == 2 {
				amount = 999
			}
			body = fmt.Sprintf(`{"id":%q,"status":"complete","payment_status":%q,"payment_intent":%q,"amount_total":%d,"currency":"usd","metadata":{"payment_id":%q}}`, session, state, intent, amount, paymentID)
		case "/v1/checkout/sessions/" + session + "_cancel/expire":
			body = fmt.Sprintf(`{"id":%q,"status":"expired"}`, session+"_cancel")
		default:
			return nil, fmt.Errorf("unexpected Stripe path %q", r.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})})

	checkout := httptest.NewRequest(http.MethodPost, "/api/payments", strings.NewReader(fmt.Sprintf(`{"request_id":%q,"currency":"USD","amount_minor":1200}`, requestID)))
	checkout.Header.Set("X-Wallet-Request", "1")
	checkout.Header.Set("Content-Type", "application/json")
	res := httptest.NewRecorder()
	p.checkout(res, checkout, owner)
	if res.Code != 201 {
		t.Fatalf("checkout returned %d: %s", res.Code, res.Body)
	}
	if err := pool.QueryRow(ctx, "SELECT id FROM payments WHERE customer_id=$1", owner).Scan(&paymentID); err != nil {
		t.Fatal(err)
	}
	refresh := httptest.NewRequest(http.MethodPost, "/api/payments/"+paymentID.String()+"/refresh", nil)
	refresh.SetPathValue("id", paymentID.String())
	res = httptest.NewRecorder()
	p.refreshCheckout(res, refresh, uuid.New())
	if res.Code != http.StatusNotFound || statusChecks != 0 {
		t.Fatalf("unrelated user status check returned %d and called Stripe %d times", res.Code, statusChecks)
	}
	for _, expected := range []struct {
		code int
		body string
	}{
		{http.StatusOK, "pending"},
		{http.StatusBadGateway, "did not match"},
		{http.StatusOK, "captured"},
		{http.StatusOK, "captured"},
	} {
		res = httptest.NewRecorder()
		p.refreshCheckout(res, refresh, owner)
		if res.Code != expected.code || !strings.Contains(res.Body.String(), expected.body) {
			t.Fatalf("status check returned %d: %s", res.Code, res.Body)
		}
	}
	if statusChecks != 3 {
		t.Fatalf("expected three Stripe reads with a locally cached terminal state, got %d", statusChecks)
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
	if remoteCalls != 5 {
		t.Fatalf("expected five gateway requests, sent %d", remoteCalls)
	}

	cancelOwner := uuid.New()
	checkout = httptest.NewRequest(http.MethodPost, "/api/payments", strings.NewReader(fmt.Sprintf(`{"request_id":%q,"currency":"USD","amount_minor":1200}`, uuid.New())))
	checkout.Header.Set("X-Wallet-Request", "1")
	checkout.Header.Set("Content-Type", "application/json")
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
	if remoteCalls != 7 {
		t.Fatalf("expected one extra checkout and one cancel, sent %d total requests", remoteCalls)
	}
}
