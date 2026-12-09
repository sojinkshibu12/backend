//go:build integration

package httpapi

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sojinkshibu/go-backend/payments/internal/transactions"
	"github.com/sojinkshibu/go-backend/payments/servicetoken"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
)

func paymentDatabase(t *testing.T) *pgxpool.Pool {
	t.Helper()
	container, err := postgres.Run(t.Context(), "postgres:17-alpine",
		postgres.WithDatabase("payments_test"), postgres.WithUsername("payments_test"),
		postgres.WithPassword("payments_test"), postgres.BasicWaitStrategies())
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
	dsn, err := container.ConnectionString(t.Context(), "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	files, err := filepath.Glob("../../db/migrations/*.sql")
	if err != nil || len(files) == 0 {
		t.Fatal("payments migrations not found")
	}
	for _, name := range files {
		content, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		up, _, ok := strings.Cut(string(content), "-- +goose Down")
		if !ok {
			t.Fatalf("missing Down marker in %s", name)
		}
		if _, err := pool.Exec(t.Context(), up); err != nil {
			t.Fatalf("apply %s: %v", name, err)
		}
	}
	return pool
}

func TestPaymentCRUDPostgres(t *testing.T) {
	pool := paymentDatabase(t)
	seed, public, err := servicetoken.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	signer, err := servicetoken.NewSigner(seed)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := servicetoken.NewVerifier(public)
	if err != nil {
		t.Fatal(err)
	}
	handler := New(transactions.New(pool), verifier, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	alice, bob := uuid.New(), uuid.New()
	const collection = "/api/payments"
	request := func(method, path, body, key string, owner uuid.UUID) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-User-ID", alice.String())
		if key != "" {
			r.Header.Set("Idempotency-Key", key)
		}
		if owner != uuid.Nil {
			token, err := signer.Issue(owner, method, r.URL.Path, time.Now())
			if err != nil {
				t.Error(err)
			}
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	assertStatus := func(w *httptest.ResponseRecorder, status int) {
		t.Helper()
		if w.Code != status {
			t.Fatalf("HTTP %d, want %d: %s", w.Code, status, w.Body)
		}
		if status >= 400 {
			var details problemDetails
			if w.Header().Get("Content-Type") != "application/problem+json" ||
				json.Unmarshal(w.Body.Bytes(), &details) != nil || details.Status != status || details.Type != "about:blank" {
				t.Fatal("response is not a problem document")
			}
		}
	}
	readPayment := func(w *httptest.ResponseRecorder, status int) paymentResponse {
		t.Helper()
		assertStatus(w, status)
		var payment paymentResponse
		if json.Unmarshal(w.Body.Bytes(), &payment) != nil || payment.ID == uuid.Nil {
			t.Fatal("invalid payment response")
		}
		return payment
	}
	assertStatus(request("GET", "/readyz", "", "", uuid.Nil), 200)
	assertStatus(request("GET", collection, "", "", uuid.Nil), 401)
	assertStatus(request("POST", collection, `{"amount_minor":0,"currency":"USD"}`, "", alice), 400)
	assertStatus(request("POST", collection, `{"amount_minor":250,"currency":"USD","customer_id":"unexpected"}`, "", alice), 400)
	assertStatus(request("GET", collection+"?cursor=invalid", "", "", alice), 400)
	const input = `{"amount_minor":250,"currency":"USD","description":"first"}`
	// Concurrent requests with one key create one resource, which both requests can read.
	concurrent := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { concurrent <- request("POST", collection, input, "cart-123", alice) }()
	}
	a, b := <-concurrent, <-concurrent
	if a.Code == 200 {
		a, b = b, a
	}
	payment := readPayment(a, 201)
	replayed := readPayment(b, 200)
	if payment.ID != replayed.ID || a.Header().Get("Location") != collection+"/"+payment.ID.String() || payment.Status != "pending" {
		t.Fatal("idempotency did not return the original payment")
	}
	path := collection + "/" + payment.ID.String()
	assertStatus(request("POST", collection, `{"amount_minor":255,"currency":"USD"}`, "cart-123", alice), 409)
	_ = readPayment(request("POST", collection, input, "cart-123", bob), 201)
	assertStatus(request("GET", path, "", "", bob), 404)
	assertStatus(request("PATCH", path, `{"description":"other user"}`, "", bob), 404)
	assertStatus(request("DELETE", path, "", "", bob), 404)
	edited := readPayment(request("PATCH", path, `{"description":"updated"}`, "", alice), 200)
	if edited.Description != "updated" {
		t.Fatal("description was not updated")
	}
	assertStatus(request("DELETE", path, "", "", alice), 204)
	assertStatus(request("DELETE", path, "", "", alice), 204)
	if got := readPayment(request("GET", path, "", "", alice), 200); got.Status != "canceled" {
		t.Fatal("payment was not canceled")
	}
	assertStatus(request("PATCH", path, `{"description":"after cancel"}`, "", alice), 409)
	another := readPayment(request("POST", collection, input, "", alice), 201)
	now := time.Now().UTC()
	if _, err := pool.Exec(t.Context(), `UPDATE payments SET created_at=$1 WHERE id IN ($2,$3)`, now, payment.ID, another.ID); err != nil {
		t.Fatal(err)
	}
	var page historyResponse
	w := request("GET", collection+"?limit=1", "", "", alice)
	assertStatus(w, 200)
	if json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Payments) != 1 || page.NextCursor == "" {
		t.Fatal("first history page is invalid")
	}
	first := page.Payments[0].ID
	w = request("GET", collection+"?limit=1&cursor="+url.QueryEscape(page.NextCursor), "", "", alice)
	assertStatus(w, 200)
	page = historyResponse{}
	if json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Payments) != 1 || page.Payments[0].ID == first || page.NextCursor != "" {
		t.Fatal("keyset pagination duplicated a payment or crossed ownership boundaries")
	}
	var events int
	if err := pool.QueryRow(t.Context(), `SELECT COUNT(*) FROM payment_events WHERE payment_id=$1`, payment.ID).Scan(&events); err != nil || events != 2 {
		t.Fatalf("expected a created and a canceled event, got %d: %v", events, err)
	}
}
