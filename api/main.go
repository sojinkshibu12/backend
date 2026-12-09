package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	accountservice "github.com/sojinkshibu/go-backend/account/account"
	balanceservice "github.com/sojinkshibu/go-backend/account/balance"
	"github.com/sojinkshibu/go-backend/account/handler"
	ledgerservice "github.com/sojinkshibu/go-backend/account/ledger"
	"github.com/sojinkshibu/go-backend/account/logging"
	"github.com/sojinkshibu/go-backend/account/publisher"
	accountrepo "github.com/sojinkshibu/go-backend/account/repository"
	transactionservice "github.com/sojinkshibu/go-backend/account/transaction"
	"github.com/sojinkshibu/go-backend/users/userdb"
)

var (
	currencyPattern = regexp.MustCompile(`^[A-Z]{3}$`)
	emailPattern    = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s]+$`)
)

type registerRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
	Currency string `json:"currency"`
}

func main() {
	logger, err := newLogger(os.Stderr, env("LOG_FORMAT", "json"), env("LOG_LEVEL", "info"))
	if err != nil {
		slog.Error("invalid logging configuration", "error", err)
		os.Exit(1)
	}
	logger = logger.With("service", "wallet-api")
	slog.SetDefault(logger)
	os.Exit(run(logger))
}

func run(logger *slog.Logger) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	usersURL := env("USERS_DATABASE_URL", "postgres://users_service:users_password@localhost:5433/users?sslmode=disable")
	accountsURL := env("ACCOUNTS_DATABASE_URL", "postgres://account_service:account_password@localhost:5433/accounts?sslmode=disable")
	brokers := strings.Split(env("KAFKA_BROKERS", "localhost:9092"), ",")
	addr := env("HTTP_ADDR", ":8080")

	usersPool, err := pgxpool.New(ctx, usersURL)
	if err != nil {
		logger.Error("could not configure database pool", "database", "users", logging.DatabaseError(err))
		return 1
	}
	defer usersPool.Close()
	accountsPool, err := pgxpool.New(ctx, accountsURL)
	if err != nil {
		logger.Error("could not configure database pool", "database", "accounts", logging.DatabaseError(err))
		return 1
	}
	defer accountsPool.Close()

	if err := usersPool.Ping(ctx); err != nil {
		logger.Error("database ping failed", "database", "users", logging.DatabaseError(err))
		return 1
	}
	if err := accountsPool.Ping(ctx); err != nil {
		logger.Error("database ping failed", "database", "accounts", logging.DatabaseError(err))
		return 1
	}
	logger.Debug("database pools ready")

	accountStore := accountrepo.New(accountsPool)
	queries := accountStore.Queries()
	accounts := accountservice.New(queries, accountStore)
	balances := balanceservice.New(queries)
	ledger := ledgerservice.New(queries)
	transactions := transactionservice.New(queries, accountStore)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("POST /api/users", registerUser(usersPool, accounts))
	mux.Handle("/api/", handler.NewWithPrefix("/api", handler.Services{
		Accounts:     accounts,
		Transactions: transactions,
		Balances:     balances,
		Ledger:       ledger,
	}))

	standardTopics := []string{
		"account.created", "transaction.initiated", "transaction.posted",
		"transaction.failed", "balance.updated",
	}
	if err := publisher.EnsureTopics(brokers, standardTopics...); err != nil {
		logger.Warn("could not ensure Kafka topics", "error", err)
	}

	events := publisher.New(accountStore, brokers)
	go func() {
		if err := events.Run(ctx); err != nil {
			logger.Error("outbox publisher stopped with an error", "error", err)
		}
	}()

	server := &http.Server{
		Addr:              addr,
		Handler:           logging.LogRequests(logger, mux),
		ErrorLog:          slog.NewLogLogger(logger.With("component", "http").Handler(), slog.LevelError),
		ReadHeaderTimeout: 5 * time.Second,
	}
	serverErrors := make(chan error, 1)
	go func() { serverErrors <- server.ListenAndServe() }()

	logger.Info("starting HTTP server", "address", addr)
	select {
	case err := <-serverErrors:
		stop()
		if !errors.Is(err, http.ErrServerClosed) {
			logger.Error("HTTP server stopped with an error", "error", err)
			return 1
		}
		return 0
	case <-ctx.Done():
	}
	logger.Info("shutting down HTTP server")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		logger.Error("HTTP server shutdown failed", "error", err)
		return 1
	}
	logger.Info("HTTP server stopped")
	return 0
}

// registerUser creates a user and immediately provisions the default wallet.
// If provisioning fails, the user is removed so no orphan can remain.
func registerUser(usersPool *pgxpool.Pool, accounts *accountservice.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req registerRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request"})
			return
		}
		if !emailPattern.MatchString(req.Email) || len(req.Password) < 8 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid email or password"})
			return
		}
		if req.Currency == "" {
			req.Currency = "INR"
		}
		if !currencyPattern.MatchString(req.Currency) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid currency"})
			return
		}

		// TODO: replace with bcrypt/argon2id before production use.
		sum := sha256.Sum256([]byte(req.Password))
		userQueries := userdb.New(usersPool)
		user, err := userQueries.CreateUser(r.Context(), userdb.CreateUserParams{
			Email: req.Email, PasswordHash: hex.EncodeToString(sum[:]),
		})
		if err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "email already registered"})
				return
			}
			logging.RequestLogger(r.Context()).ErrorContext(r.Context(), "could not create user", logging.DatabaseError(err))
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create user"})
			return
		}

		if _, err := accounts.CreateForUser(r.Context(), user.ID, req.Currency, "Main wallet"); err != nil {
			logger := logging.RequestLogger(r.Context())
			logger.ErrorContext(r.Context(), "could not provision user wallet", logging.DatabaseError(err))
			if err := userQueries.DeleteUser(r.Context(), user.ID); err != nil {
				logger.ErrorContext(r.Context(), "could not roll back user registration", logging.DatabaseError(err))
			}
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not provision account"})
			return
		}

		writeJSON(w, http.StatusCreated, map[string]any{
			"id": user.ID, "email": user.Email, "currency": req.Currency,
		})
	}
}

func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
