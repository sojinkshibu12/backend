// Package ledger provides read-only access to posted entries and balance checks.
package ledger

import (
	"context"

	"github.com/google/uuid"
	"github.com/sojinkshibu/go-backend/account/accountdb"
)

type Service struct {
	q accountdb.Querier
}

func New(q accountdb.Querier) *Service { return &Service{q: q} }

func (s *Service) ListByTransaction(ctx context.Context, transactionID uuid.UUID) ([]accountdb.LedgerEntry, error) {
	return s.q.ListLedgerEntriesByTransaction(ctx, transactionID)
}

func (s *Service) ListByAccount(ctx context.Context, accountID uuid.UUID, limit, offset int32) ([]accountdb.LedgerEntry, error) {
	return s.q.ListLedgerEntriesByAccount(ctx, accountdb.ListLedgerEntriesByAccountParams{
		AccountID: accountID, Limit: limit, Offset: offset,
	})
}

// Balanced reports whether debits equal credits for a transaction.
func (s *Service) Balanced(ctx context.Context, transactionID uuid.UUID) (bool, error) {
	entries, err := s.ListByTransaction(ctx, transactionID)
	if err != nil {
		return false, err
	}
	var debits, credits int64
	for _, entry := range entries {
		if entry.EntryType == "debit" {
			debits += entry.AmountMinor
		} else {
			credits += entry.AmountMinor
		}
	}
	return debits == credits, nil
}
