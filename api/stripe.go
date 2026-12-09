package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	accountservice "github.com/sojinkshibu/go-backend/account/account"
	"github.com/sojinkshibu/go-backend/account/logging"
	transactionservice "github.com/sojinkshibu/go-backend/account/transaction"
	"github.com/sojinkshibu/go-backend/payments/domain"
	"github.com/sojinkshibu/go-backend/payments/walletfunding"
	"github.com/sojinkshibu/go-backend/users/identity"
)

const checkoutScope = "stripe.checkout"
const refundScope = "stripe.full_refund"

type stripePayments struct {
	db                  *pgxpool.Pool
	client              *http.Client
	key, secret, origin string
	walletEnabled       bool
	wallets             *accountservice.Service
	funding             *walletfunding.Store
}

type stripeObject struct {
	ID            string            `json:"id"`
	URL           string            `json:"url"`
	Status        string            `json:"status"`
	PaymentStatus string            `json:"payment_status"`
	PaymentIntent string            `json:"payment_intent"`
	Amount        int64             `json:"amount"`
	AmountTotal   int64             `json:"amount_total"`
	Currency      string            `json:"currency"`
	Metadata      map[string]string `json:"metadata"`
}

func configurePayments(ctx context.Context, mux *http.ServeMux, auth *identity.Service, origin *url.URL,
	accounts *accountservice.Service, ledger *transactionservice.Service, logger *slog.Logger) (func(), error) {
	key := strings.TrimSpace(os.Getenv("STRIPE_SECRET_KEY"))
	secret := strings.TrimSpace(os.Getenv("STRIPE_WEBHOOK_SECRET"))
	if key == "" && secret == "" {
		mux.HandleFunc("GET /api/payments", auth.Protect(func(w http.ResponseWriter, _ *http.Request, _ uuid.UUID) {
			writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "payments": []any{}})
		}))
		return func() {}, nil
	}
	kind := strings.TrimPrefix(strings.TrimPrefix(key, "sk_"), "rk_")
	if kind == key || !strings.HasPrefix(secret, "whsec_") ||
		(!strings.HasPrefix(kind, "test_") && !(strings.HasPrefix(kind, "live_") && origin.Scheme == "https")) {
		return nil, errors.New("supply a Stripe test key and webhook secret, or a live key with an HTTPS APP_ORIGIN")
	}
	pool, err := pgxpool.New(ctx, env("PAYMENTS_DATABASE_URL", "postgres://payments_service:payments_password@localhost:5433/payments?sslmode=disable"))
	if err != nil {
		return nil, errors.New("could not configure payments database pool")
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, errors.New("could not reach payments database")
	}
	p := stripePayments{db: pool, client: &http.Client{
		Timeout:       8 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, key: key, secret: secret, origin: origin.String(), wallets: accounts,
		walletEnabled: strings.HasPrefix(kind, "test_"),
		funding:       walletfunding.New(pool, stripeLedger{ledger: ledger})}
	mux.HandleFunc("GET /api/payments", auth.Protect(p.list))
	mux.HandleFunc("POST /api/payments", auth.Protect(p.checkout))
	mux.HandleFunc("POST /api/payments/{id}/refund", auth.Protect(p.refund))
	mux.HandleFunc("POST /api/payments/{id}/cancel", auth.Protect(p.cancel))
	mux.HandleFunc("POST /api/payments/{id}/refresh", auth.Protect(p.refreshCheckout))
	mux.HandleFunc("POST /api/webhooks/stripe", p.webhook)
	workerCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if p.walletEnabled {
			p.runFunding(workerCtx, logger)
		}
	}()
	return func() { stop(); <-done; pool.Close() }, nil
}

func (p stripePayments) post(ctx context.Context, endpoint, idempotency string, values url.Values) (stripeObject, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.stripe.com/v1/"+endpoint, strings.NewReader(values.Encode()))
	if err != nil {
		return stripeObject{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Idempotency-Key", idempotency)
	return p.do(req)
}

func (p stripePayments) do(req *http.Request) (stripeObject, error) {
	var result stripeObject
	req.SetBasicAuth(p.key, "")
	resp, err := p.client.Do(req)
	if err != nil {
		return result, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return result, fmt.Errorf("Stripe returned HTTP %d", resp.StatusCode)
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 128<<10)).Decode(&result)
	if err == nil && result.ID == "" {
		err = errors.New("Stripe returned a response without an ID")
	}
	return result, err
}

func paymentError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Type   string `json:"type"`
		Title  string `json:"title"`
		Status int    `json:"status"`
		Detail string `json:"detail"`
		Error  string `json:"error"`
	}{"about:blank", http.StatusText(status), status, message, message})
}

func paymentDBError(w http.ResponseWriter, r *http.Request, err error) {
	logging.RequestLogger(r.Context()).Error("payments database operation failed", logging.DatabaseError(err))
	paymentError(w, http.StatusServiceUnavailable, "Payments are temporarily unavailable.")
}

func (p stripePayments) list(w http.ResponseWriter, r *http.Request, owner uuid.UUID) {
	query := r.URL.Query()
	limit := 20
	if query.Has("limit") {
		value, err := strconv.Atoi(query.Get("limit"))
		if err != nil || value < 1 || value > 100 {
			paymentError(w, http.StatusBadRequest, "Limit must be an integer from 1 through 100.")
			return
		}
		limit = value
	}
	var before *walletfunding.Cursor
	if query.Has("cursor") {
		var err error
		before, err = walletfunding.ParseCursor(query.Get("cursor"))
		if err != nil {
			paymentError(w, http.StatusBadRequest, "Cursor must be the next_cursor from a payment history response.")
			return
		}
	}
	records, next, err := p.funding.History(r.Context(), owner, before, limit)
	if err != nil {
		paymentDBError(w, r, err)
		return
	}
	type payment struct {
		ID             uuid.UUID  `json:"id"`
		Amount         int64      `json:"amount_minor"`
		Currency       string     `json:"currency"`
		Status         string     `json:"status"`
		Created        time.Time  `json:"created_at"`
		CheckoutURL    *string    `json:"checkout_url,omitempty"`
		RefundStatus   string     `json:"refund_status,omitempty"`
		AccountID      *uuid.UUID `json:"account_id,omitempty"`
		WalletCredited bool       `json:"wallet_credited"`
		RefundIssue    string     `json:"refund_issue,omitempty"`
		WalletRestored bool       `json:"wallet_restored"`
	}
	items := make([]payment, 0, len(records))
	for _, record := range records {
		item := payment{ID: record.ID, Amount: record.Money.Minor, Currency: string(record.Money.Currency),
			Status: string(record.Status), Created: record.CreatedAt, CheckoutURL: record.URL, RefundStatus: record.RefundStatus,
			AccountID: record.WalletID, WalletCredited: record.Credited, RefundIssue: record.RefundIssue, WalletRestored: record.Restored}
		if item.Status != "pending" {
			item.CheckoutURL = nil
		}
		items = append(items, item)
	}
	result := map[string]any{"enabled": true, "wallet_enabled": p.walletEnabled, "payments": items}
	if next != nil {
		result["next_cursor"] = next.Encode()
	}
	writeJSON(w, http.StatusOK, result)
}

type checkoutRequest struct {
	RequestID uuid.UUID  `json:"request_id"`
	Amount    int64      `json:"amount_minor"`
	Currency  string     `json:"currency"`
	AccountID *uuid.UUID `json:"account_id,omitempty"`
}

func (p stripePayments) checkout(w http.ResponseWriter, r *http.Request, owner uuid.UUID) {
	var request checkoutRequest
	if !readCheckoutJSON(w, r, &request) {
		return
	}
	money, err := domain.NewMoney(request.Amount, request.Currency)
	if err != nil || request.RequestID == uuid.Nil || !supportedCurrency(request.Currency) || money.Minor < 100 || money.Minor > 1_000_000 {
		paymentError(w, http.StatusBadRequest, "Enter an amount between 1.00 and 10,000.00 in a supported currency.")
		return
	}
	ctx := r.Context()
	if request.AccountID != nil {
		if !p.walletEnabled {
			paymentError(w, http.StatusConflict, "Wallet top-ups require Stripe test mode.")
			return
		}
		if !p.checkFundingWallet(w, r, owner, *request.AccountID, request.Currency) {
			return
		}
	}
	stored, err := p.funding.Checkout(ctx, owner, request.RequestID, money, request.AccountID)
	if err != nil {
		paymentDBError(w, r, err)
		return
	}
	if stored.Money != money || !sameWallet(stored.WalletID, request.AccountID) ||
		stored.Status != domain.Pending || time.Since(stored.CreatedAt) >= 23*time.Hour {
		paymentError(w, http.StatusConflict, "This payment request cannot be reused.")
		return
	}
	if stored.URL != nil {
		writeJSON(w, http.StatusOK, map[string]string{"checkout_url": *stored.URL})
		return
	}
	id := stored.ID
	product := "Wallet portal payment"
	if stored.WalletID != nil {
		product = "Ledgerline wallet top-up"
	}
	result, err := p.post(ctx, "checkout/sessions", "wallet-checkout-"+id.String(), url.Values{
		"mode": {"payment"}, "success_url": {p.origin + "/?checkout=complete&payment=" + id.String()}, "cancel_url": {p.origin + "/?checkout=cancelled"},
		"payment_method_types[0]": {"card"}, "line_items[0][quantity]": {"1"},
		"line_items[0][price_data][currency]":           {strings.ToLower(string(money.Currency))},
		"line_items[0][price_data][unit_amount]":        {strconv.FormatInt(money.Minor, 10)},
		"line_items[0][price_data][product_data][name]": {product},
		"client_reference_id":                           {id.String()}, "metadata[payment_id]": {id.String()},
	})
	if err != nil || !validCheckoutURL(result.URL) {
		paymentError(w, http.StatusBadGateway, "Stripe Checkout is unavailable for this request. Retry the same payment.")
		return
	}
	_, err = p.db.Exec(ctx, `UPDATE payments SET stripe_session_id=$3,stripe_checkout_url=$4
		WHERE id=$1 AND customer_id=$2 AND status='pending' AND (stripe_session_id IS NULL OR stripe_session_id=$3)`, id, owner, result.ID, result.URL)
	if err != nil {
		paymentDBError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"checkout_url": result.URL})
}

func validCheckoutURL(raw string) bool {
	target, err := url.Parse(raw)
	return err == nil && target.Scheme == "https" && target.Host == "checkout.stripe.com" && target.User == nil
}

func (p stripePayments) refreshCheckout(w http.ResponseWriter, r *http.Request, owner uuid.UUID) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		paymentError(w, http.StatusNotFound, "Payment not found.")
		return
	}
	ctx := r.Context()
	var sessionID *string
	var status, currency string
	var amount int64
	err = p.db.QueryRow(ctx, `SELECT stripe_session_id,status,currency,amount_minor FROM payments
		WHERE id=$1 AND customer_id=$2 AND idempotency_scope=$3`, id, owner, checkoutScope).
		Scan(&sessionID, &status, &currency, &amount)
	if errors.Is(err, pgx.ErrNoRows) {
		paymentError(w, http.StatusNotFound, "Payment not found.")
		return
	}
	if err != nil {
		paymentDBError(w, r, err)
		return
	}
	if status != "pending" || sessionID == nil {
		p.writeCheckoutStatus(w, r, owner, id)
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.stripe.com/v1/checkout/sessions/"+url.PathEscape(*sessionID), nil)
	if err != nil {
		paymentError(w, http.StatusBadGateway, "Stripe checkout details are unavailable.")
		return
	}
	checkout, err := p.do(req)
	if err != nil {
		paymentError(w, http.StatusBadGateway, "Stripe could not confirm this checkout. Check that it belongs to the configured Stripe sandbox.")
		return
	}
	if checkout.ID != *sessionID || checkout.Metadata["payment_id"] != id.String() ||
		checkout.AmountTotal != amount || !strings.EqualFold(checkout.Currency, currency) {
		logging.RequestLogger(ctx).Warn("Stripe checkout details did not match payment", "payment_id", id)
		paymentError(w, http.StatusBadGateway, "Stripe returned details that did not match this checkout.")
		return
	}
	if checkout.PaymentStatus == "paid" && checkout.PaymentIntent != "" {
		err = p.recordCapturedCheckout(ctx, checkout, id)
	} else if checkout.Status == "expired" {
		err = p.recordExpiredCheckout(ctx, checkout, id)
	}
	if err != nil {
		paymentDBError(w, r, err)
		return
	}
	p.writeCheckoutStatus(w, r, owner, id)
}

func (p stripePayments) recordCapturedCheckout(ctx context.Context, checkout stripeObject, id uuid.UUID) error {
	money, err := domain.NewMoney(checkout.AmountTotal, strings.ToUpper(checkout.Currency))
	if err != nil {
		return nil
	}
	return p.funding.Capture(ctx, id, checkout.ID, checkout.PaymentIntent, money, p.walletEnabled)
}

func (p stripePayments) recordExpiredCheckout(ctx context.Context, checkout stripeObject, id uuid.UUID) error {
	_, err := p.db.Exec(ctx, `UPDATE payments SET status='canceled',stripe_checkout_url=NULL
		WHERE id=$1 AND idempotency_scope=$2 AND status='pending'
		AND (stripe_session_id IS NULL OR stripe_session_id=$3)`, id, checkoutScope, checkout.ID)
	return err
}

func (p stripePayments) cancel(w http.ResponseWriter, r *http.Request, owner uuid.UUID) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		paymentError(w, http.StatusNotFound, "Payment not found.")
		return
	}
	ctx := r.Context()
	var sessionID *string
	var status string
	err = p.db.QueryRow(ctx, `SELECT stripe_session_id,status FROM payments
		WHERE id=$1 AND customer_id=$2 AND idempotency_scope=$3`, id, owner, checkoutScope).Scan(&sessionID, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		paymentError(w, http.StatusNotFound, "Payment not found.")
		return
	}
	if err != nil {
		paymentDBError(w, r, err)
		return
	}
	if status == "canceled" {
		writeJSON(w, http.StatusOK, map[string]string{"status": status})
		return
	}
	if status != "pending" || sessionID == nil {
		paymentError(w, http.StatusConflict, "Only an open checkout can be canceled.")
		return
	}
	result, err := p.post(ctx, "checkout/sessions/"+url.PathEscape(*sessionID)+"/expire", "wallet-cancel-"+id.String(), nil)
	if err != nil || result.ID != *sessionID || result.Status != "expired" {
		paymentError(w, http.StatusConflict, "Stripe could not confirm cancellation. Refresh the payment status.")
		return
	}
	tag, err := p.db.Exec(ctx, `UPDATE payments SET status='canceled',stripe_checkout_url=NULL
		WHERE id=$1 AND stripe_session_id=$2 AND customer_id=$3 AND status IN ('pending','canceled')`, id, *sessionID, owner)
	if err != nil {
		paymentDBError(w, r, err)
		return
	}
	if tag.RowsAffected() != 1 {
		paymentError(w, http.StatusConflict, "Payment status changed. Refresh the payment history.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "canceled"})
}

func (p stripePayments) refund(w http.ResponseWriter, r *http.Request, owner uuid.UUID) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		paymentError(w, http.StatusNotFound, "Payment not found.")
		return
	}
	ctx := r.Context()
	intent, err := p.funding.RequestRefund(ctx, owner, id, p.walletEnabled)
	switch {
	case errors.Is(err, walletfunding.ErrNotFound):
		paymentError(w, http.StatusNotFound, "Captured payment not found.")
		return
	case errors.Is(err, walletfunding.ErrCreditPending):
		paymentError(w, http.StatusConflict, "The wallet top-up must be credited in Stripe test mode before it can be refunded.")
		return
	case err != nil:
		paymentDBError(w, r, err)
		return
	}
	refundID, status := intent.ID, intent.Status
	if intent.WalletFunded {
		status, err := p.processWalletRefund(ctx, refundID, true)
		switch {
		case errors.Is(err, walletfunding.ErrInsufficientFunds):
			paymentError(w, http.StatusUnprocessableEntity, "Your wallet needs enough available funds to cover this refund.")
		case errors.Is(err, walletfunding.ErrRefundReview):
			paymentError(w, http.StatusConflict, "This refund requires reconciliation before another attempt.")
		case err != nil:
			paymentError(w, http.StatusBadGateway, "The wallet refund is queued. Check its status again shortly.")
		default:
			writeJSON(w, http.StatusOK, map[string]string{"status": status})
		}
		return
	}
	if intent.StripeID != nil {
		writeJSON(w, http.StatusOK, map[string]string{"status": status})
		return
	}
	if time.Since(intent.CreatedAt) >= 23*time.Hour {
		paymentError(w, http.StatusConflict, "This refund needs reconciliation before it can be retried.")
		return
	}
	result, err := p.post(ctx, "refunds", "wallet-refund-"+refundID.String(), url.Values{
		"payment_intent": {intent.Intent}, "amount": {strconv.FormatInt(intent.Amount, 10)}, "metadata[refund_id]": {refundID.String()},
	})
	if err != nil {
		paymentError(w, http.StatusBadGateway, "Stripe could not confirm the refund. Retry this same refund.")
		return
	}
	status, err = p.recordRefund(ctx, result, refundID)
	if err != nil {
		paymentDBError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": status})
}

func (p stripePayments) recordRefund(ctx context.Context, object stripeObject, id uuid.UUID) (string, error) {
	status := object.Status
	switch status {
	case "pending", "succeeded", "failed", "canceled":
	default:
		status = "pending"
	}
	return p.funding.RecordRefund(ctx, id, object.ID, object.PaymentIntent, strings.ToUpper(object.Currency), status, object.Amount)
}

func validStripeSignature(secret, header string, body []byte, now time.Time) bool {
	var timestamp string
	for part := range strings.SplitSeq(header, ",") {
		if key, value, found := strings.Cut(strings.TrimSpace(part), "="); found && key == "t" {
			timestamp = value
			break
		}
	}
	seconds, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || seconds < now.Unix()-300 || seconds > now.Unix()+300 {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp + "."))
	mac.Write(body)
	expected := mac.Sum(nil)
	for part := range strings.SplitSeq(header, ",") {
		if key, value, found := strings.Cut(strings.TrimSpace(part), "="); found && key == "v1" {
			if signature, err := hex.DecodeString(value); err == nil && hmac.Equal(expected, signature) {
				return true
			}
		}
	}
	return false
}

func (p stripePayments) webhook(w http.ResponseWriter, r *http.Request) {
	logger := logging.RequestLogger(r.Context())
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 512<<10))
	if err != nil {
		logger.Warn("could not read Stripe webhook body")
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if !validStripeSignature(p.secret, r.Header.Get("Stripe-Signature"), body, time.Now()) {
		logger.Warn("Stripe webhook signature verification failed")
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var event struct {
		Type string `json:"type"`
		Live bool   `json:"livemode"`
		Data struct {
			Object stripeObject `json:"object"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &event) != nil {
		logger.Warn("Stripe webhook payload is invalid")
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if event.Live != strings.Contains(p.key, "_live_") {
		logger.Warn("Stripe webhook mode does not match the configured API key")
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	object := event.Data.Object
	ctx := r.Context()
	switch event.Type {
	case "checkout.session.completed", "checkout.session.async_payment_succeeded", "checkout.session.expired":
		id, parseErr := uuid.Parse(object.Metadata["payment_id"])
		switch {
		case parseErr != nil || object.ID == "":
		case event.Type == "checkout.session.expired":
			err = p.recordExpiredCheckout(ctx, object, id)
		case object.PaymentStatus == "paid" && object.PaymentIntent != "":
			err = p.recordCapturedCheckout(ctx, object, id)
		}
	case "refund.created", "refund.updated", "refund.failed":
		if id, parseErr := uuid.Parse(object.Metadata["refund_id"]); parseErr == nil && object.ID != "" {
			_, err = p.recordRefund(ctx, object, id)
			if errors.Is(err, pgx.ErrNoRows) {
				err = nil
			}
		}
	}
	if err != nil {
		paymentDBError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
