package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/segmentio/kafka-go"
	"github.com/sojinkshibu/go-backend/account/logging"
)

func consumeWalletEvents(ctx context.Context, pool *pgxpool.Pool, brokers, topics []string, logger *slog.Logger) {
	logger = logger.With("component", "wallet-consumer")
	reader := kafka.NewReader(kafka.ReaderConfig{
		Brokers: brokers, GroupID: "wallet-activity-v1", GroupTopics: topics,
		MinBytes: 1, MaxBytes: 1 << 20, StartOffset: kafka.FirstOffset,
	})
	defer reader.Close()

	for ctx.Err() == nil {
		message, err := reader.FetchMessage(ctx)
		if err != nil {
			if ctx.Err() == nil {
				logger.Warn("could not fetch wallet event", "error", err)
				waitForKafka(ctx)
			}
			continue
		}

		var id uuid.UUID
		for _, header := range message.Headers {
			if header.Key == "event_id" {
				id, _ = uuid.ParseBytes(header.Value)
				break
			}
		}
		aggregateID, keyErr := uuid.ParseBytes(message.Key)
		if id == uuid.Nil || keyErr != nil || !json.Valid(message.Value) {
			logger.Warn("skipping invalid wallet event", "topic", message.Topic, "offset", message.Offset)
		} else {
			// Commit the database write first. Kafka replay after a failed offset
			// commit is harmless because event_id is unique.
			for ctx.Err() == nil {
				_, err := pool.Exec(ctx, `INSERT INTO consumed_wallet_events
					(event_id, topic, aggregate_id, payload) VALUES ($1, $2, $3, $4)
					ON CONFLICT (event_id) DO NOTHING`, id, message.Topic, aggregateID, message.Value)
				if err == nil {
					break
				}
				logger.Error("could not store wallet event", "event_id", id, logging.DatabaseError(err))
				waitForKafka(ctx)
			}
		}
		for ctx.Err() == nil {
			if err := reader.CommitMessages(ctx, message); err == nil {
				break
			} else if ctx.Err() == nil {
				logger.Warn("could not commit wallet event offset", "topic", message.Topic, "error", err)
				waitForKafka(ctx)
			}
		}
	}
}

func waitForKafka(ctx context.Context) {
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}
