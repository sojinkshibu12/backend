package transactions

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sojinkshibu/go-backend/payments/domain"
)

var (
	ErrWalletFunds         = errors.New("the wallet has insufficient funds for this refund")
	ErrWalletRefundReview  = errors.New("the wallet refund requires reconciliation")
	ErrWalletCreditPending = errors.New("the wallet top-up must be credited before it can be refunded")
)

// WalletLedger is implemented by the account ledger. External IDs and operation
// names must identify the same immutable posting on every retry.
type WalletLedger interface {
	ApplyWalletFunding(context.Context, string, uuid.UUID, uuid.UUID, uuid.UUID, string, int64) (uuid.UUID, error)
}

type WalletFunding struct {
	db     *pgxpool.Pool
	ledger WalletLedger
}

func NewWalletFunding(db *pgxpool.Pool, ledger WalletLedger) *WalletFunding {
	return &WalletFunding{db: db, ledger: ledger}
}

type StripeCheckout struct {
	ID            uuid.UUID
	Money         domain.Money
	Status        domain.PaymentStatus
	URL           *string
	WalletID      *uuid.UUID
	CreatedAt     time.Time
	ManualCapture bool
}

// Checkout records a stable, owner-scoped intent before contacting Stripe.
func (s *WalletFunding) Checkout(ctx context.Context, owner, requestID uuid.UUID, money domain.Money, wallet *uuid.UUID, manual bool) (StripeCheckout, error) {
	var result StripeCheckout
	key := owner.String() + ":" + requestID.String()
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO idempotency_keys (scope,key,request_hash,expires_at)
			VALUES ('stripe.checkout',$1,$1,NOW()+interval '1 day') ON CONFLICT (scope,key) DO NOTHING`, key); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO payments (customer_id,amount_minor,currency,idempotency_scope,idempotency_key,wallet_account_id,stripe_manual_capture)
			VALUES ($1,$2,$3,'stripe.checkout',$4,$5,$6) ON CONFLICT (idempotency_scope,idempotency_key)
			DO UPDATE SET idempotency_key=EXCLUDED.idempotency_key WHERE payments.customer_id=EXCLUDED.customer_id
			RETURNING id,amount_minor,currency,status,stripe_checkout_url,wallet_account_id,created_at,stripe_manual_capture`,
			owner, money.Minor, money.Currency, key, wallet, manual).Scan(&result.ID, &result.Money.Minor, &result.Money.Currency,
			&result.Status, &result.URL, &result.WalletID, &result.CreatedAt, &result.ManualCapture)
	})
	return result, err
}

type StripeHistoryItem struct {
	StripeCheckout
	RefundStatus string
	RefundIssue  string
	Credited     bool
	Restored     bool
}

func (s *WalletFunding) History(ctx context.Context, owner uuid.UUID, before *Cursor, limit int) ([]StripeHistoryItem, *Cursor, error) {
	var date *time.Time
	var id *uuid.UUID
	if before != nil {
		date, id = &before.CreatedAt, &before.ID
	}
	records, err := s.db.Query(ctx, `SELECT p.id,p.amount_minor,p.currency,p.status,p.created_at,p.stripe_checkout_url,
		p.wallet_account_id,p.wallet_credit_transaction_id IS NOT NULL,COALESCE(f.status,''),
		COALESCE(f.wallet_refund_issue,''),f.wallet_restore_transaction_id IS NOT NULL
		FROM payments p LEFT JOIN refunds f ON f.payment_id=p.id AND f.idempotency_scope='stripe.full_refund'
		WHERE p.customer_id=$1 AND p.idempotency_scope='stripe.checkout'
		AND ($2::timestamptz IS NULL OR (p.created_at,p.id)<($2::timestamptz,$3::uuid))
		ORDER BY p.created_at DESC,p.id DESC LIMIT $4`, owner, date, id, limit+1)
	if err != nil {
		return nil, nil, err
	}
	defer records.Close()
	var items []StripeHistoryItem
	for records.Next() {
		var item StripeHistoryItem
		if err := records.Scan(&item.ID, &item.Money.Minor, &item.Money.Currency, &item.Status, &item.CreatedAt, &item.URL,
			&item.WalletID, &item.Credited, &item.RefundStatus, &item.RefundIssue, &item.Restored); err != nil {
			return nil, nil, err
		}
		items = append(items, item)
	}
	if err := records.Err(); err != nil {
		return nil, nil, err
	}
	if len(items) <= limit {
		return items, nil, nil
	}
	last := items[limit-1]
	return items[:limit], &Cursor{CreatedAt: last.CreatedAt, ID: last.ID}, nil
}

func (s *WalletFunding) Capture(ctx context.Context, id uuid.UUID, sessionID, intentID string, money domain.Money, allowWallet bool) error {
	_, err := s.db.Exec(ctx, `UPDATE payments SET status='captured',stripe_session_id=$2,stripe_intent_id=$3,
		stripe_checkout_url=NULL,
		wallet_credit_due_at=CASE WHEN wallet_account_id IS NOT NULL AND wallet_credit_transaction_id IS NULL
			THEN COALESCE(wallet_credit_due_at,NOW()) ELSE NULL END
		WHERE id=$1 AND amount_minor=$4 AND currency=$5 AND idempotency_scope='stripe.checkout'
		AND status IN ('pending','captured') AND (wallet_account_id IS NULL OR $6)
		AND (stripe_session_id IS NULL OR stripe_session_id=$2)
		AND (stripe_intent_id IS NULL OR stripe_intent_id=$3)`, id, sessionID, intentID, money.Minor, money.Currency, allowWallet)
	return err
}

type CreditJob struct{ ID, Owner uuid.UUID }

func (s *WalletFunding) DueCredits(ctx context.Context) ([]CreditJob, error) {
	rows, err := s.db.Query(ctx, `SELECT id,customer_id FROM payments
		WHERE wallet_credit_due_at<=NOW() ORDER BY wallet_credit_due_at,id LIMIT 8`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[CreditJob])
}

func (s *WalletFunding) Credit(ctx context.Context, owner, id uuid.UUID) error {
	var ledgerErr error
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var wallet uuid.UUID
		var currency string
		var amount int64
		err := tx.QueryRow(ctx, `SELECT wallet_account_id,amount_minor,currency FROM payments
			WHERE id=$1 AND customer_id=$2 AND idempotency_scope='stripe.checkout' AND status='captured'
			AND wallet_account_id IS NOT NULL AND wallet_credit_transaction_id IS NULL FOR UPDATE`,
			id, owner).Scan(&wallet, &amount, &currency)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var entry uuid.UUID
		entry, ledgerErr = s.ledger.ApplyWalletFunding(ctx, "credit", id, owner, wallet, currency, amount)
		if ledgerErr != nil {
			_, err = tx.Exec(ctx, `UPDATE payments SET wallet_credit_due_at=NOW()+interval '15 seconds'
				WHERE id=$1 AND customer_id=$2`, id, owner)
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE payments SET wallet_credit_transaction_id=$3,wallet_credit_due_at=NULL
			WHERE id=$1 AND customer_id=$2`, id, owner, entry)
		return err
	})
	return errors.Join(err, ledgerErr)
}

type WalletRefund struct {
	ID            uuid.UUID
	Intent        string
	StripeID      *string
	Amount        int64
	Status        string
	ContactStripe bool
}

type RefundRequest struct {
	WalletRefund
	WalletFunded bool
	CreatedAt    time.Time
}

// RequestRefund records a durable refund intent scoped to the authenticated owner.
func (s *WalletFunding) RequestRefund(ctx context.Context, owner, payment uuid.UUID, allowWallet bool) (RefundRequest, error) {
	var request RefundRequest
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var currency string
		var account, credit *uuid.UUID
		err := tx.QueryRow(ctx, `SELECT stripe_intent_id,amount_minor,currency,wallet_account_id,wallet_credit_transaction_id
			FROM payments WHERE id=$1 AND customer_id=$2 AND idempotency_scope='stripe.checkout'
			AND status='captured' AND stripe_intent_id IS NOT NULL`, payment, owner).
			Scan(&request.Intent, &request.Amount, &currency, &account, &credit)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		request.WalletFunded = account != nil
		if request.WalletFunded && (!allowWallet || credit == nil) {
			return ErrWalletCreditPending
		}
		key := payment.String()
		if _, err := tx.Exec(ctx, `INSERT INTO idempotency_keys (scope,key,request_hash,expires_at)
			VALUES ('stripe.full_refund',$1,$1,NOW()+interval '1 day') ON CONFLICT (scope,key) DO NOTHING`, key); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO refunds
			(payment_id,amount_minor,currency,idempotency_scope,idempotency_key,wallet_refund_due_at)
			VALUES ($1,$2,$3,'stripe.full_refund',$4,CASE WHEN $5 THEN NOW() END)
			ON CONFLICT (idempotency_scope,idempotency_key) DO UPDATE SET idempotency_key=EXCLUDED.idempotency_key
			RETURNING id,status,stripe_refund_id,created_at`, payment, request.Amount, currency, key, request.WalletFunded).
			Scan(&request.ID, &request.Status, &request.StripeID, &request.CreatedAt)
	})
	return request, err
}

func (s *WalletFunding) DueRefunds(ctx context.Context) ([]uuid.UUID, error) {
	rows, err := s.db.Query(ctx, `SELECT id FROM refunds WHERE wallet_refund_due_at<=NOW()
		ORDER BY wallet_refund_due_at,id LIMIT 8`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

// PrepareRefund reserves wallet funds before placing the provider request.
// It also releases an existing reservation after a verified terminal failure.
func (s *WalletFunding) PrepareRefund(ctx context.Context, id uuid.UUID, retry bool) (WalletRefund, error) {
	result := WalletRefund{ID: id}
	var ledgerErr error
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var owner, wallet uuid.UUID
		var debit, restored *uuid.UUID
		var due, started *time.Time
		var currency string
		err := tx.QueryRow(ctx, `SELECT f.status,f.stripe_refund_id,p.stripe_intent_id,f.amount_minor,f.currency,
			p.customer_id,p.wallet_account_id,f.wallet_debit_transaction_id,f.wallet_restore_transaction_id,
			f.wallet_refund_due_at,f.wallet_refund_started_at FROM refunds f JOIN payments p ON p.id=f.payment_id
			WHERE f.id=$1 AND f.idempotency_scope='stripe.full_refund' AND p.wallet_account_id IS NOT NULL
			AND p.wallet_credit_transaction_id IS NOT NULL FOR UPDATE OF f`, id).Scan(
			&result.Status, &result.StripeID, &result.Intent, &result.Amount, &currency, &owner, &wallet, &debit, &restored, &due, &started)
		if err != nil {
			return err
		}
		if (!retry && due == nil) || (due != nil && time.Now().Before(*due) && (!retry || result.Status == "pending")) {
			return nil
		}
		if result.Status == "failed" || result.Status == "canceled" {
			if debit == nil || restored != nil {
				return nil
			}
			entry, err := s.ledger.ApplyWalletFunding(ctx, "restore", id, owner, wallet, currency, result.Amount)
			if err != nil {
				ledgerErr = err
				_, err = tx.Exec(ctx, `UPDATE refunds SET wallet_refund_due_at=NOW()+interval '15 seconds' WHERE id=$1`, id)
				return err
			}
			_, err = tx.Exec(ctx, `UPDATE refunds SET wallet_restore_transaction_id=$2,wallet_refund_due_at=NULL WHERE id=$1`, id, entry)
			return err
		}
		if result.Status != "pending" {
			return nil
		}
		if result.StripeID == nil && started != nil && time.Since(*started) >= 23*time.Hour {
			ledgerErr = ErrWalletRefundReview
			_, err = tx.Exec(ctx, `UPDATE refunds SET wallet_refund_issue='needs_review',wallet_refund_due_at=NULL WHERE id=$1`, id)
			return err
		}
		if debit == nil {
			entry, err := s.ledger.ApplyWalletFunding(ctx, "refund", id, owner, wallet, currency, result.Amount)
			if err != nil {
				ledgerErr = err
				if errors.Is(err, ErrWalletFunds) {
					_, err = tx.Exec(ctx, `UPDATE refunds SET wallet_refund_issue='needs_funds',wallet_refund_due_at=NULL WHERE id=$1`, id)
				} else {
					_, err = tx.Exec(ctx, `UPDATE refunds SET wallet_refund_due_at=NOW()+interval '15 seconds' WHERE id=$1`, id)
				}
				return err
			}
			debit = &entry
		}
		// Persist the reservation and the start of Stripe's idempotency window
		// before the request leaves this process.
		_, err = tx.Exec(ctx, `UPDATE refunds SET wallet_debit_transaction_id=$2,wallet_refund_issue=NULL,
			wallet_refund_started_at=COALESCE(wallet_refund_started_at,NOW()),
			wallet_refund_due_at=NOW()+interval '15 seconds' WHERE id=$1`, id, debit)
		result.ContactStripe = err == nil
		return err
	})
	return result, errors.Join(err, ledgerErr)
}

func (s *WalletFunding) RecordRefund(ctx context.Context, id uuid.UUID, stripeID, intent, currency, status string, amount int64) (string, error) {
	err := s.db.QueryRow(ctx, `UPDATE refunds f SET stripe_refund_id=$1,
		status=CASE WHEN f.status='pending' THEN $2 ELSE f.status END,
		wallet_refund_due_at=CASE
			WHEN p.wallet_account_id IS NULL OR f.wallet_restore_transaction_id IS NOT NULL
				OR f.status='succeeded' OR (f.status='pending' AND $2='succeeded') THEN NULL
			WHEN f.status IN ('failed','canceled') OR $2 IN ('failed','canceled') THEN NOW()
			ELSE NOW()+interval '30 seconds' END,
		wallet_refund_issue=NULL
		FROM payments p WHERE f.id=$3 AND f.idempotency_scope='stripe.full_refund' AND p.id=f.payment_id
		AND p.stripe_intent_id=$4 AND f.amount_minor=$5 AND f.currency=$6
		AND (p.wallet_account_id IS NULL OR f.wallet_debit_transaction_id IS NOT NULL)
		AND (f.stripe_refund_id IS NULL OR f.stripe_refund_id=$1) RETURNING f.status`,
		stripeID, status, id, intent, amount, currency).Scan(&status)
	return status, err
}
