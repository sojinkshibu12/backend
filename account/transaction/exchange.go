package transaction

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/sojinkshibu/go-backend/account/accountdb"
	"github.com/sojinkshibu/go-backend/account/outbox"
)

// Exchange is a pair of balanced ledger movements between one user's wallets
// and the platform's clearing accounts in the corresponding currencies.
type Exchange struct {
	RequestID, Owner, From, To uuid.UUID
	Base, Quote                string
	Amount, Proceeds           int64
}

func (s *Service) Convert(ctx context.Context, exchange Exchange) (accountdb.Transaction, error) {
	var result accountdb.Transaction
	if exchange.RequestID == uuid.Nil || exchange.From == exchange.To || exchange.Amount <= 0 ||
		exchange.Proceeds <= 0 || exchange.Base == exchange.Quote || !currencyPattern.MatchString(exchange.Base) ||
		!currencyPattern.MatchString(exchange.Quote) {
		return result, ErrValidation
	}
	const scope = "exchange"
	key := exchange.Owner.String() + ":" + exchange.RequestID.String()
	hash := fmt.Sprintf("%s:%s:%s:%s:%d:%d", exchange.From, exchange.To, exchange.Base, exchange.Quote, exchange.Amount, exchange.Proceeds)
	err := s.tx.WithTx(ctx, func(q accountdb.Querier) error {
		_, err := q.CreateIdempotencyKey(ctx, accountdb.CreateIdempotencyKeyParams{
			Scope: scope, Key: key, RequestHash: hash, ExpiresAt: time.Now().Add(24 * time.Hour),
		})
		if err != nil {
			return err
		}
		from, err := exchangeAccount(ctx, q, exchange.From, exchange.Owner, exchange.Base)
		if err != nil {
			return err
		}
		to, err := exchangeAccount(ctx, q, exchange.To, exchange.Owner, exchange.Quote)
		if err != nil {
			return err
		}
		first, second := exchange.Base, exchange.Quote
		if first > second {
			first, second = second, first
		}
		firstClearing, err := platformAccount(ctx, q, first, "clearing")
		if err != nil {
			return err
		}
		secondClearing, err := platformAccount(ctx, q, second, "clearing")
		if err != nil {
			return err
		}
		baseClearing, quoteClearing := firstClearing, secondClearing
		if baseClearing.Currency != exchange.Base {
			baseClearing, quoteClearing = quoteClearing, baseClearing
		}
		balances, err := lockBalances(ctx, q, from.ID, to.ID, baseClearing.ID, quoteClearing.ID)
		if err != nil {
			return err
		}
		if balances[from.ID].AvailableBalance < exchange.Amount {
			return ErrInsufficientFunds
		}
		txn, err := q.CreateTransaction(ctx, accountdb.CreateTransactionParams{
			ReferenceID: "exchange:" + key, TransactionType: "exchange", Status: "pending",
			Currency: exchange.Base, AmountMinor: exchange.Amount, IdempotencyScope: scope, IdempotencyKey: key,
			Description: pgtype.Text{String: fmt.Sprintf("%d %s minor units received", exchange.Proceeds, exchange.Quote), Valid: true},
		})
		if err != nil {
			return err
		}
		legs := []struct {
			account accountdb.Account
			side    string
			amount  int64
		}{
			{from, "debit", exchange.Amount}, {baseClearing, "credit", exchange.Amount},
			{quoteClearing, "debit", exchange.Proceeds}, {to, "credit", exchange.Proceeds},
		}
		for _, leg := range legs {
			if _, err := q.CreateLedgerEntry(ctx, accountdb.CreateLedgerEntryParams{
				TransactionID: txn.ID, AccountID: leg.account.ID, EntryType: leg.side, AmountMinor: leg.amount, Currency: leg.account.Currency,
			}); err != nil {
				return err
			}
			projection := balances[leg.account.ID]
			available := projection.AvailableBalance
			if leg.side == "debit" {
				if available < math.MinInt64+leg.amount {
					return ErrValidation
				}
				available -= leg.amount
			} else {
				if available > math.MaxInt64-leg.amount {
					return ErrValidation
				}
				available += leg.amount
			}
			if err := q.UpdateAccountBalance(ctx, accountdb.UpdateAccountBalanceParams{
				AccountID: leg.account.ID, AvailableBalance: available, PendingBalance: projection.PendingBalance,
			}); err != nil {
				return err
			}
			if err := outbox.Write(ctx, q, "account", leg.account.ID, "balance.updated", balanceEvent(leg.account.ID, available)); err != nil {
				return err
			}
		}
		if err := q.PostTransaction(ctx, txn.ID); err != nil {
			return err
		}
		result, err = q.GetTransactionByID(ctx, txn.ID)
		if err != nil {
			return err
		}
		if err := outbox.Write(ctx, q, "transaction", txn.ID, "transaction.posted", result); err != nil {
			return err
		}
		return q.CompleteIdempotencyKey(ctx, accountdb.CompleteIdempotencyKeyParams{Scope: scope, Key: key, Response: []byte("{}")})
	})
	if !isUniqueViolation(err) {
		return result, err
	}
	record, err := s.q.GetIdempotencyKey(ctx, accountdb.GetIdempotencyKeyParams{Scope: scope, Key: key})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (record.RequestHash != hash || record.Status != "completed")) {
		return accountdb.Transaction{}, ErrDuplicate
	}
	if err != nil {
		return accountdb.Transaction{}, err
	}
	return s.q.GetTransactionByIdempotency(ctx, accountdb.GetTransactionByIdempotencyParams{IdempotencyScope: scope, IdempotencyKey: key})
}

func exchangeAccount(ctx context.Context, q accountdb.Querier, id, owner uuid.UUID, currency string) (accountdb.Account, error) {
	account, err := q.GetAccountByID(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (account.OwnerID == nil || *account.OwnerID != owner || account.AccountType != "customer")) {
		return accountdb.Account{}, ErrForbidden
	}
	if err != nil {
		return accountdb.Account{}, err
	}
	if account.Currency != currency {
		return accountdb.Account{}, ErrCurrencyMismatch
	}
	if account.Status != "active" {
		return accountdb.Account{}, ErrAccountNotActive
	}
	return account, nil
}
