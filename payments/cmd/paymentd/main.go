package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sojinkshibu/go-backend/payments/internal/httpapi"
	"github.com/sojinkshibu/go-backend/payments/internal/transactions"
	"github.com/sojinkshibu/go-backend/payments/servicetoken"
)

func main() {
	generateKey := flag.Bool("generate-service-key", false, "generate a gateway seed and payment service public key as JSON")
	flag.Parse()
	if *generateKey {
		seed, public, err := servicetoken.GenerateKey()
		if err == nil {
			err = json.NewEncoder(os.Stdout).Encode(map[string]string{"seed": seed, "public_key": public})
		}
		if err != nil {
			slog.Error("could not output service keys")
			os.Exit(1)
		}
		return
	}
	var level slog.Level
	if raw := os.Getenv("LOG_LEVEL"); raw != "" && level.UnmarshalText([]byte(raw)) != nil {
		slog.Error("invalid LOG_LEVEL")
		os.Exit(1)
	}
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level})).With("service", "payments")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, logger); err != nil {
		logger.Error("payment server stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, logger *slog.Logger) error {
	verifier, err := servicetoken.NewVerifier(os.Getenv("PAYMENTS_GATEWAY_PUBLIC_KEY"))
	if err != nil {
		return err
	}
	dsn := env("PAYMENTS_DATABASE_URL", "postgres://payments_service:payments_password@localhost:5433/payments?sslmode=disable")
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return errors.New("could not configure payments database pool")
	}
	defer pool.Close()
	addr := env("PAYMENTS_HTTP_ADDR", "127.0.0.1:8023")
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	server := &http.Server{Addr: addr, Handler: httpapi.New(transactions.New(pool), verifier, logger),
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 25 * time.Second, IdleTimeout: 60 * time.Second,
	}
	serverErrors := make(chan error, 1)
	go func() { serverErrors <- server.Serve(listener) }()
	logger.Info("payments server listening", "address", listener.Addr().String())
	select {
	case err := <-serverErrors:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		defer server.Close()
		return server.Shutdown(shutdown)
	}
}

func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
