// Package handler exposes the account domain over HTTP. Ownership is derived
// from the trusted X-User-ID header (JWT verification replaces this in prod).
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	accountservice "github.com/sojinkshibu/go-backend/account/account"
	balanceservice "github.com/sojinkshibu/go-backend/account/balance"
	ledgerservice "github.com/sojinkshibu/go-backend/account/ledger"
	"github.com/sojinkshibu/go-backend/account/logging"
	transactionservice "github.com/sojinkshibu/go-backend/account/transaction"
)

type verifiedUserKey struct{}

// WithVerifiedUser carries the authenticated identity from the API middleware.
func WithVerifiedUser(r *http.Request, id uuid.UUID) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), verifiedUserKey{}, id))
}

type Services struct {
	Accounts     *accountservice.Service
	Transactions *transactionservice.Service
	Balances     *balanceservice.Service
	Ledger       *ledgerservice.Service
}

type createAccountRequest struct {
	Name        string `json:"name"`
	Currency    string `json:"currency"`
	AccountType string `json:"account_type"`
}

type transactionRequest struct {
	ReferenceID    string `json:"reference_id"`
	IdempotencyKey string `json:"idempotency_key"`
	Currency       string `json:"currency"`
	AmountMinor    int64  `json:"amount_minor"`
	Description    string `json:"description"`
	AccountID      string `json:"account_id"`
	FromAccountID  string `json:"from_account_id"`
	ToAccountID    string `json:"to_account_id"`
}

func New(s Services) http.Handler {
	return NewWithPrefix("", s)
}

// NewWithPrefix mounts the account routes under a path such as /api.
func NewWithPrefix(prefix string, s Services) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+prefix+"/accounts", s.createAccount)
	mux.HandleFunc("GET "+prefix+"/accounts", s.listAccounts)
	mux.HandleFunc("GET "+prefix+"/accounts/{id}", s.getAccount)
	mux.HandleFunc("GET "+prefix+"/accounts/{id}/balance", s.getBalance)
	mux.HandleFunc("GET "+prefix+"/accounts/{id}/transactions", s.listTransactions)
	mux.HandleFunc("GET "+prefix+"/accounts/{id}/ledger", s.listLedger)
	mux.HandleFunc("POST "+prefix+"/transactions/transfer", s.transfer)
	mux.HandleFunc("POST "+prefix+"/transactions/deposit", s.deposit)
	mux.HandleFunc("POST "+prefix+"/transactions/withdraw", s.withdraw)
	mux.HandleFunc("GET "+prefix+"/transactions/{id}", s.getTransaction)
	mux.HandleFunc("POST "+prefix+"/transactions/{id}/reversal", s.reverseTransfer)
	return authenticate(mux)
}

func (s Services) listLedger(w http.ResponseWriter, r *http.Request) {
	userID, err := userFromRequest(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeError(w, r, accountservice.ErrValidation)
		return
	}
	if _, err := s.Accounts.GetByID(r.Context(), id, userID); err != nil {
		writeError(w, r, err)
		return
	}
	limit, offset, err := pagination(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	entries, err := s.Ledger.ListByAccount(r.Context(), id, limit, offset)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, entries)
}

func (s Services) reverseTransfer(w http.ResponseWriter, r *http.Request) {
	userID, err := userFromRequest(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeError(w, r, transactionservice.ErrValidation)
		return
	}
	reversal, err := s.Transactions.ReverseTransfer(r.Context(), id, userID)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, reversal)
}

func (s Services) createAccount(w http.ResponseWriter, r *http.Request) {
	userID, err := userFromRequest(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	var req createAccountRequest
	if err := decode(r, &req); err != nil {
		writeError(w, r, err)
		return
	}
	if req.AccountType == "" {
		req.AccountType = "customer"
	}
	account, err := s.Accounts.CreateAccount(r.Context(), accountservice.CreateInput{
		OwnerID: &userID, Name: req.Name, Currency: req.Currency, AccountType: req.AccountType,
	})
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, account)
}

func (s Services) listAccounts(w http.ResponseWriter, r *http.Request) {
	userID, err := userFromRequest(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	accounts, err := s.Accounts.ListByOwner(r.Context(), userID)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, accounts)
}

func (s Services) getAccount(w http.ResponseWriter, r *http.Request) {
	userID, err := userFromRequest(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeError(w, r, accountservice.ErrValidation)
		return
	}
	account, err := s.Accounts.GetByID(r.Context(), id, userID)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, account)
}

func (s Services) getBalance(w http.ResponseWriter, r *http.Request) {
	userID, err := userFromRequest(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeError(w, r, accountservice.ErrValidation)
		return
	}
	if _, err := s.Accounts.GetByID(r.Context(), id, userID); err != nil {
		writeError(w, r, err)
		return
	}
	balance, err := s.Balances.Get(r.Context(), id)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, balance)
}

func (s Services) listTransactions(w http.ResponseWriter, r *http.Request) {
	userID, err := userFromRequest(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeError(w, r, accountservice.ErrValidation)
		return
	}
	if _, err := s.Accounts.GetByID(r.Context(), id, userID); err != nil {
		writeError(w, r, err)
		return
	}
	limit, offset, err := pagination(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	transactions, err := s.Transactions.ListByAccount(r.Context(), id, limit, offset)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, transactions)
}

func (s Services) transfer(w http.ResponseWriter, r *http.Request) {
	s.post(w, r, "transfer")
}

func (s Services) deposit(w http.ResponseWriter, r *http.Request) {
	s.post(w, r, "deposit")
}

func (s Services) withdraw(w http.ResponseWriter, r *http.Request) {
	s.post(w, r, "withdrawal")
}

func (s Services) post(w http.ResponseWriter, r *http.Request, txType string) {
	userID, err := userFromRequest(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	var req transactionRequest
	if err := decode(r, &req); err != nil {
		writeError(w, r, err)
		return
	}
	accountIDRaw := req.AccountID
	if txType == "transfer" {
		accountIDRaw = req.FromAccountID
	}
	accountID, err := uuid.Parse(accountIDRaw)
	if err != nil {
		writeError(w, r, transactionservice.ErrValidation)
		return
	}
	var counterparty uuid.UUID
	if txType == "transfer" {
		counterparty, err = uuid.Parse(req.ToAccountID)
		if err != nil {
			writeError(w, r, transactionservice.ErrValidation)
			return
		}
	}

	txn, err := s.Transactions.Post(r.Context(), transactionservice.Input{
		ReferenceID:           req.ReferenceID,
		IdempotencyKey:        req.IdempotencyKey,
		Type:                  txType,
		Currency:              req.Currency,
		AmountMinor:           req.AmountMinor,
		Description:           req.Description,
		AccountID:             accountID,
		CounterpartyAccountID: counterparty,
		OwnerID:               userID,
	})
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, txn)
}

func (s Services) getTransaction(w http.ResponseWriter, r *http.Request) {
	userID, err := userFromRequest(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeError(w, r, transactionservice.ErrValidation)
		return
	}
	txn, err := s.Transactions.Get(r.Context(), id)
	if err != nil {
		writeError(w, r, err)
		return
	}
	entries, err := s.Ledger.ListByTransaction(r.Context(), id)
	if err != nil {
		writeError(w, r, err)
		return
	}
	allowed := false
	for _, entry := range entries {
		account, err := s.Accounts.AnyByID(r.Context(), entry.AccountID)
		if err == nil && account.OwnerID != nil && *account.OwnerID == userID {
			allowed = true
			break
		}
	}
	if !allowed {
		writeError(w, r, accountservice.ErrForbidden)
		return
	}
	writeJSON(w, http.StatusOK, txn)
}

func authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := userFromRequest(r); err != nil {
			writeError(w, r, err)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func userFromRequest(r *http.Request) (uuid.UUID, error) {
	if id, ok := r.Context().Value(verifiedUserKey{}).(uuid.UUID); ok {
		return id, nil
	}
	userID, err := uuid.Parse(r.Header.Get("X-User-ID"))
	if err != nil {
		return uuid.Nil, errors.New("unauthorized: missing or invalid X-User-ID")
	}
	return userID, nil
}

func decode(r *http.Request, dst any) error {
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(dst); err != nil {
		return transactionservice.ErrValidation
	}
	return nil
}

func pagination(r *http.Request) (int32, int32, error) {
	limit := 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 200 {
			return 0, 0, transactionservice.ErrValidation
		}
		limit = parsed
	}
	offset := 0
	if raw := r.URL.Query().Get("offset"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			return 0, 0, transactionservice.ErrValidation
		}
		offset = parsed
	}
	return int32(limit), int32(offset), nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	status := http.StatusInternalServerError
	message := "internal server error"

	switch {
	case errors.Is(err, accountservice.ErrNotFound), errors.Is(err, transactionservice.ErrNotFound),
		errors.Is(err, balanceservice.ErrNotFound), errors.Is(err, pgx.ErrNoRows):
		status, message = http.StatusNotFound, err.Error()
	case errors.Is(err, accountservice.ErrForbidden), errors.Is(err, transactionservice.ErrForbidden),
		err.Error() == "unauthorized: missing or invalid X-User-ID":
		status, message = http.StatusForbidden, err.Error()
	case errors.Is(err, accountservice.ErrExists), errors.Is(err, transactionservice.ErrDuplicate),
		errors.Is(err, transactionservice.ErrInProgress):
		status, message = http.StatusConflict, err.Error()
	case errors.Is(err, transactionservice.ErrInsufficientFunds):
		status, message = http.StatusUnprocessableEntity, err.Error()
	case errors.Is(err, accountservice.ErrValidation), errors.Is(err, transactionservice.ErrValidation),
		errors.Is(err, transactionservice.ErrCurrencyMismatch), errors.Is(err, transactionservice.ErrAccountNotActive),
		errors.Is(err, transactionservice.ErrAccountNotFound):
		status, message = http.StatusBadRequest, err.Error()
	default:
		logging.RequestLogger(r.Context()).ErrorContext(r.Context(), "account request failed", logging.DatabaseError(err))
	}
	writeJSON(w, status, map[string]string{"error": message})
}
