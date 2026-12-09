// Package account owns account lifecycle rules: uniqueness per owner/currency,
// platform accounts, balance bootstrapping and ownership checks.
package account

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sojinkshibu/go-backend/account/accountdb"
	"github.com/sojinkshibu/go-backend/account/outbox"
	"github.com/sojinkshibu/go-backend/account/repository"
)

var (
	ErrNotFound   = errors.New("account not found")
	ErrExists     = errors.New("account already exists for owner and currency")
	ErrForbidden  = errors.New("account does not belong to the authenticated user")
	ErrValidation = errors.New("invalid account request")
)

var currencyPattern = regexp.MustCompile(`^[A-Z]{3}$`)

type Service struct {
	q  accountdb.Querier
	tx repository.Transactor
}

func New(q accountdb.Querier, tx repository.Transactor) *Service {
	return &Service{q: q, tx: tx}
}

type CreateInput struct {
	OwnerID     *uuid.UUID
	Name        string
	Currency    string
	AccountType string
}

// CreateAccount opens a new account and its zero balance projection in one
// transaction, and records an account.created outbox event.
func (s *Service) CreateAccount(ctx context.Context, in CreateInput) (accountdb.Account, error) {
	if strings.TrimSpace(in.Name) == "" || !currencyPattern.MatchString(in.Currency) {
		return accountdb.Account{}, ErrValidation
	}
	if in.AccountType != "customer" && in.AccountType != "settlement" && in.AccountType != "clearing" {
		return accountdb.Account{}, ErrValidation
	}

	if in.OwnerID != nil {
		_, err := s.q.GetAccountByOwnerAndCurrency(ctx, accountdb.GetAccountByOwnerAndCurrencyParams{
			OwnerID:  in.OwnerID,
			Currency: in.Currency,
		})
		if err == nil {
			return accountdb.Account{}, ErrExists
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return accountdb.Account{}, err
		}
	}

	var created accountdb.Account
	err := s.tx.WithTx(ctx, func(q accountdb.Querier) error {
		account, err := q.CreateAccount(ctx, accountdb.CreateAccountParams{
			OwnerID:       in.OwnerID,
			AccountNumber: strings.ReplaceAll(uuid.NewString(), "-", ""),
			Name:          strings.TrimSpace(in.Name),
			Currency:      in.Currency,
			AccountType:   in.AccountType,
			Status:        "active",
			AllowNegative: in.OwnerID == nil,
		})
		if err != nil {
			if isUniqueViolation(err) && in.OwnerID != nil {
				return ErrExists
			}
			return err
		}
		if _, err := q.CreateAccountBalance(ctx, account.ID); err != nil {
			return err
		}
		if err := outbox.Write(ctx, q, "account", account.ID, "account.created", account); err != nil {
			return err
		}
		created = account
		return nil
	})
	return created, err
}

// CreateForUser provisions the default customer wallet for a registered user.
func (s *Service) CreateForUser(ctx context.Context, ownerID uuid.UUID, currency, name string) (accountdb.Account, error) {
	return s.CreateAccount(ctx, CreateInput{
		OwnerID:     &ownerID,
		Name:        name,
		Currency:    currency,
		AccountType: "customer",
	})
}

// PlatformAccount returns the settlement/clearing account for a currency,
// creating it on first use. Only one per currency and type is allowed by the DB.
func (s *Service) PlatformAccount(ctx context.Context, currency, accountType string) (accountdb.Account, error) {
	if !currencyPattern.MatchString(currency) {
		return accountdb.Account{}, ErrValidation
	}
	if accountType != "settlement" && accountType != "clearing" {
		return accountdb.Account{}, ErrValidation
	}

	account, err := s.q.GetPlatformAccount(ctx, accountdb.GetPlatformAccountParams{
		Currency:    currency,
		AccountType: accountType,
	})
	if err == nil {
		return account, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return accountdb.Account{}, err
	}
	return s.CreateAccount(ctx, CreateInput{
		Name:        "Platform " + accountType + " " + currency,
		Currency:    currency,
		AccountType: accountType,
	})
}

// GetByID returns an account only when it belongs to the authenticated user.
func (s *Service) GetByID(ctx context.Context, id, userID uuid.UUID) (accountdb.Account, error) {
	account, err := s.q.GetAccountByID(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return accountdb.Account{}, ErrNotFound
		}
		return accountdb.Account{}, err
	}
	if account.OwnerID == nil || *account.OwnerID != userID {
		return accountdb.Account{}, ErrForbidden
	}
	return account, nil
}

// GetOwnedByID allows lookup by an owner without disclosing other users' accounts.
func (s *Service) GetOwnedByID(ctx context.Context, id, owner uuid.UUID) (accountdb.Account, error) {
	account, err := s.q.GetOwnedAccountByID(ctx, accountdb.GetOwnedAccountByIDParams{ID: id, OwnerID: &owner})
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return account, err
}

// AnyByID is for internal service use (no ownership check).
func (s *Service) AnyByID(ctx context.Context, id uuid.UUID) (accountdb.Account, error) {
	account, err := s.q.GetAccountByID(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return accountdb.Account{}, ErrNotFound
	}
	return account, err
}

func (s *Service) ListByOwner(ctx context.Context, userID uuid.UUID) ([]accountdb.Account, error) {
	return s.q.ListAccountsByOwner(ctx, &userID)
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}
