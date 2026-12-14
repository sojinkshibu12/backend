//go:build integration

package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	accountservice "github.com/sojinkshibu/go-backend/account/account"
	accountrepo "github.com/sojinkshibu/go-backend/account/repository"
	transactionservice "github.com/sojinkshibu/go-backend/account/transaction"
	"github.com/sojinkshibu/go-backend/api/internal/psp"
	"github.com/sojinkshibu/go-backend/payments/walletfunding"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
)

func fundingTestPools(t *testing.T) (*pgxpool.Pool, *pgxpool.Pool) {
	t.Helper()
	ctx := t.Context()
	container, err := postgres.Run(ctx, "postgres:17-alpine", postgres.WithDatabase("payment_test"),
		postgres.WithUsername("funding_test"), postgres.WithPassword("funding_test"), postgres.BasicWaitStrategies())
	if container != nil {
		t.Cleanup(func() {
			if err := testcontainers.TerminateContainer(container); err != nil {
				t.Error(err)
			}
		})
	}
	if err != nil {
		t.Fatal(err)
	}
	dsn, err := container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	payments, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(payments.Close)
	if _, err := payments.Exec(ctx, "CREATE DATABASE ledger_test"); err != nil {
		t.Fatal(err)
	}
	ledgerURL, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	ledgerURL.Path = "/ledger_test"
	ledger, err := pgxpool.New(ctx, ledgerURL.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ledger.Close)
	for directory, pool := range map[string]*pgxpool.Pool{"../payments/db/migrations": payments, "../account/db/migrations": ledger} {
		paths, err := filepath.Glob(directory + "/*.sql")
		if err != nil || len(paths) == 0 {
			t.Fatalf("migrations missing in %s", directory)
		}
		for _, path := range paths {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			up, _, ok := strings.Cut(string(raw), "-- +goose Down")
			if !ok {
				t.Fatalf("missing down marker in %s", path)
			}
			if _, err := pool.Exec(ctx, up); err != nil {
				t.Fatalf("apply %s: %v", path, err)
			}
		}
	}
	return payments, ledger
}

func TestStripeWalletFundingPostgres(t *testing.T) {
	payments, ledgerDB := fundingTestPools(t)
	ctx := t.Context()
	repo := accountrepo.New(ledgerDB)
	accounts := accountservice.New(repo.Queries(), repo)
	ledger := transactionservice.New(repo.Queries(), repo)
	owner := uuid.New()
	wallet, err := accounts.CreateForUser(ctx, owner, "INR", "Test wallet")
	if err != nil {
		t.Fatal(err)
	}
	foreignOwner := uuid.New()
	foreign, err := accounts.CreateForUser(ctx, foreignOwner, "INR", "Foreign wallet")
	if err != nil {
		t.Fatal(err)
	}
	eur, err := accounts.CreateForUser(ctx, owner, "EUR", "Second currency")
	if err != nil {
		t.Fatal(err)
	}
	p := stripePayments{
		db: payments, secret: "whsec_fixture", origin: "http://localhost:8020",
		walletEnabled: true, wallets: accounts, funding: walletfunding.New(payments, stripeLedger{ledger: ledger}),
	}
	const amount int64 = 2500
	refundCalls := 0
	refundStatus := "failed"
	var manualID string
	captureCalls := 0
	authorizationReference := ""
	manualCaptured := false
	p.provider = psp.NewStripe("sk_test_fixture", &http.Client{Transport: stripeTestTransport(func(r *http.Request) (*http.Response, error) {
		if err := r.ParseForm(); err != nil {
			return nil, err
		}
		var response string
		switch r.URL.Path {
		case "/v1/checkout/sessions":
			id := r.FormValue("metadata[payment_id]")
			if id == "" {
				return nil, fmt.Errorf("missing payment metadata")
			}
			if r.Form.Get("payment_intent_data[capture_method]") == "manual" {
				manualID = id
			}
			response = fmt.Sprintf(`{"id":"cs_%s","url":"https://checkout.stripe.com/c/pay/example"}`, id)
		case "/v1/payment_intents/pi_" + manualID:
			response = fmt.Sprintf(`{"id":"pi_%s","amount":2500,"amount_capturable":2500,"currency":"inr","status":"requires_capture","metadata":{"payment_id":%q}}`,
				manualID, authorizationReference)
			if manualCaptured {
				response = fmt.Sprintf(`{"id":"pi_%s","amount":2500,"amount_received":2500,"currency":"inr","status":"succeeded","metadata":{"payment_id":%q}}`,
					manualID, authorizationReference)
			}
		case "/v1/payment_intents/pi_" + manualID + "/capture":
			captureCalls++
			if r.Header.Get("Idempotency-Key") != "wallet-capture-"+manualID {
				return nil, fmt.Errorf("incorrect capture key")
			}
			manualCaptured = true
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"id":`))}, nil
		case "/v1/refunds":
			refundCalls++
			intent, id := r.FormValue("payment_intent"), r.FormValue("metadata[refund_id]")
			response = fmt.Sprintf(`{"id":"re_%s","payment_intent":%q,"amount":2500,"currency":"inr","status":%q}`, id, intent, refundStatus)
		default:
			return nil, fmt.Errorf("unexpected Stripe path %s", r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(response))}, nil
	})})
	balance := func(want int64) {
		t.Helper()
		got, err := repo.Queries().GetAccountBalance(ctx, wallet.ID)
		if err != nil || got.AvailableBalance != want {
			t.Fatalf("available balance = %d, want %d: %v", got.AvailableBalance, want, err)
		}
	}
	assertCode := func(w *httptest.ResponseRecorder, want int) {
		t.Helper()
		if w.Code != want {
			t.Fatalf("HTTP %d, want %d: %s", w.Code, want, w.Body)
		}
		if want >= 400 && w.Header().Get("Content-Type") != "application/problem+json" {
			t.Fatal("expected a problem document")
		}
	}
	checkout := func(owner, account, key uuid.UUID, currency string, want int) uuid.UUID {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/payments", strings.NewReader(fmt.Sprintf(
			`{"request_id":%q,"amount_minor":%d,"currency":%q,"account_id":%q}`, key, amount, currency, account)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Wallet-Request", "1")
		w := httptest.NewRecorder()
		p.checkout(w, req, owner)
		assertCode(w, want)
		if want >= 400 {
			return uuid.Nil
		}
		var id uuid.UUID
		if err := payments.QueryRow(ctx, `SELECT id FROM payments WHERE customer_id=$1 AND idempotency_key=$2`,
			owner, owner.String()+":"+key.String()).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	deliverWithStatus := func(payment uuid.UUID, paid, correct bool, want int) {
		t.Helper()
		status := "unpaid"
		if paid {
			status = "paid"
		}
		total := amount
		if !correct {
			total++
		}
		payload := fmt.Sprintf(`{"type":"checkout.session.completed","livemode":false,"data":{"object":{"id":"cs_%s","payment_status":%q,"payment_intent":"pi_%s","amount_total":%d,"currency":"inr","metadata":{"payment_id":%q}}}}`,
			payment, status, payment, total, payment)
		ts := time.Now().Unix()
		mac := hmac.New(sha256.New, []byte(p.secret))
		fmt.Fprintf(mac, "%d.%s", ts, payload)
		req := httptest.NewRequest("POST", "/api/webhooks/stripe", strings.NewReader(payload))
		req.Header.Set("Stripe-Signature", fmt.Sprintf("t=%d,v1=%s", ts, hex.EncodeToString(mac.Sum(nil))))
		w := httptest.NewRecorder()
		p.webhook(w, req)
		assertCode(w, want)
	}
	deliver := func(payment uuid.UUID, paid, correct bool) { deliverWithStatus(payment, paid, correct, 204) }
	testLogger := slog.New(slog.NewTextHandler(io.Discard, nil))
	runJobs := func() { p.applyFundingJobs(ctx, testLogger) }
	refund := func(owner, payment uuid.UUID, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/payments/"+payment.String()+"/refund", nil)
		req.SetPathValue("id", payment.String())
		w := httptest.NewRecorder()
		p.refund(w, req, owner)
		assertCode(w, want)
		return w
	}

	checkout(owner, foreign.ID, uuid.New(), "INR", 404)
	checkout(owner, wallet.ID, uuid.New(), "EUR", 400)
	key := uuid.New()
	first := checkout(owner, wallet.ID, key, "INR", 201)
	if checkout(owner, wallet.ID, key, "INR", 200) != first {
		t.Fatal("checkout replay changed payment ID")
	}
	checkout(owner, eur.ID, key, "EUR", 409)
	deliver(first, false, true)
	deliver(first, true, false)
	runJobs()
	balance(0)
	deliver(first, true, true)
	// Simulate a process exit after the ledger commit but before the payment records it.
	if _, err := ledger.ApplyWalletFunding(ctx, "credit", first, owner, wallet.ID, "INR", amount); err != nil {
		t.Fatal(err)
	}
	runJobs()
	deliver(first, true, true)
	runJobs()
	balance(amount)
	refund(foreignOwner, first, 404)

	move := func(kind string, number int64) {
		t.Helper()
		_, err := ledger.Post(ctx, transactionservice.Input{ReferenceID: uuid.NewString(), OwnerID: owner,
			AccountID: wallet.ID, Type: kind, Currency: "INR", AmountMinor: number})
		if err != nil {
			t.Fatal(err)
		}
	}
	move("withdrawal", 1000)
	refund(owner, first, 422)
	if refundCalls != 0 {
		t.Fatal("refund reached Stripe without sufficient wallet funds")
	}
	balance(1500)
	move("deposit", 1000)
	if w := refund(owner, first, 200); !bytes.Contains(w.Body.Bytes(), []byte("failed")) {
		t.Fatal("expected verified failed refund")
	}
	balance(amount)
	runJobs()
	balance(amount)

	second := checkout(owner, wallet.ID, uuid.New(), "INR", 201)
	deliver(second, true, true)
	runJobs()
	balance(2 * amount)
	refundStatus = "succeeded"
	refund(owner, second, 200)
	refund(owner, second, 200)
	runJobs()
	balance(amount)
	if refundCalls != 2 {
		t.Fatalf("expected one request to Stripe per refund, got %d", refundCalls)
	}

	history := func(who uuid.UUID, query string) map[string]json.RawMessage {
		t.Helper()
		w := httptest.NewRecorder()
		p.list(w, httptest.NewRequest("GET", "/api/payments"+query, nil), who)
		assertCode(w, 200)
		var data map[string]json.RawMessage
		if err := json.Unmarshal(w.Body.Bytes(), &data); err != nil {
			t.Fatal(err)
		}
		return data
	}
	firstPage := history(owner, "?limit=1")
	var cursor string
	if err := json.Unmarshal(firstPage["next_cursor"], &cursor); err != nil || cursor == "" {
		t.Fatal("expected next history cursor")
	}
	secondPage := history(owner, "?limit=1&cursor="+url.QueryEscape(cursor))
	if !bytes.Contains(firstPage["payments"], []byte(second.String())) ||
		!bytes.Contains(secondPage["payments"], []byte(first.String())) ||
		string(history(foreignOwner, "")["payments"]) != "[]" {
		t.Fatal("history pagination lost a payment or crossed ownership")
	}

	p.manualCapture = true
	manual := checkout(owner, wallet.ID, uuid.New(), "INR", 201)
	if manualID != manual.String() {
		t.Fatal("manual capture mode did not reach Stripe")
	}
	p.manualCapture = false // Stored policy also applies after a configuration change.
	authorizationReference = first.String()
	deliverWithStatus(manual, false, true, 502)
	runJobs()
	balance(amount)
	if captureCalls != 0 {
		t.Fatal("captured an authorization for a different payment")
	}
	authorizationReference = manual.String()
	// Stripe captured the PaymentIntent but its response could not be decoded.
	deliverWithStatus(manual, false, true, 502)
	runJobs()
	balance(amount)
	deliver(manual, false, true)
	deliver(manual, false, true)
	runJobs()
	balance(2 * amount)
	if captureCalls != 1 {
		t.Fatalf("expected one capture, got %d", captureCalls)
	}
}
