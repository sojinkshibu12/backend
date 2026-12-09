package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/sojinkshibu/go-backend/payments/servicetoken"
)

func main() {
	var level slog.Level
	if value := os.Getenv("LOG_LEVEL"); value != "" && level.UnmarshalText([]byte(value)) != nil {
		slog.Error("invalid LOG_LEVEL")
		os.Exit(1)
	}
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level})).With("service", "gateway")
	cfg, err := loadConfig(os.Getenv("GATEWAY_CONFIG"), os.Getenv("GATEWAY_HTTP_ADDR"))
	if err != nil {
		logger.Error("invalid gateway configuration", "error", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := serve(ctx, cfg, logger); err != nil {
		logger.Error("gateway stopped", "error", err)
		os.Exit(1)
	}
}

func serve(ctx context.Context, cfg config, logger *slog.Logger) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var serviceSigner *servicetoken.Signer
	if seed := os.Getenv("GATEWAY_PAYMENT_SIGNING_SEED"); seed != "" {
		signer, err := servicetoken.NewSigner(seed)
		if err != nil {
			return err
		}
		serviceSigner = signer
	}
	keys := newJWKSCache(cfg.JWKS)
	if err := keys.refresh(ctx); err != nil {
		logger.Warn("initial JWKS fetch failed", "error", err)
	}
	go keys.refreshPeriodically(ctx, logger)

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = (&net.Dialer{Timeout: min(3*time.Second, cfg.UpstreamTimeout.Duration), KeepAlive: 30 * time.Second}).DialContext
	transport.ResponseHeaderTimeout = cfg.UpstreamTimeout.Duration
	defer transport.CloseIdleConnections()
	server := &http.Server{
		Addr: cfg.Listen, Handler: newGateway(cfg, keys, serviceSigner, transport, logger),
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second,
		IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32 << 10,
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.Listen)
	if err != nil {
		return err
	}
	logger.Info("gateway listening", "address", listener.Addr().String())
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
		logger.Info("shutting down gateway")
		defer server.Close()
		return server.Shutdown(shutdown)
	}
}
