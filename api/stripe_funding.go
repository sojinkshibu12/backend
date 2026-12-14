package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	accountservice "github.com/sojinkshibu/go-backend/account/account"
	"github.com/sojinkshibu/go-backend/account/logging"
	transactionservice "github.com/sojinkshibu/go-backend/account/transaction"
	"github.com/sojinkshibu/go-backend/api/internal/psp"
	"github.com/sojinkshibu/go-backend/payments/walletfunding"
)

type stripeLedger struct{ ledger *transactionservice.Service }

func (l stripeLedger) ApplyWalletFunding(ctx context.Context, op string, record, owner, wallet uuid.UUID, currency string, amount int64) (uuid.UUID, error) {
	id, err := l.ledger.ApplyWalletFunding(ctx, op, record, owner, wallet, currency, amount)
	if errors.Is(err, transactionservice.ErrInsufficientFunds) {
		err = walletfunding.ErrInsufficientFunds
	}
	return id, err
}

func readCheckoutJSON(w http.ResponseWriter, r *http.Request, dst *checkoutRequest) bool {
	if r.Header.Get("X-Wallet-Request") != "1" && r.Header.Get("Authorization") == "" {
		paymentError(w, http.StatusForbidden, "Missing request header.")
		return false
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		paymentError(w, http.StatusUnsupportedMediaType, "Send an application/json request body.")
		return false
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10))
	decoder.DisallowUnknownFields()
	err = decoder.Decode(dst)
	if err == nil {
		err = decoder.Decode(new(any))
		if err == io.EOF {
			return true
		}
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		paymentError(w, http.StatusRequestEntityTooLarge, "Request body is too large.")
	} else {
		paymentError(w, http.StatusBadRequest, "Send one valid checkout request.")
	}
	return false
}

func sameWallet(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func (p stripePayments) checkFundingWallet(w http.ResponseWriter, r *http.Request, owner, account uuid.UUID, currency string) bool {
	wallet, err := p.wallets.GetOwnedByID(r.Context(), account, owner)
	if errors.Is(err, accountservice.ErrNotFound) {
		paymentError(w, http.StatusNotFound, "Wallet not found.")
		return false
	}
	if err != nil {
		paymentDBError(w, r, err)
		return false
	}
	if wallet.Status != "active" || wallet.AccountType != "customer" || wallet.Currency != currency {
		paymentError(w, http.StatusBadRequest, "Choose an active wallet in the payment currency.")
		return false
	}
	return true
}

func (p stripePayments) writeCheckoutStatus(w http.ResponseWriter, r *http.Request, owner, payment uuid.UUID) {
	ctx := r.Context()
	if p.walletEnabled {
		if err := p.funding.Credit(ctx, owner, payment); err != nil {
			logging.RequestLogger(ctx).Warn("wallet credit will be retried", logging.DatabaseError(err))
		}
	}
	var status string
	var credited bool
	var account *uuid.UUID
	err := p.db.QueryRow(ctx, `SELECT status, wallet_credit_transaction_id IS NOT NULL,wallet_account_id FROM payments
		WHERE id=$1 AND customer_id=$2 AND idempotency_scope='stripe.checkout'`, payment, owner).Scan(&status, &credited, &account)
	if err != nil {
		paymentDBError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": status, "wallet_credited": credited, "account_id": account})
}

func (p stripePayments) reconcileCheckout(w http.ResponseWriter, r *http.Request, checkout psp.Checkout, id uuid.UUID) bool {
	ctx := r.Context()
	if checkout.Expired {
		if err := p.recordExpiredCheckout(ctx, checkout, id); err != nil {
			paymentDBError(w, r, err)
			return false
		}
		return true
	}
	if (!checkout.Complete && !checkout.Paid) || checkout.PaymentID == "" {
		return true
	}
	var manual bool
	err := p.db.QueryRow(ctx, `SELECT stripe_manual_capture FROM payments
		WHERE id=$1 AND idempotency_scope=$2 AND status='pending'
		AND (stripe_session_id IS NULL OR stripe_session_id=$3) AND amount_minor=$4 AND currency=$5`,
		id, checkoutScope, checkout.ID, checkout.Money.Minor, checkout.Money.Currency).Scan(&manual)
	if errors.Is(err, pgx.ErrNoRows) {
		return true
	}
	if err != nil {
		paymentDBError(w, r, err)
		return false
	}
	if manual {
		if !checkout.Complete {
			return true
		}
		if !p.walletEnabled {
			providerError(w, psp.ErrUnavailable, "Wallet capture requires the configured Stripe sandbox.")
			return false
		}
		if err := p.captureAuthorized(ctx, checkout, id); err != nil {
			// A non-2xx webhook response lets Stripe retry after an interrupted capture.
			providerError(w, err, "Stripe has not confirmed capture. Check this payment again shortly.")
			return false
		}
	} else if !checkout.Paid {
		return true
	}
	if err := p.funding.Capture(ctx, id, checkout.ID, checkout.PaymentID, checkout.Money, p.walletEnabled); err != nil {
		paymentDBError(w, r, err)
		return false
	}
	return true
}

func (p stripePayments) captureAuthorized(ctx context.Context, checkout psp.Checkout, id uuid.UUID) error {
	payment, err := p.provider.Authorize(ctx, checkout.PaymentID)
	if err != nil && !(errors.Is(err, psp.ErrConflict) && payment.State == psp.Captured) {
		return err
	}
	if payment.Reference != id.String() || payment.ID != checkout.PaymentID || payment.Money != checkout.Money {
		return psp.ErrInvalidResponse
	}
	if payment.State == psp.Captured {
		return nil
	}
	payment, err = p.provider.Capture(ctx, checkout.PaymentID, "wallet-capture-"+id.String())
	if err != nil {
		return err
	}
	if payment.Reference != id.String() || payment.ID != checkout.PaymentID || payment.Money != checkout.Money {
		return psp.ErrInvalidResponse
	}
	if payment.State != psp.Captured {
		return psp.ErrConflict
	}
	return nil
}

func (p stripePayments) processWalletRefund(ctx context.Context, id uuid.UUID, retry bool) (string, error) {
	attempt, err := p.funding.PrepareRefund(ctx, id, retry)
	if err != nil || !attempt.ContactStripe {
		return attempt.Status, err
	}
	var result psp.Refund
	if attempt.StripeID == nil {
		result, err = p.provider.Refund(ctx, psp.RefundRequest{
			Key: "wallet-refund-" + id.String(), RefundID: id.String(), PaymentID: attempt.Intent, Amount: attempt.Amount,
		})
	} else {
		var details psp.Result
		details, err = p.provider.GetPayment(ctx, psp.Reference{Resource: psp.RefundRecord, ID: *attempt.StripeID})
		result = details.Refund
	}
	if err != nil {
		return attempt.Status, err
	}
	status, err := p.recordRefund(ctx, result, id)
	if err == nil && (status == "failed" || status == "canceled") {
		_, err = p.funding.PrepareRefund(ctx, id, true)
	}
	return status, err
}

func (p stripePayments) runFunding(ctx context.Context, logger *slog.Logger) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	logger = logger.With("component", "wallet-funding")
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.applyFundingJobs(ctx, logger)
		}
	}
}

func (p stripePayments) applyFundingJobs(ctx context.Context, logger *slog.Logger) {
	credits, err := p.funding.DueCredits(ctx)
	if err != nil && ctx.Err() == nil {
		logger.Error("could not list wallet credits", logging.DatabaseError(err))
	}
	for _, credit := range credits {
		job, cancel := context.WithTimeout(ctx, 10*time.Second)
		if err := p.funding.Credit(job, credit.Owner, credit.ID); err != nil && ctx.Err() == nil {
			logger.Warn("wallet credit will be retried", "payment_id", credit.ID, logging.DatabaseError(err))
		}
		cancel()
	}
	refunds, err := p.funding.DueRefunds(ctx)
	if err != nil && ctx.Err() == nil {
		logger.Error("could not list wallet refunds", logging.DatabaseError(err))
	}
	for _, id := range refunds {
		job, cancel := context.WithTimeout(ctx, 12*time.Second)
		_, err := p.processWalletRefund(job, id, false)
		if err != nil && !errors.Is(err, walletfunding.ErrInsufficientFunds) && ctx.Err() == nil {
			logger.Warn("wallet refund needs another status check", "refund_id", id, logging.DatabaseError(err))
		}
		cancel()
	}
}
