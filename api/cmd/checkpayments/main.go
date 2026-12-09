package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sojinkshibu/go-backend/payments/paymentdb"
)

// Smoke test for the payments database: creates an idempotency key, a payment
// and an outbox event in a single transaction.
func main() {
	ctx := context.Background()

	pool, err := pgxpool.New(
		ctx,
		"postgres://payments_service:payments_password@localhost:5433/payments?sslmode=disable",
	)
	if err != nil {
		log.Fatal("Unable to connect to payments database:", err)
	}
	defer pool.Close()

	if err := pool.Ping(ctx); err != nil {
		log.Fatal("Database ping failed:", err)
	}
	fmt.Println("Payments database connected successfully!")

	tx, err := pool.Begin(ctx)
	if err != nil {
		log.Fatal("Unable to begin transaction:", err)
	}
	defer tx.Rollback(ctx)

	queries := paymentdb.New(tx)
	scope := "payment.create"
	key := uuid.NewString()

	if _, err := queries.CreateIdempotencyKey(ctx, paymentdb.CreateIdempotencyKeyParams{
		Scope:       scope,
		Key:         key,
		RequestHash: "smoke-test-request-hash",
		ExpiresAt:   time.Now().Add(time.Hour),
	}); err != nil {
		log.Fatal("Failed to create idempotency key:", err)
	}

	payment, err := queries.CreatePayment(ctx, paymentdb.CreatePaymentParams{
		CustomerID:       uuid.New(),
		AmountMinor:      1999, // $19.99, int64 minor units — never float64
		Currency:         "USD",
		Status:           "pending",
		IdempotencyScope: scope,
		IdempotencyKey:   key,
	})
	if err != nil {
		log.Fatal("Failed to create payment:", err)
	}

	if _, err := queries.CreateOutboxEvent(ctx, paymentdb.CreateOutboxEventParams{
		AggregateType: "payment",
		AggregateID:   payment.ID,
		EventType:     "payment.created",
		Payload:       []byte(`{"status":"pending"}`),
		AvailableAt:   time.Now(),
	}); err != nil {
		log.Fatal("Failed to create outbox event:", err)
	}

	if err := tx.Commit(ctx); err != nil {
		log.Fatal("Failed to commit transaction:", err)
	}

	fmt.Println("Payment created successfully!")
	fmt.Println("ID:", payment.ID)
	fmt.Println("Amount (minor units):", payment.AmountMinor)
	fmt.Println("Currency:", payment.Currency)
}
