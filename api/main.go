package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	accountservice "github.com/sojinkshibu/go-backend/account/account"
	balanceservice "github.com/sojinkshibu/go-backend/account/balance"
	"github.com/sojinkshibu/go-backend/account/handler"
	ledgerservice "github.com/sojinkshibu/go-backend/account/ledger"
	"github.com/sojinkshibu/go-backend/account/logging"
	"github.com/sojinkshibu/go-backend/account/publisher"
	accountrepo "github.com/sojinkshibu/go-backend/account/repository"
	transactionservice "github.com/sojinkshibu/go-backend/account/transaction"
	"github.com/sojinkshibu/go-backend/users/identity"
)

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
	addr := env("HTTP_ADDR", "127.0.0.1:8020")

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

	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		logger.Error("HTTP_ADDR must have a host and port")
		return 1
	}
	origin, err := url.Parse(env("APP_ORIGIN", "http://"+net.JoinHostPort("localhost", port)))
	if err != nil || !validOrigin(origin) {
		logger.Error("APP_ORIGIN must be HTTPS or a loopback HTTP origin")
		return 1
	}
	if origin.Scheme == "http" && !loopbackHost(host) {
		logger.Error("HTTP_ADDR must use a loopback host when APP_ORIGIN uses HTTP")
		return 1
	}
	demoLedger := os.Getenv("ENABLE_DEMO_LEDGER") == "true" && origin.Scheme == "http"

	accountStore := accountrepo.New(accountsPool)
	queries := accountStore.Queries()
	accounts := accountservice.New(queries, accountStore)
	balances := balanceservice.New(queries)
	ledger := ledgerservice.New(queries)
	transactions := transactionservice.New(queries, accountStore)

	auth, err := identity.New(usersPool, identity.Config{
		SigningSeed: os.Getenv("IDENTITY_SIGNING_SEED"), Issuer: os.Getenv("IDENTITY_ISSUER"),
		Audience: os.Getenv("IDENTITY_AUDIENCE"), SecureCookies: origin.Scheme == "https", DemoLedger: demoLedger,
		ProvisionWallet: func(ctx context.Context, id uuid.UUID, currency string) error {
			_, err := accounts.CreateForUser(ctx, id, currency, "Main wallet")
			return err
		},
	}, logger)
	if err != nil {
		logger.Error("could not configure identity", "error", err)
		return 1
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", auth.Health)
	mux.HandleFunc("GET /readyz", auth.Ready)
	mux.HandleFunc("GET /.well-known/jwks.json", auth.JWKS)
	mux.HandleFunc("POST /api/users", auth.Register)
	mux.HandleFunc("POST /api/session", auth.Login)
	mux.HandleFunc("POST /api/session/refresh", auth.Refresh)
	mux.HandleFunc("GET /api/session", auth.Profile)
	mux.HandleFunc("DELETE /api/session", auth.Logout)
	mux.HandleFunc("GET /api/admin/session", auth.AdminProfile)
	wallet := handler.NewWithPrefix("/api", handler.Services{
		Accounts:     accounts,
		Transactions: transactions,
		Balances:     balances,
		Ledger:       ledger,
	})
	mux.Handle("/api/", auth.Protect(func(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
		r.Header.Del("X-User-ID")
		r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
		accountRequest := handler.WithVerifiedUser(r, id)
		wallet.ServeHTTP(w, accountRequest)
		r.Pattern = accountRequest.Pattern
	}))
	if !demoLedger {
		for _, path := range []string{"/api/transactions/deposit", "/api/transactions/withdraw"} {
			mux.HandleFunc("POST "+path, auth.Protect(func(w http.ResponseWriter, _ *http.Request, _ uuid.UUID) {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "Manual ledger funding and withdrawal are only available in local demo mode."})
			}))
		}
	}
	fx, err := newFXMarket(os.Getenv("WALLET_FX_RATES"), transactions)
	if err != nil {
		logger.Error("currency conversion configuration failed", "error", err)
		return 1
	}
	mux.HandleFunc("GET /api/fx/quote", auth.Protect(fx.quote))
	mux.HandleFunc("POST /api/fx/convert", auth.Protect(fx.convert))
	frontend := webApp()
	for _, path := range []string{"/{$}", "/app.js", "/style.css"} {
		mux.Handle("GET "+path, frontend)
	}

	closePayments, err := configurePayments(ctx, mux, auth, origin, accounts, transactions, logger)
	if err != nil {
		logger.Error("payments configuration failed", "error", err)
		return 1
	}
	defer closePayments()

	standardTopics := []string{
		"account.created", "transaction.initiated", "transaction.posted",
		"transaction.failed", "balance.updated",
	}
	if err := publisher.EnsureTopics(brokers, standardTopics...); err != nil {
		logger.Warn("could not ensure Kafka topics", "error", err)
	}

	events := publisher.New(accountStore, brokers)
	go consumeWalletEvents(ctx, accountsPool, brokers, standardTopics, logger)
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
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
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
