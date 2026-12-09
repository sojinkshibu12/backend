package transactions

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sojinkshibu/go-backend/payments/domain"
	"github.com/sojinkshibu/go-backend/payments/paymentdb"
)

const coreScope = "payment.core"

var (
	ErrNotFound    = errors.New("payment not found")
	ErrState       = errors.New("only pending payments can be changed")
	ErrKeyConflict = errors.New("the idempotency key is already used with different payment details")
)

type Service struct {
	pool *pgxpool.Pool
	q    *paymentdb.Queries
}

func New(pool *pgxpool.Pool) *Service {
	return &Service{pool: pool, q: paymentdb.New(pool)}
}

func (s *Service) Ready(ctx context.Context) error {
	var migrated bool
	err := s.pool.QueryRow(ctx, `SELECT to_regclass('payments_core_owner_history_idx') IS NOT NULL`).Scan(&migrated)
	if err == nil && !migrated {
		return errors.New("core payments migration is missing")
	}
	return err
}

func (s *Service) Create(ctx context.Context, owner uuid.UUID, money domain.Money, description, key string) (domain.Payment, bool, error) {
	if key == "" {
		key = uuid.NewString()
	}
	key = owner.String() + ":" + key
	hash := sha256.Sum256(fmt.Appendf(nil, "%d:%s:%s", money.Minor, money.Currency, description))
	fingerprint := fmt.Sprintf("%x", hash)
	var row paymentdb.Payment
	var created bool
	err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		q := paymentdb.New(tx)
		claimed, err := q.ClaimCorePaymentKey(ctx, paymentdb.ClaimCorePaymentKeyParams{
			Key: key, RequestHash: fingerprint, ExpiresAt: time.Now().Add(24 * time.Hour),
		})
		if err != nil {
			return err
		}
		if claimed == 0 {
			record, err := q.GetIdempotencyKey(ctx, paymentdb.GetIdempotencyKeyParams{Scope: coreScope, Key: key})
			if err != nil {
				return err
			}
			if record.RequestHash != fingerprint {
				return ErrKeyConflict
			}
			row, err = q.GetOwnedCorePaymentByKey(ctx, paymentdb.GetOwnedCorePaymentByKeyParams{IdempotencyKey: key, CustomerID: owner})
			return err
		}
		row, err = q.CreatePayment(ctx, paymentdb.CreatePaymentParams{
			CustomerID: owner, AmountMinor: money.Minor, Currency: string(money.Currency), Status: string(domain.Pending),
			IdempotencyScope: coreScope, IdempotencyKey: key, Description: descriptionValue(description),
		})
		if err != nil {
			return err
		}
		if err := writeEvent(ctx, q, row.ID, "created"); err != nil {
			return err
		}
		if err := q.CompleteIdempotencyKey(ctx, paymentdb.CompleteIdempotencyKeyParams{
			Scope: coreScope, Key: key, Response: fmt.Appendf(nil, `{"payment_id":%q}`, row.ID.String()),
		}); err != nil {
			return err
		}
		created = true
		return nil
	})
	return toDomain(row), created, err
}

func (s *Service) Get(ctx context.Context, owner, id uuid.UUID) (domain.Payment, error) {
	row, err := s.q.GetOwnedCorePayment(ctx, paymentdb.GetOwnedCorePaymentParams{ID: id, CustomerID: owner})
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return toDomain(row), err
}

type Cursor struct {
	CreatedAt time.Time
	ID        uuid.UUID
}

func (s *Service) List(ctx context.Context, owner uuid.UUID, before *Cursor, limit int) ([]domain.Payment, *Cursor, error) {
	params := paymentdb.ListOwnedCorePaymentsParams{CustomerID: owner, PageSize: int32(limit + 1)}
	if before != nil {
		params.BeforeAt = &before.CreatedAt
		params.BeforeID = &before.ID
	}
	rows, err := s.q.ListOwnedCorePayments(ctx, params)
	if err != nil {
		return nil, nil, err
	}
	var next *Cursor
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		next = &Cursor{CreatedAt: last.CreatedAt, ID: last.ID}
	}
	payments := make([]domain.Payment, len(rows))
	for i, row := range rows {
		payments[i] = toDomain(row)
	}
	return payments, next, nil
}

func (s *Service) UpdateDescription(ctx context.Context, owner, id uuid.UUID, description string) (domain.Payment, error) {
	var row paymentdb.Payment
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := paymentdb.New(tx)
		current, err := lockPayment(ctx, q, owner, id)
		if err != nil {
			return err
		}
		if !domain.PaymentStatus(current.Status).IsEditable() {
			return ErrState
		}
		row, err = q.UpdateOwnedCorePaymentDescription(ctx, paymentdb.UpdateOwnedCorePaymentDescriptionParams{
			ID: id, CustomerID: owner, Description: descriptionValue(description),
		})
		return err
	})
	return toDomain(row), err
}

func (s *Service) Cancel(ctx context.Context, owner, id uuid.UUID) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := paymentdb.New(tx)
		row, err := lockPayment(ctx, q, owner, id)
		if err != nil {
			return err
		}
		status := domain.PaymentStatus(row.Status)
		if status == domain.Canceled {
			return nil
		}
		if !status.IsEditable() {
			return ErrState
		}
		if _, err := q.CancelOwnedCorePayment(ctx, paymentdb.CancelOwnedCorePaymentParams{ID: id, CustomerID: owner}); err != nil {
			return err
		}
		return writeEvent(ctx, q, id, "canceled")
	})
}

func lockPayment(ctx context.Context, q *paymentdb.Queries, owner, id uuid.UUID) (paymentdb.Payment, error) {
	row, err := q.LockOwnedCorePayment(ctx, paymentdb.LockOwnedCorePaymentParams{ID: id, CustomerID: owner})
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return row, err
}

func writeEvent(ctx context.Context, q *paymentdb.Queries, id uuid.UUID, event string) error {
	_, err := q.CreatePaymentEvent(ctx, paymentdb.CreatePaymentEventParams{PaymentID: id, EventType: event, Payload: []byte("{}")})
	return err
}

func descriptionValue(value string) pgtype.Text {
	return pgtype.Text{String: value, Valid: value != ""}
}

func toDomain(row paymentdb.Payment) domain.Payment {
	return domain.Payment{
		ID: row.ID, Money: domain.Money{Minor: row.AmountMinor, Currency: domain.Currency(row.Currency)},
		Status: domain.PaymentStatus(row.Status), Description: row.Description.String,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
}
