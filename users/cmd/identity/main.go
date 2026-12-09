package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sojinkshibu/go-backend/users/identity"
)

func main() {
	var level slog.Level
	if raw := os.Getenv("LOG_LEVEL"); raw != "" && level.UnmarshalText([]byte(raw)) != nil {
		slog.Error("invalid LOG_LEVEL")
		os.Exit(1)
	}
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level})).With("service", "identity")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, logger); err != nil {
		logger.Error("identity server stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, logger *slog.Logger) error {
	address := env("IDENTITY_HTTP_ADDR", "127.0.0.1:8021")
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return errors.New("IDENTITY_HTTP_ADDR must have a host and port")
	}
	secure, err := strconv.ParseBool(env("IDENTITY_SECURE_COOKIES", "false"))
	if err != nil {
		return errors.New("IDENTITY_SECURE_COOKIES must be a boolean")
	}
	ip := net.ParseIP(host)
	if !secure && host != "localhost" && !ip.IsLoopback() {
		return errors.New("a non-loopback identity address requires IDENTITY_SECURE_COOKIES")
	}
	pool, err := pgxpool.New(ctx, env("USERS_DATABASE_URL", "postgres://users_service:users_password@localhost:5433/users?sslmode=disable"))
	if err != nil {
		return errors.New("could not configure users database pool")
	}
	defer pool.Close()
	service, err := identity.New(pool, identity.Config{
		SigningSeed: os.Getenv("IDENTITY_SIGNING_SEED"), Issuer: os.Getenv("IDENTITY_ISSUER"),
		Audience: os.Getenv("IDENTITY_AUDIENCE"), SecureCookies: secure,
	}, logger)
	if err != nil {
		return err
	}
	router := chi.NewRouter()
	router.Use(middleware.Recoverer)
	identity.HandlerFromMux(service, router)
	server := &http.Server{
		Addr: address, Handler: router, ErrorLog: slog.NewLogLogger(logger.Handler(), slog.LevelError),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second,
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", address)
	if err != nil {
		return err
	}
	logger.Info("identity server listening", "address", listener.Addr().String())
	serverErrors := make(chan error, 1)
	go func() { serverErrors <- server.Serve(listener) }()
	select {
	case err := <-serverErrors:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		logger.Info("shutting down identity server")
		return server.Shutdown(shutdown)
	}
}

func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
