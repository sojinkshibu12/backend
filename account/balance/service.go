// Package balance exposes the balance projection and a reconciliation check
// against the immutable ledger.
package balance

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/sojinkshibu/go-backend/account/accountdb"
)

var ErrNotFound = errors.New("account balance not found")

type Service struct {
	q accountdb.Querier
}

func New(q accountdb.Querier) *Service { return &Service{q: q} }

func (s *Service) Get(ctx context.Context, accountID uuid.UUID) (accountdb.AccountBalance, error) {
	balance, err := s.q.GetAccountBalance(ctx, accountID)
	if errors.Is(err, pgx.ErrNoRows) {
		return accountdb.AccountBalance{}, ErrNotFound
	}
	return balance, err
}

// Compare returns the projected balance and the balance derived from ledger
// entries. They must be equal for a consistent ledger.
func (s *Service) Compare(ctx context.Context, accountID uuid.UUID) (projected int64, ledger int64, err error) {
	balance, err := s.Get(ctx, accountID)
	if err != nil {
		return 0, 0, err
	}
	ledger, err = s.q.CalculateAccountBalance(ctx, accountID)
	if err != nil {
		return 0, 0, err
	}
	return balance.AvailableBalance, ledger, nil
}

// Reconcile reports whether the projection matches the ledger.
func (s *Service) Reconcile(ctx context.Context, accountID uuid.UUID) (bool, error) {
	projected, ledger, err := s.Compare(ctx, accountID)
	if err != nil {
		return false, err
	}
	return projected == ledger, nil
}
