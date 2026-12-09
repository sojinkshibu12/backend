// Package transaction posts balanced, idempotent financial transactions.
package transaction

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/sojinkshibu/go-backend/account/accountdb"
	"github.com/sojinkshibu/go-backend/account/outbox"
	"github.com/sojinkshibu/go-backend/account/repository"
)

const idempotencyScope = "transaction"
const walletFundingScope = "stripe.wallet"
const walletFundingPrefix = "wallet-funding:"

var (
	ErrValidation        = errors.New("invalid transaction request")
	ErrNotFound          = errors.New("transaction not found")
	ErrDuplicate         = errors.New("duplicate idempotency key")
	ErrInProgress        = errors.New("transaction with this key is already in progress")
	ErrAccountNotFound   = errors.New("account not found")
	ErrForbidden         = errors.New("account does not belong to the authenticated user")
	ErrAccountNotActive  = errors.New("account is not active")
	ErrCurrencyMismatch  = errors.New("account currency does not match transaction currency")
	ErrInsufficientFunds = errors.New("insufficient available balance")
)

var currencyPattern = regexp.MustCompile(`^[A-Z]{3}$`)

type Service struct {
	q  accountdb.Querier
	tx repository.Transactor
}

func New(q accountdb.Querier, tx repository.Transactor) *Service {
	return &Service{q: q, tx: tx}
}

// Input describes one financial operation. AccountID is the customer account:
// sender for withdrawals/transfers, receiver for deposits.
type Input struct {
	ReferenceID           string
	IdempotencyKey        string
	Type                  string // deposit | withdrawal | transfer
	Currency              string
	AmountMinor           int64
	Description           string
	AccountID             uuid.UUID
	CounterpartyAccountID uuid.UUID // destination for transfers
	OwnerID               uuid.UUID // authenticated user
	reverses              uuid.UUID
	walletFunding         bool
}

// ReverseTransfer posts a compensating entry at the recipient's request.
func (s *Service) ReverseTransfer(ctx context.Context, id, owner uuid.UUID) (accountdb.Transaction, error) {
	original, err := s.Get(ctx, id)
	if err != nil {
		return accountdb.Transaction{}, err
	}
	if original.TransactionType != "transfer" || (original.Status != "posted" && original.Status != "reversed") {
		return accountdb.Transaction{}, ErrValidation
	}
	entries, err := s.q.ListLedgerEntriesByTransaction(ctx, id)
	if err != nil {
		return accountdb.Transaction{}, err
	}
	if len(entries) != 2 {
		return accountdb.Transaction{}, ErrValidation
	}
	input := Input{ReferenceID: "reversal:" + id.String(), Type: "reversal", Currency: original.Currency,
		AmountMinor: original.AmountMinor, OwnerID: owner, reverses: id, Description: "Reversal of " + id.String()}
	for _, entry := range entries {
		switch entry.EntryType {
		case "credit":
			input.AccountID = entry.AccountID
		case "debit":
			input.CounterpartyAccountID = entry.AccountID
		}
	}
	return s.Post(ctx, input)
}

// Post validates, locks, posts and records a transaction atomically.
func (s *Service) Post(ctx context.Context, in Input) (accountdb.Transaction, error) {
	if err := validate(in); err != nil {
		return accountdb.Transaction{}, err
	}

	scope := idempotencyScope
	if in.walletFunding {
		scope = walletFundingScope
	}
	key := in.IdempotencyKey
	if key == "" {
		key = in.ReferenceID
	}
	hash := fmt.Sprintf("%s:%s:%d:%s:%s:%s", in.Type, in.Currency, in.AmountMinor,
		in.OwnerID, in.AccountID, in.CounterpartyAccountID)

	// Fast path: an already completed key returns the original result.
	existing, err := s.q.GetIdempotencyKey(ctx, accountdb.GetIdempotencyKeyParams{
		Scope: scope, Key: key,
	})
	if err == nil {
		if existing.RequestHash != hash {
			return accountdb.Transaction{}, ErrDuplicate
		}
		if existing.Status == "completed" {
			original, err := s.q.GetTransactionByIdempotency(ctx, accountdb.GetTransactionByIdempotencyParams{
				IdempotencyScope: scope, IdempotencyKey: key,
			})
			if err == nil {
				return original, nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return accountdb.Transaction{}, err
			}
		}
		if existing.Status == "in_progress" {
			return accountdb.Transaction{}, ErrInProgress
		}
		return accountdb.Transaction{}, ErrDuplicate
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return accountdb.Transaction{}, err
	}

	var result accountdb.Transaction
	err = s.tx.WithTx(ctx, func(q accountdb.Querier) error {
		// The transactions table has an FK to this key, so claim it in the
		// same transaction that posts the entries.
		_, err := q.CreateIdempotencyKey(ctx, accountdb.CreateIdempotencyKeyParams{
			Scope:       scope,
			Key:         key,
			RequestHash: hash,
			ExpiresAt:   time.Now().Add(24 * time.Hour),
		})
		if err != nil {
			if isUniqueViolation(err) {
				return ErrDuplicate
			}
			return err
		}

		debitID, creditID, err := s.resolveAccounts(ctx, q, in)
		if err != nil {
			return err
		}

		// Lock rows in a deterministic order so concurrent transfers cannot deadlock.
		balances, err := lockBalances(ctx, q, debitID, creditID)
		if err != nil {
			return err
		}
		debitAccount, err := q.GetAccountByID(ctx, debitID)
		if err != nil {
			return err
		}
		if !debitAccount.AllowNegative && balances[debitID].AvailableBalance < in.AmountMinor {
			return ErrInsufficientFunds
		}

		description := pgtype.Text{}
		if in.Description != "" {
			description = pgtype.Text{String: in.Description, Valid: true}
		}
		txn, err := q.CreateTransaction(ctx, accountdb.CreateTransactionParams{
			ReferenceID:      in.ReferenceID,
			TransactionType:  in.Type,
			Status:           "pending",
			Currency:         in.Currency,
			AmountMinor:      in.AmountMinor,
			Description:      description,
			IdempotencyScope: scope,
			IdempotencyKey:   key,
		})
		if err != nil {
			if isUniqueViolation(err) {
				return ErrDuplicate
			}
			return err
		}

		// One debit and one credit of exactly the same amount and currency.
		if _, err := q.CreateLedgerEntry(ctx, accountdb.CreateLedgerEntryParams{
			TransactionID: txn.ID, AccountID: debitID,
			EntryType: "debit", AmountMinor: in.AmountMinor, Currency: in.Currency,
		}); err != nil {
			return err
		}
		if _, err := q.CreateLedgerEntry(ctx, accountdb.CreateLedgerEntryParams{
			TransactionID: txn.ID, AccountID: creditID,
			EntryType: "credit", AmountMinor: in.AmountMinor, Currency: in.Currency,
		}); err != nil {
			return err
		}

		if err := q.UpdateAccountBalance(ctx, accountdb.UpdateAccountBalanceParams{
			AccountID:        debitID,
			AvailableBalance: balances[debitID].AvailableBalance - in.AmountMinor,
			PendingBalance:   balances[debitID].PendingBalance,
		}); err != nil {
			return err
		}
		if err := q.UpdateAccountBalance(ctx, accountdb.UpdateAccountBalanceParams{
			AccountID:        creditID,
			AvailableBalance: balances[creditID].AvailableBalance + in.AmountMinor,
			PendingBalance:   balances[creditID].PendingBalance,
		}); err != nil {
			return err
		}

		if err := q.PostTransaction(ctx, txn.ID); err != nil {
			return err
		}
		txn, err = q.GetTransactionByID(ctx, txn.ID)
		if err != nil {
			return err
		}

		if err := outbox.Write(ctx, q, "transaction", txn.ID, "transaction.initiated", txn); err != nil {
			return err
		}
		if err := outbox.Write(ctx, q, "transaction", txn.ID, "transaction.posted", txn); err != nil {
			return err
		}
		if err := outbox.Write(ctx, q, "account", debitID, "balance.updated", balanceEvent(debitID, balances[debitID].AvailableBalance-in.AmountMinor)); err != nil {
			return err
		}
		if err := outbox.Write(ctx, q, "account", creditID, "balance.updated", balanceEvent(creditID, balances[creditID].AvailableBalance+in.AmountMinor)); err != nil {
			return err
		}

		response, err := json.Marshal(map[string]string{"transaction_id": txn.ID.String()})
		if err != nil {
			return err
		}
		if err := q.CompleteIdempotencyKey(ctx, accountdb.CompleteIdempotencyKeyParams{
			Scope: scope, Key: key, Response: response,
		}); err != nil {
			return err
		}

		result = txn
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrDuplicate) || errors.Is(err, ErrInProgress) || isUniqueViolation(err) {
			return accountdb.Transaction{}, ErrDuplicate
		}
		// The posting transaction rolled back; failure must be recorded separately.
		if in.reverses == uuid.Nil && !in.walletFunding {
			s.recordFailure(ctx, in, key, hash, err)
		}
		return accountdb.Transaction{}, err
	}
	return result, nil
}

// ApplyWalletFunding posts one trusted provider movement. The external record
// ID and operation keep retries idempotent across the payment and ledger databases.
func (s *Service) ApplyWalletFunding(ctx context.Context, operation string, recordID, ownerID, accountID uuid.UUID, currency string, amount int64) (uuid.UUID, error) {
	input := Input{
		ReferenceID: walletFundingPrefix + operation + ":" + recordID.String(),
		OwnerID:     ownerID, AccountID: accountID, Currency: currency, AmountMinor: amount, walletFunding: true,
	}
	switch operation {
	case "credit":
		input.Type, input.Description = "deposit", "Stripe wallet top-up"
	case "refund":
		input.Type, input.Description = "withdrawal", "Stripe wallet refund"
	case "restore":
		input.Type, input.Description = "deposit", "Stripe wallet refund released"
	default:
		return uuid.Nil, ErrValidation
	}
	if recordID == uuid.Nil {
		return uuid.Nil, ErrValidation
	}
	txn, err := s.Post(ctx, input)
	return txn.ID, err
}

func (s *Service) resolveAccounts(ctx context.Context, q accountdb.Querier, in Input) (uuid.UUID, uuid.UUID, error) {
	primary, err := q.GetAccountByID(ctx, in.AccountID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, uuid.Nil, ErrAccountNotFound
		}
		return uuid.Nil, uuid.Nil, err
	}
	if primary.OwnerID == nil || *primary.OwnerID != in.OwnerID || primary.AccountType != "customer" {
		return uuid.Nil, uuid.Nil, ErrForbidden
	}
	if primary.Status != "active" {
		return uuid.Nil, uuid.Nil, ErrAccountNotActive
	}
	if primary.Currency != in.Currency {
		return uuid.Nil, uuid.Nil, ErrCurrencyMismatch
	}

	switch in.Type {
	case "transfer", "reversal":
		to, err := q.GetAccountByID(ctx, in.CounterpartyAccountID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return uuid.Nil, uuid.Nil, ErrAccountNotFound
			}
			return uuid.Nil, uuid.Nil, err
		}
		if to.OwnerID == nil || to.AccountType != "customer" {
			return uuid.Nil, uuid.Nil, ErrForbidden
		}
		if to.Status != "active" {
			return uuid.Nil, uuid.Nil, ErrAccountNotActive
		}
		if to.Currency != in.Currency {
			return uuid.Nil, uuid.Nil, ErrCurrencyMismatch
		}
		if in.Type == "reversal" {
			if _, err := q.MarkTransferReversed(ctx, in.reverses); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return uuid.Nil, uuid.Nil, ErrDuplicate
				}
				return uuid.Nil, uuid.Nil, err
			}
		}
		return primary.ID, to.ID, nil

	case "deposit":
		platform, err := platformAccount(ctx, q, in.Currency, "settlement")
		if err != nil {
			return uuid.Nil, uuid.Nil, err
		}
		return platform.ID, primary.ID, nil

	case "withdrawal":
		platform, err := platformAccount(ctx, q, in.Currency, "settlement")
		if err != nil {
			return uuid.Nil, uuid.Nil, err
		}
		return primary.ID, platform.ID, nil
	}

	return uuid.Nil, uuid.Nil, ErrValidation
}

// platformAccount is resolved inside the posting transaction, so a first-time
// settlement account is created atomically with the transaction itself.
func platformAccount(ctx context.Context, q accountdb.Querier, currency, accountType string) (accountdb.Account, error) {
	account, err := q.GetPlatformAccount(ctx, accountdb.GetPlatformAccountParams{
		Currency: currency, AccountType: accountType,
	})
	if err == nil {
		return account, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return accountdb.Account{}, err
	}

	account, err = q.EnsurePlatformAccount(ctx, accountdb.EnsurePlatformAccountParams{
		AccountNumber: strings.ReplaceAll(uuid.NewString(), "-", ""),
		Name:          "Platform " + accountType + " " + currency,
		Currency:      currency,
		AccountType:   accountType,
	})
	if err != nil {
		return accountdb.Account{}, err
	}
	if err := q.EnsureAccountBalance(ctx, account.ID); err != nil {
		return accountdb.Account{}, err
	}
	return account, nil
}

func lockBalances(ctx context.Context, q accountdb.Querier, ids ...uuid.UUID) (map[uuid.UUID]accountdb.AccountBalance, error) {
	sort.Slice(ids, func(i, j int) bool { return bytes.Compare(ids[i][:], ids[j][:]) < 0 })
	balances := make(map[uuid.UUID]accountdb.AccountBalance, len(ids))
	for _, id := range ids {
		balance, err := q.LockAccountBalance(ctx, id)
		if err != nil {
			return nil, err
		}
		balances[id] = balance
	}
	return balances, nil
}

func (s *Service) recordFailure(ctx context.Context, in Input, key, requestHash string, cause error) {
	_ = s.tx.WithTx(ctx, func(q accountdb.Querier) error {
		_, err := q.CreateIdempotencyKey(ctx, accountdb.CreateIdempotencyKeyParams{
			Scope: idempotencyScope, Key: key,
			RequestHash: requestHash, ExpiresAt: time.Now().Add(24 * time.Hour),
		})
		if err != nil && !isUniqueViolation(err) {
			return err
		}
		if err := q.FailIdempotencyKey(ctx, accountdb.FailIdempotencyKeyParams{
			Scope: idempotencyScope, Key: key,
		}); err != nil {
			return err
		}
		aggregateID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(in.ReferenceID))
		payload, err := json.Marshal(map[string]string{
			"reference_id": in.ReferenceID, "error": cause.Error(),
		})
		if err != nil {
			return err
		}
		return outbox.Write(ctx, q, "transaction", aggregateID, "transaction.failed", payload)
	})
}

func (s *Service) Get(ctx context.Context, id uuid.UUID) (accountdb.Transaction, error) {
	txn, err := s.q.GetTransactionByID(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return accountdb.Transaction{}, ErrNotFound
	}
	return txn, err
}

func (s *Service) ListByAccount(ctx context.Context, accountID uuid.UUID, limit, offset int32) ([]accountdb.Transaction, error) {
	return s.q.ListTransactionsByAccount(ctx, accountdb.ListTransactionsByAccountParams{
		AccountID: accountID, Limit: limit, Offset: offset,
	})
}

func validate(in Input) error {
	if !in.walletFunding && (strings.HasPrefix(in.ReferenceID, walletFundingPrefix) ||
		strings.HasPrefix(in.IdempotencyKey, walletFundingPrefix)) {
		return ErrValidation
	}
	if in.AmountMinor <= 0 || !currencyPattern.MatchString(in.Currency) {
		return ErrValidation
	}
	if in.Type != "deposit" && in.Type != "withdrawal" && in.Type != "transfer" && (in.Type != "reversal" || in.reverses == uuid.Nil) {
		return ErrValidation
	}
	if in.ReferenceID == "" || len(in.ReferenceID) > 100 || len(in.IdempotencyKey) > 128 ||
		(in.Type == "transfer" && in.AccountID == in.CounterpartyAccountID) {
		return ErrValidation
	}
	if in.reverses == uuid.Nil && (strings.HasPrefix(in.ReferenceID, "reversal:") ||
		strings.HasPrefix(in.ReferenceID, "exchange:") || strings.HasPrefix(in.IdempotencyKey, "reversal:")) {
		return ErrValidation
	}
	return nil
}

func balanceEvent(accountID uuid.UUID, balance int64) map[string]any {
	return map[string]any{
		"account_id": accountID.String(), "available_balance": balance,
	}
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}
