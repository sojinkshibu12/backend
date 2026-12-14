package psp

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sojinkshibu/go-backend/payments/domain"
	"github.com/sony/gobreaker/v2"
)

func stripeFixture(t *testing.T, handler http.HandlerFunc) *Stripe {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return newStripe("sk_test_fixture", server.Client(), server.URL, callPolicy{time.Second, 70 * time.Millisecond, time.Millisecond},
		gobreaker.Settings{Timeout: 25 * time.Millisecond, ReadyToTrip: func(c gobreaker.Counts) bool { return c.ConsecutiveFailures >= 3 }})
}

func checkoutFixture() CheckoutRequest {
	return CheckoutRequest{
		Key: "order-key", PaymentID: "order_1", Description: "Test order",
		SuccessURL: "https://wallet.example/success", CancelURL: "https://wallet.example/cancel",
		Money: domain.Money{Minor: 1200, Currency: "USD"}, ManualCapture: true,
	}
}

func TestStripeHostedPaymentLifecycle(t *testing.T) {
	var requests atomic.Int32
	adapter := stripeFixture(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer sk_test_fixture" {
			t.Error("missing SDK authorization header")
		}
		if r.Method == http.MethodPost && r.Header.Get("Idempotency-Key") == "" {
			t.Error("missing mutation idempotency key")
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/checkout/sessions":
			if err := r.ParseForm(); err != nil {
				t.Error(err)
			}
			if r.Form.Get("line_items[0][price_data][unit_amount]") != "1200" ||
				r.Form.Get("payment_intent_data[capture_method]") != "manual" ||
				r.Form.Get("payment_intent_data[metadata][payment_id]") != "order_1" ||
				r.Form.Get("payment_method_types[0]") != "card" ||
				r.Form.Get("success_url") != "https://wallet.example/success" {
				t.Errorf("unexpected hosted checkout parameters: %v", r.Form)
			}
			for key := range r.Form {
				if strings.HasPrefix(key, "card[") || strings.HasPrefix(key, "payment_method_data[") {
					t.Errorf("unexpected card input %q", key)
				}
			}
			io.WriteString(w, `{"id":"cs_test_order","url":"https://checkout.stripe.com/c/pay/example"}`)
		case "GET /v1/checkout/sessions/cs_test_order":
			io.WriteString(w, `{"id":"cs_test_order","status":"complete","payment_status":"unpaid","payment_intent":"pi_order","amount_total":1200,"currency":"usd","metadata":{"payment_id":"order_1"}}`)
		case "GET /v1/payment_intents/pi_order":
			io.WriteString(w, `{"id":"pi_order","amount":1200,"amount_capturable":1200,"currency":"usd","status":"requires_capture","metadata":{"payment_id":"order_1"}}`)
		case "POST /v1/payment_intents/pi_order/capture":
			io.WriteString(w, `{"id":"pi_order","amount":1200,"amount_received":1200,"currency":"usd","status":"succeeded","metadata":{"payment_id":"order_1"}}`)
		case "POST /v1/payment_intents/pi_other/cancel":
			io.WriteString(w, `{"id":"pi_other","amount":1200,"currency":"usd","status":"canceled"}`)
		case "POST /v1/checkout/sessions/cs_open/expire":
			io.WriteString(w, `{"id":"cs_open","status":"expired"}`)
		case "POST /v1/refunds", "GET /v1/refunds/re_order":
			if r.Method == http.MethodPost && (r.FormValue("amount") != "1200" ||
				r.FormValue("payment_intent") != "pi_order" || r.FormValue("metadata[refund_id]") != "refund_1") {
				t.Error("unexpected refund parameters")
			}
			io.WriteString(w, `{"id":"re_order","amount":1200,"currency":"usd","payment_intent":"pi_order","status":"succeeded"}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	ctx := t.Context()
	created, err := adapter.CreateCheckout(ctx, checkoutFixture())
	if err != nil || created.ID != "cs_test_order" || !ValidCheckoutURL(created.URL) {
		t.Fatalf("checkout = %+v, %v", created, err)
	}
	found, err := adapter.GetPayment(ctx, Reference{CheckoutSession, created.ID})
	if err != nil || !found.Checkout.Complete || found.Checkout.Paid || found.Checkout.Money != checkoutFixture().Money {
		t.Fatalf("checkout status = %+v, %v", found, err)
	}
	authorized, err := adapter.Authorize(ctx, found.Checkout.PaymentID)
	if err != nil || authorized.State != Authorized || authorized.Reference != "order_1" {
		t.Fatalf("authorization = %+v, %v", authorized, err)
	}
	captured, err := adapter.Capture(ctx, authorized.ID, "capture-key")
	if err != nil || captured.State != Captured {
		t.Fatalf("capture = %+v, %v", captured, err)
	}
	canceled, err := adapter.Cancel(ctx, Reference{PaymentIntent, "pi_other"}, "cancel-key")
	if err != nil || canceled.Payment.State != Canceled {
		t.Fatalf("payment cancel = %+v, %v", canceled, err)
	}
	expired, err := adapter.Cancel(ctx, Reference{CheckoutSession, "cs_open"}, "expire-key")
	if err != nil || !expired.Checkout.Expired {
		t.Fatalf("checkout cancel = %+v, %v", expired, err)
	}
	refund, err := adapter.Refund(ctx, RefundRequest{"refund-key", "refund_1", captured.ID, 1200})
	if err != nil || refund.Status != "succeeded" {
		t.Fatalf("refund = %+v, %v", refund, err)
	}
	read, err := adapter.GetPayment(ctx, Reference{RefundRecord, refund.ID})
	if err != nil || read.Refund != refund {
		t.Fatalf("refund status = %+v, %v", read, err)
	}
	if _, err := adapter.Capture(ctx, authorized.ID, ""); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("unkeyed capture error = %v", err)
	}
	if _, err := adapter.GetPayment(ctx, Reference{CheckoutSession, "cs_valid/../../refunds"}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("bad resource error = %v", err)
	}
	if requests.Load() != 8 {
		t.Fatalf("unexpected request count %d", requests.Load())
	}
}

func TestStripeRetriesOnlyKeyedTransientFailures(t *testing.T) {
	var requests atomic.Int32
	adapter := stripeFixture(t, func(w http.ResponseWriter, r *http.Request) {
		count := requests.Add(1)
		if r.Method == http.MethodGet || count == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, "an upstream proxy returned a non-JSON 500")
			return
		}
		if r.Header.Get("Idempotency-Key") != "order-key" {
			t.Errorf("retry key = %q", r.Header.Get("Idempotency-Key"))
		}
		io.WriteString(w, `{"id":"cs_test_order","url":"https://checkout.stripe.com/c/pay/example"}`)
	})
	if _, err := adapter.CreateCheckout(t.Context(), checkoutFixture()); err != nil || requests.Load() != 2 {
		t.Fatalf("keyed call contacted provider %d times, error %v", requests.Load(), err)
	}
	if _, err := adapter.GetPayment(t.Context(), Reference{CheckoutSession, "cs_test_order"}); !errors.Is(err, ErrUnavailable) || requests.Load() != 3 {
		t.Fatalf("read contacted provider %d times, error %v", requests.Load(), err)
	}
}

func TestStripeProviderFailures(t *testing.T) {
	tests := []struct {
		name, body string
		status     int
		retryAfter string
		keyed      bool
		slow       bool
		want       error
		attempts   int32
	}{
		{name: "slow read", slow: true, want: ErrTimeout, attempts: 1},
		{name: "keyed timeouts", slow: true, keyed: true, want: ErrTimeout, attempts: 3},
		{name: "malformed body", status: 200, body: `{"id":`, keyed: true, want: ErrInvalidResponse, attempts: 1},
		{name: "missing id", status: 200, body: `{}`, want: ErrInvalidResponse, attempts: 1},
		{name: "oversized body", status: 200, body: strings.Repeat(" ", 256<<10) + `{}`, want: ErrInvalidResponse, attempts: 1},
		{name: "card declined", status: 402, body: `{"error":{"type":"card_error","message":"provider-private text"}}`, keyed: true, want: ErrDeclined, attempts: 1},
		{name: "rate limited", status: 429, retryAfter: "30", keyed: true, want: ErrRateLimited, attempts: 1},
		{name: "credentials", status: 401, body: `{"error":{"type":"invalid_request_error","message":"provider-private text"}}`, want: ErrUnauthorized, attempts: 1},
		{name: "wrong mode", status: 200, body: `{"id":"cs_test_order","livemode":true}`, want: ErrInvalidResponse, attempts: 1},
		{name: "redirect blocked", status: 302, want: ErrInvalidResponse, attempts: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var requests atomic.Int32
			adapter := stripeFixture(t, func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if tt.slow {
					io.Copy(io.Discard, r.Body)
					select {
					case <-r.Context().Done():
					case <-time.After(time.Second):
					}
					return
				}
				w.Header().Set("Retry-After", tt.retryAfter)
				if tt.status == 302 {
					w.Header().Set("Location", "/redirect-target")
				}
				w.WriteHeader(tt.status)
				io.WriteString(w, tt.body)
			})
			var err error
			if tt.keyed {
				_, err = adapter.CreateCheckout(t.Context(), checkoutFixture())
			} else {
				_, err = adapter.GetPayment(t.Context(), Reference{CheckoutSession, "cs_test_order"})
			}
			if !errors.Is(err, tt.want) || strings.Contains(err.Error(), "provider-private") || requests.Load() != tt.attempts {
				t.Fatalf("error = %v, attempts = %d (want %v, %d)", err, requests.Load(), tt.want, tt.attempts)
			}
		})
	}
}

func TestStripeCircuitOpensAndRecovers(t *testing.T) {
	var requests atomic.Int32
	adapter := stripeFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) <= 3 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		io.WriteString(w, `{"id":"cs_test_order"}`)
	})
	adapter.breaker = gobreaker.NewCircuitBreaker[Result](gobreaker.Settings{Timeout: 250 * time.Millisecond,
		ReadyToTrip: func(c gobreaker.Counts) bool { return c.ConsecutiveFailures >= 3 }})
	ctx := t.Context()
	ref := Reference{CheckoutSession, "cs_test_order"}
	for range 4 {
		if _, err := adapter.GetPayment(ctx, ref); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("expected provider unavailable, got %v", err)
		}
	}
	if requests.Load() != 3 {
		t.Fatalf("open circuit contacted provider %d times", requests.Load())
	}
	time.Sleep(260 * time.Millisecond)
	if _, err := adapter.GetPayment(ctx, ref); err != nil || requests.Load() != 4 {
		t.Fatalf("provider recovery = %v, attempts = %d", err, requests.Load())
	}
}
