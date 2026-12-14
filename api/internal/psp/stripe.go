package psp

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/sojinkshibu/go-backend/payments/domain"
	"github.com/sony/gobreaker/v2"
	stripe "github.com/stripe/stripe-go/v84"
)

type Stripe struct {
	client  *stripe.Client
	breaker *gobreaker.CircuitBreaker[Result]
	live    bool
	policy  callPolicy
}

type callPolicy struct {
	total, attempt, backoff time.Duration
}

func NewStripe(key string, client *http.Client) *Stripe {
	return newStripe(key, client, "https://api.stripe.com", callPolicy{7 * time.Second, 2 * time.Second, 100 * time.Millisecond},
		gobreaker.Settings{Name: "stripe", Interval: time.Minute, Timeout: 30 * time.Second,
			ReadyToTrip: func(c gobreaker.Counts) bool { return c.ConsecutiveFailures >= 5 }})
}

func newStripe(key string, client *http.Client, endpoint string, policy callPolicy, breaker gobreaker.Settings) *Stripe {
	bounded := *client
	bounded.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	bounded.Transport = providerTransport{client.Transport}
	sdk := stripe.NewClient(key, stripe.WithBackends(stripe.NewBackendsWithConfig(&stripe.BackendConfig{
		HTTPClient: &bounded, URL: stripe.String(endpoint), MaxNetworkRetries: stripe.Int64(0),
		EnableTelemetry: stripe.Bool(false), LeveledLogger: &stripe.LeveledLogger{Level: stripe.LevelNull},
	})))
	breaker.IsExcluded = func(err error) bool { return errors.Is(err, context.Canceled) }
	breaker.IsSuccessful = func(err error) bool { return !transient(err) && !errors.Is(err, ErrInvalidResponse) }
	return &Stripe{client: sdk, breaker: gobreaker.NewCircuitBreaker[Result](breaker), live: strings.HasPrefix(key, "sk_live_") ||
		strings.HasPrefix(key, "rk_live_"), policy: policy}
}

var _ Provider = (*Stripe)(nil)

type providerTransport struct{ base http.RoundTripper }

func (t providerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	resp, err := base.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	switch {
	case resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests:
		resp.Body.Close()
		kind := ErrUnavailable
		if resp.StatusCode == http.StatusTooManyRequests {
			kind = ErrRateLimited
		}
		return nil, upstreamFailure{kind, resp.Header.Get("Stripe-Should-Retry") == "false" ||
			resp.Header.Get("Retry-After") != ""}
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		resp.Body.Close()
		return nil, ErrInvalidResponse
	default:
		resp.Body = http.MaxBytesReader(nil, resp.Body, 256<<10)
		return resp, nil
	}
}

type upstreamFailure struct {
	kind    error
	noRetry bool
}

func (e upstreamFailure) Error() string { return e.kind.Error() }
func (e upstreamFailure) Unwrap() error { return e.kind }

func transient(err error) bool {
	return errors.Is(err, ErrTimeout) || errors.Is(err, ErrUnavailable) || errors.Is(err, ErrRateLimited)
}

func domainError(err error) error {
	var failure upstreamFailure
	var apiError *stripe.Error
	var transportError *url.Error
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return ErrTimeout
	case errors.Is(err, ErrInvalidResponse), errors.As(err, &failure):
		if failure.kind != nil {
			return failure
		}
		return ErrInvalidResponse
	case errors.As(err, &apiError):
		switch apiError.HTTPStatusCode {
		case 401, 403:
			return ErrUnauthorized
		case 402:
			return ErrDeclined
		case 404:
			return ErrNotFound
		case 409:
			return ErrConflict
		case 400:
			if apiError.Code == "payment_intent_unexpected_state" || apiError.Type == stripe.ErrorTypeIdempotency {
				return ErrConflict
			}
			return ErrInvalidRequest
		default:
			return ErrInvalidResponse
		}
	case errors.As(err, &transportError):
		if transportError.Timeout() {
			return ErrTimeout
		}
		return ErrUnavailable
	default:
		return ErrInvalidResponse
	}
}

func (s *Stripe) call(ctx context.Context, key string, fn func(context.Context) (Result, error)) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, s.policy.total)
	defer cancel()
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return Result{}, domainError(err)
		}
		value, err := s.breaker.Execute(func() (Result, error) {
			callCtx, stop := context.WithTimeout(ctx, s.policy.attempt)
			defer stop()
			value, err := fn(callCtx)
			return value, domainError(err)
		})
		if errors.Is(err, gobreaker.ErrOpenState) || errors.Is(err, gobreaker.ErrTooManyRequests) {
			return Result{}, ErrUnavailable
		}
		var failure upstreamFailure
		if key == "" || attempt == 2 || !transient(err) || (errors.As(err, &failure) && failure.noRetry) {
			return value, err
		}
		timer := time.NewTimer(s.policy.backoff << attempt)
		select {
		case <-ctx.Done():
			timer.Stop()
			return Result{}, domainError(ctx.Err())
		case <-timer.C:
		}
	}
}

var safeToken = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,200}$`)

func validID(id, prefix string) bool {
	return strings.HasPrefix(id, prefix) && len(id) > len(prefix) && safeToken.MatchString(id)
}

func (s *Stripe) CreateCheckout(ctx context.Context, r CheckoutRequest) (Checkout, error) {
	if !safeToken.MatchString(r.Key) || !safeToken.MatchString(r.PaymentID) || r.Money.Minor <= 0 {
		return Checkout{}, ErrInvalidRequest
	}
	if _, err := domain.ParseCurrency(string(r.Money.Currency)); err != nil {
		return Checkout{}, ErrInvalidRequest
	}
	params := &stripe.CheckoutSessionCreateParams{
		Mode: stripe.String("payment"), SuccessURL: &r.SuccessURL, CancelURL: &r.CancelURL,
		ClientReferenceID: &r.PaymentID, Metadata: map[string]string{"payment_id": r.PaymentID},
		PaymentMethodTypes: stripe.StringSlice([]string{"card"}),
		LineItems: []*stripe.CheckoutSessionCreateLineItemParams{{
			Quantity: stripe.Int64(1),
			PriceData: &stripe.CheckoutSessionCreateLineItemPriceDataParams{
				Currency: stripe.String(strings.ToLower(string(r.Money.Currency))), UnitAmount: &r.Money.Minor,
				ProductData: &stripe.CheckoutSessionCreateLineItemPriceDataProductDataParams{Name: &r.Description},
			},
		}},
	}
	if r.ManualCapture {
		params.PaymentIntentData = &stripe.CheckoutSessionCreatePaymentIntentDataParams{
			CaptureMethod: stripe.String("manual"), Metadata: map[string]string{"payment_id": r.PaymentID},
		}
	}
	params.SetIdempotencyKey(r.Key)
	result, err := s.call(ctx, r.Key, func(ctx context.Context) (Result, error) {
		item, err := s.client.V1CheckoutSessions.Create(ctx, params)
		if err != nil {
			return Result{}, err
		}
		out, err := s.checkout(item, "")
		if err == nil && !ValidCheckoutURL(out.Checkout.URL) {
			err = ErrInvalidResponse
		}
		return out, err
	})
	return result.Checkout, err
}

func ValidCheckoutURL(raw string) bool {
	target, err := url.Parse(raw)
	return err == nil && target.Scheme == "https" && target.Host == "checkout.stripe.com" && target.User == nil
}

func (s *Stripe) checkout(item *stripe.CheckoutSession, expected string) (Result, error) {
	if !validID(item.ID, "cs_") || (expected != "" && item.ID != expected) || item.Livemode != s.live {
		return Result{}, ErrInvalidResponse
	}
	checkout := Checkout{ID: item.ID, URL: item.URL, Reference: item.Metadata["payment_id"],
		Money:    domain.Money{Minor: item.AmountTotal, Currency: domain.Currency(strings.ToUpper(string(item.Currency)))},
		Complete: item.Status == "complete", Paid: item.PaymentStatus == "paid", Expired: item.Status == "expired"}
	if item.PaymentIntent != nil {
		if !validID(item.PaymentIntent.ID, "pi_") {
			return Result{}, ErrInvalidResponse
		}
		checkout.PaymentID = item.PaymentIntent.ID
	}
	return Result{Checkout: checkout}, nil
}

func (s *Stripe) payment(item *stripe.PaymentIntent, expected string) (Result, error) {
	money, err := domain.NewMoney(item.Amount, strings.ToUpper(string(item.Currency)))
	if err != nil || item.ID != expected || item.Livemode != s.live {
		return Result{}, ErrInvalidResponse
	}
	states := map[stripe.PaymentIntentStatus]PaymentState{
		"requires_payment_method": AwaitingCustomer, "requires_confirmation": AwaitingCustomer,
		"requires_action": AwaitingCustomer, "requires_capture": Authorized, "processing": Processing,
		"succeeded": Captured, "canceled": Canceled,
	}
	state, ok := states[item.Status]
	if !ok || (state == Captured && item.AmountReceived != money.Minor) ||
		(state == Authorized && item.AmountCapturable != money.Minor) {
		return Result{}, ErrInvalidResponse
	}
	return Result{Payment: Payment{ID: item.ID, Reference: item.Metadata["payment_id"], Money: money, State: state}}, nil
}

func (s *Stripe) Authorize(ctx context.Context, id string) (Payment, error) {
	out, err := s.GetPayment(ctx, Reference{Resource: PaymentIntent, ID: id})
	if err == nil && out.Payment.State != Authorized {
		err = ErrConflict
	}
	return out.Payment, err
}

func (s *Stripe) Capture(ctx context.Context, id, key string) (Payment, error) {
	if !validID(id, "pi_") || !safeToken.MatchString(key) {
		return Payment{}, ErrInvalidRequest
	}
	out, err := s.call(ctx, key, func(ctx context.Context) (Result, error) {
		params := &stripe.PaymentIntentCaptureParams{}
		params.SetIdempotencyKey(key)
		item, err := s.client.V1PaymentIntents.Capture(ctx, id, params)
		if err != nil {
			return Result{}, err
		}
		return s.payment(item, id)
	})
	return out.Payment, err
}

func (s *Stripe) Cancel(ctx context.Context, ref Reference, key string) (Result, error) {
	if !validReference(ref) || ref.Resource == RefundRecord || !safeToken.MatchString(key) {
		return Result{}, ErrInvalidRequest
	}
	return s.call(ctx, key, func(ctx context.Context) (Result, error) {
		if ref.Resource == CheckoutSession {
			params := &stripe.CheckoutSessionExpireParams{}
			params.SetIdempotencyKey(key)
			item, err := s.client.V1CheckoutSessions.Expire(ctx, ref.ID, params)
			if err != nil {
				return Result{}, err
			}
			return s.checkout(item, ref.ID)
		}
		params := &stripe.PaymentIntentCancelParams{}
		params.SetIdempotencyKey(key)
		item, err := s.client.V1PaymentIntents.Cancel(ctx, ref.ID, params)
		if err != nil {
			return Result{}, err
		}
		return s.payment(item, ref.ID)
	})
}

func (s *Stripe) Refund(ctx context.Context, r RefundRequest) (Refund, error) {
	if !safeToken.MatchString(r.Key) || !safeToken.MatchString(r.RefundID) || !validID(r.PaymentID, "pi_") || r.Amount <= 0 {
		return Refund{}, ErrInvalidRequest
	}
	out, err := s.call(ctx, r.Key, func(ctx context.Context) (Result, error) {
		params := &stripe.RefundCreateParams{Amount: &r.Amount, PaymentIntent: &r.PaymentID,
			Metadata: map[string]string{"refund_id": r.RefundID}}
		params.SetIdempotencyKey(r.Key)
		item, err := s.client.V1Refunds.Create(ctx, params)
		if err != nil {
			return Result{}, err
		}
		result, err := stripeRefund(item, "")
		if err == nil && (result.Refund.PaymentID != r.PaymentID || result.Refund.Money.Minor != r.Amount) {
			err = ErrInvalidResponse
		}
		return result, err
	})
	return out.Refund, err
}

func stripeRefund(item *stripe.Refund, expected string) (Result, error) {
	money, err := domain.NewMoney(item.Amount, strings.ToUpper(string(item.Currency)))
	if err != nil || !validID(item.ID, "re_") || (expected != "" && expected != item.ID) ||
		item.PaymentIntent == nil || !validID(item.PaymentIntent.ID, "pi_") || item.Status == "" {
		return Result{}, ErrInvalidResponse
	}
	return Result{Refund: Refund{ID: item.ID, PaymentID: item.PaymentIntent.ID,
		Reference: item.Metadata["refund_id"], Money: money, Status: string(item.Status)}}, nil
}

func validReference(ref Reference) bool {
	switch ref.Resource {
	case CheckoutSession:
		return validID(ref.ID, "cs_")
	case PaymentIntent:
		return validID(ref.ID, "pi_")
	case RefundRecord:
		return validID(ref.ID, "re_")
	default:
		return false
	}
}

func (s *Stripe) GetPayment(ctx context.Context, ref Reference) (Result, error) {
	if !validReference(ref) {
		return Result{}, ErrInvalidRequest
	}
	return s.call(ctx, "", func(ctx context.Context) (Result, error) {
		switch ref.Resource {
		case CheckoutSession:
			item, err := s.client.V1CheckoutSessions.Retrieve(ctx, ref.ID, nil)
			if err != nil {
				return Result{}, err
			}
			return s.checkout(item, ref.ID)
		case PaymentIntent:
			item, err := s.client.V1PaymentIntents.Retrieve(ctx, ref.ID, nil)
			if err != nil {
				return Result{}, err
			}
			return s.payment(item, ref.ID)
		default:
			item, err := s.client.V1Refunds.Retrieve(ctx, ref.ID, nil)
			if err != nil {
				return Result{}, err
			}
			return stripeRefund(item, ref.ID)
		}
	})
}
