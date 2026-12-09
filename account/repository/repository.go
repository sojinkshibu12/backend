// Package repository adapts pgx/sqlc queries to the interfaces used by the
// domain services. Business logic never talks to pgx directly.
package repository

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sojinkshibu/go-backend/account/accountdb"
)

// Transactor runs a function inside a single database transaction.
type Transactor interface {
	WithTx(ctx context.Context, fn func(q accountdb.Querier) error) error
}

// Store provides query access and transaction support.
type Store struct {
	pool *pgxpool.Pool
	q    *accountdb.Queries
}

func New(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool, q: accountdb.New(pool)}
}

func (s *Store) Queries() accountdb.Querier { return s.q }

func (s *Store) WithTx(ctx context.Context, fn func(q accountdb.Querier) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	if err := fn(accountdb.New(tx)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
