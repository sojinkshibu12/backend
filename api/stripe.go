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
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sojinkshibu/go-backend/account/logging"
	"github.com/sojinkshibu/go-backend/users/identity"
)

const checkoutScope = "stripe.checkout"
const refundScope = "stripe.full_refund"

type stripePayments struct {
	db                  *pgxpool.Pool
	client              *http.Client
	key, secret, origin string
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

func configurePayments(ctx context.Context, mux *http.ServeMux, auth *identity.Service, origin *url.URL) (func(), error) {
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
	}, key: key, secret: secret, origin: origin.String()}
	mux.HandleFunc("GET /api/payments", auth.Protect(p.list))
	mux.HandleFunc("POST /api/payments", auth.Protect(p.checkout))
	mux.HandleFunc("POST /api/payments/{id}/refund", auth.Protect(p.refund))
	mux.HandleFunc("POST /api/payments/{id}/cancel", auth.Protect(p.cancel))
	mux.HandleFunc("POST /api/payments/{id}/refresh", auth.Protect(p.refreshCheckout))
	mux.HandleFunc("POST /api/webhooks/stripe", p.webhook)
	return pool.Close, nil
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
	writeJSON(w, status, map[string]string{"error": message})
}

func paymentDBError(w http.ResponseWriter, r *http.Request, err error) {
	logging.RequestLogger(r.Context()).Error("payments database operation failed", logging.DatabaseError(err))
	paymentError(w, http.StatusServiceUnavailable, "Payments are temporarily unavailable.")
}

func (p stripePayments) list(w http.ResponseWriter, r *http.Request, owner uuid.UUID) {
	rows, err := p.db.Query(r.Context(), `SELECT p.id, p.amount_minor, p.currency, p.status, p.created_at,
		p.stripe_checkout_url, COALESCE(f.status, '') FROM payments p
		LEFT JOIN refunds f ON f.payment_id=p.id AND f.idempotency_scope=$2
		WHERE p.customer_id=$1 AND p.idempotency_scope=$3 ORDER BY p.created_at DESC, p.id DESC LIMIT 100`, owner, refundScope, checkoutScope)
	if err != nil {
		paymentDBError(w, r, err)
		return
	}
	defer rows.Close()
	type payment struct {
		ID           uuid.UUID `json:"id"`
		Amount       int64     `json:"amount_minor"`
		Currency     string    `json:"currency"`
		Status       string    `json:"status"`
		Created      time.Time `json:"created_at"`
		CheckoutURL  *string   `json:"checkout_url,omitempty"`
		RefundStatus string    `json:"refund_status,omitempty"`
	}
	items := []payment{}
	for rows.Next() {
		var item payment
		if err := rows.Scan(&item.ID, &item.Amount, &item.Currency, &item.Status, &item.Created, &item.CheckoutURL, &item.RefundStatus); err != nil {
			paymentDBError(w, r, err)
			return
		}
		if item.Status != "pending" {
			item.CheckoutURL = nil
		}
		items = append(items, item)
	}
	if rows.Err() != nil {
		paymentDBError(w, r, rows.Err())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"enabled": true, "payments": items})
}

func (p stripePayments) checkout(w http.ResponseWriter, r *http.Request, owner uuid.UUID) {
	var request struct {
		RequestID uuid.UUID `json:"request_id"`
		Amount    int64     `json:"amount_minor"`
		Currency  string    `json:"currency"`
	}
	if !walletJSON(w, r, &request) {
		return
	}
	if request.RequestID == uuid.Nil || !supportedCurrency(request.Currency) || request.Amount < 100 || request.Amount > 1_000_000 {
		paymentError(w, http.StatusBadRequest, "Enter an amount between 1.00 and 10,000.00 in a supported currency.")
		return
	}
	ctx := r.Context()
	key := owner.String() + ":" + request.RequestID.String()
	tx, err := p.db.Begin(ctx)
	if err != nil {
		paymentDBError(w, r, err)
		return
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `INSERT INTO idempotency_keys (scope,key,request_hash,expires_at)
		VALUES ($1,$2,$3,NOW()+interval '1 day') ON CONFLICT (scope,key) DO NOTHING`,
		checkoutScope, key, fmt.Sprintf("%s:%d", request.Currency, request.Amount)); err != nil {
		paymentDBError(w, r, err)
		return
	}
	var id uuid.UUID
	var amount int64
	var currency, status string
	var existing *string
	var created time.Time
	err = tx.QueryRow(ctx, `INSERT INTO payments (customer_id,amount_minor,currency,idempotency_scope,idempotency_key)
		VALUES ($1,$2,$3,$4,$5) ON CONFLICT (idempotency_scope,idempotency_key)
		DO UPDATE SET idempotency_key=EXCLUDED.idempotency_key
		RETURNING id,amount_minor,currency,status,stripe_checkout_url,created_at`,
		owner, request.Amount, request.Currency, checkoutScope, key).Scan(&id, &amount, &currency, &status, &existing, &created)
	if err == nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		paymentDBError(w, r, err)
		return
	}
	if amount != request.Amount || currency != request.Currency || status != "pending" || time.Since(created) >= 23*time.Hour {
		paymentError(w, http.StatusConflict, "This payment request cannot be reused.")
		return
	}
	if existing != nil {
		writeJSON(w, http.StatusOK, map[string]string{"checkout_url": *existing})
		return
	}
	result, err := p.post(ctx, "checkout/sessions", "wallet-checkout-"+id.String(), url.Values{
		"mode": {"payment"}, "success_url": {p.origin + "/?checkout=complete"}, "cancel_url": {p.origin + "/?checkout=cancelled"},
		"payment_method_types[0]": {"card"}, "line_items[0][quantity]": {"1"},
		"line_items[0][price_data][currency]":           {strings.ToLower(currency)},
		"line_items[0][price_data][unit_amount]":        {strconv.FormatInt(amount, 10)},
		"line_items[0][price_data][product_data][name]": {"Wallet portal payment"},
		"client_reference_id":                           {id.String()}, "metadata[payment_id]": {id.String()},
	})
	if err != nil || !validCheckoutURL(result.URL) {
		paymentError(w, http.StatusBadGateway, "Stripe Checkout is unavailable for this request. Retry the same payment.")
		return
	}
	_, err = p.db.Exec(ctx, `UPDATE payments SET stripe_session_id=$2,stripe_checkout_url=$3 WHERE id=$1`, id, result.ID, result.URL)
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
		writeJSON(w, http.StatusOK, map[string]string{"status": status})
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
	if err == nil {
		err = p.db.QueryRow(ctx, `SELECT status FROM payments WHERE id=$1`, id).Scan(&status)
	}
	if err != nil {
		paymentDBError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": status})
}

func (p stripePayments) recordCapturedCheckout(ctx context.Context, checkout stripeObject, id uuid.UUID) error {
	_, err := p.db.Exec(ctx, `UPDATE payments SET status='captured',stripe_session_id=$2,
		stripe_intent_id=$3,stripe_checkout_url=NULL WHERE id=$1 AND idempotency_scope=$4
		AND amount_minor=$5 AND currency=$6 AND status IN ('pending','captured')
		AND (stripe_session_id IS NULL OR stripe_session_id=$2)
		AND (stripe_intent_id IS NULL OR stripe_intent_id=$3)`,
		id, checkout.ID, checkout.PaymentIntent, checkoutScope, checkout.AmountTotal, strings.ToUpper(checkout.Currency))
	return err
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
		WHERE id=$1 AND stripe_session_id=$2 AND status IN ('pending','canceled')`, id, *sessionID)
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
	var intent, currency string
	var amount int64
	err = p.db.QueryRow(ctx, `SELECT stripe_intent_id, amount_minor, currency FROM payments
		WHERE id=$1 AND customer_id=$2 AND idempotency_scope=$3 AND status='captured' AND stripe_intent_id IS NOT NULL`,
		id, owner, checkoutScope).Scan(&intent, &amount, &currency)
	if errors.Is(err, pgx.ErrNoRows) {
		paymentError(w, http.StatusNotFound, "Captured payment not found.")
		return
	}
	if err != nil {
		paymentDBError(w, r, err)
		return
	}
	key := id.String()
	tx, err := p.db.Begin(ctx)
	if err != nil {
		paymentDBError(w, r, err)
		return
	}
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, `INSERT INTO idempotency_keys (scope,key,request_hash,expires_at)
		VALUES ($1,$2,$2,NOW()+interval '1 day') ON CONFLICT (scope,key) DO NOTHING`, refundScope, key)
	var refundID uuid.UUID
	var status string
	var stripeID *string
	var created time.Time
	if err == nil {
		err = tx.QueryRow(ctx, `INSERT INTO refunds (payment_id,amount_minor,currency,idempotency_scope,idempotency_key)
			VALUES ($1,$2,$3,$4,$5) ON CONFLICT (idempotency_scope,idempotency_key)
			DO UPDATE SET idempotency_key=EXCLUDED.idempotency_key RETURNING id,status,stripe_refund_id,created_at`,
			id, amount, currency, refundScope, key).Scan(&refundID, &status, &stripeID, &created)
	}
	if err == nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		paymentDBError(w, r, err)
		return
	}
	if stripeID != nil {
		writeJSON(w, http.StatusOK, map[string]string{"status": status})
		return
	}
	if time.Since(created) >= 23*time.Hour {
		paymentError(w, http.StatusConflict, "This refund needs reconciliation before it can be retried.")
		return
	}
	result, err := p.post(ctx, "refunds", "wallet-refund-"+refundID.String(), url.Values{
		"payment_intent": {intent}, "amount": {strconv.FormatInt(amount, 10)}, "metadata[refund_id]": {refundID.String()},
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
	err := p.db.QueryRow(ctx, `UPDATE refunds f SET stripe_refund_id=$1,
		status=CASE WHEN f.status='pending' THEN $2 ELSE f.status END
		FROM payments p WHERE f.id=$3 AND f.idempotency_scope=$4 AND p.id=f.payment_id
		AND p.stripe_intent_id=$5 AND f.amount_minor=$6 AND f.currency=$7
		AND (f.stripe_refund_id IS NULL OR f.stripe_refund_id=$1) RETURNING f.status`,
		object.ID, status, id, refundScope, object.PaymentIntent, object.Amount, strings.ToUpper(object.Currency)).Scan(&status)
	return status, err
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
