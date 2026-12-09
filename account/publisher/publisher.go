// Package publisher drains the transactional outbox to Kafka. Events carry a
// stable event_id header so consumers can tolerate duplicate delivery.
package publisher

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/segmentio/kafka-go"
	"github.com/sojinkshibu/go-backend/account/accountdb"
	"github.com/sojinkshibu/go-backend/account/logging"
	"github.com/sojinkshibu/go-backend/account/repository"
)

type Publisher struct {
	store    *repository.Store
	writer   *kafka.Writer
	logger   *slog.Logger
	batch    int32
	interval time.Duration
}

func New(store *repository.Store, brokers []string) *Publisher {
	return &Publisher{
		store: store,
		writer: &kafka.Writer{
			Addr:         kafka.TCP(brokers...),
			Balancer:     &kafka.LeastBytes{},
			RequiredAcks: kafka.RequireAll,
		},
		logger:   slog.Default().With("component", "outbox"),
		batch:    20,
		interval: 500 * time.Millisecond,
	}
}

// EnsureTopics creates the standard event topics if they are missing.
func EnsureTopics(brokers []string, topics ...string) error {
	if len(brokers) == 0 {
		return errors.New("no Kafka brokers configured")
	}
	conn, err := kafka.Dial("tcp", brokers[0])
	if err != nil {
		return err
	}
	defer conn.Close()

	for _, topic := range topics {
		err := conn.CreateTopics(kafka.TopicConfig{
			Topic: topic, NumPartitions: 1, ReplicationFactor: 1,
		})
		if err != nil && !strings.Contains(err.Error(), "already exists") {
			return err
		}
	}
	return nil
}

// Run polls and publishes until the context is cancelled.
func (p *Publisher) Run(ctx context.Context) error {
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return p.writer.Close()
		case <-ticker.C:
			if err := p.publishBatch(ctx); err != nil && ctx.Err() == nil {
				p.logger.ErrorContext(ctx, "outbox batch failed", logging.DatabaseError(err))
			}
		}
	}
}

func (p *Publisher) publishBatch(ctx context.Context) error {
	return p.store.WithTx(ctx, func(q accountdb.Querier) error {
		events, err := q.ClaimPendingOutboxEvents(ctx, p.batch)
		if err != nil {
			return err
		}
		for _, event := range events {
			message := kafka.Message{
				Topic: event.EventType,
				Key:   []byte(event.AggregateID.String()),
				Value: event.Payload,
				Headers: []kafka.Header{
					{Key: "event_id", Value: []byte(event.ID.String())},
					{Key: "event_type", Value: []byte(event.EventType)},
				},
			}
			if err := p.writer.WriteMessages(ctx, message); err != nil {
				retrySeconds := int32(backoffSeconds(event.Attempts))
				if ctx.Err() == nil {
					p.logger.WarnContext(ctx, "Kafka delivery failed",
						"event_id", event.ID, "topic", event.EventType,
						"attempt", event.Attempts+1, "retry_in_seconds", retrySeconds, "error", err)
				}
				markErr := q.MarkOutboxFailed(ctx, accountdb.MarkOutboxFailedParams{
					ID:           event.ID,
					RetrySeconds: retrySeconds,
					LastError:    pgtype.Text{String: err.Error(), Valid: true},
				})
				if markErr != nil {
					return markErr
				}
				continue
			}
			if err := q.MarkOutboxPublished(ctx, event.ID); err != nil {
				return err
			}
			p.logger.DebugContext(ctx, "Kafka event sent", "event_id", event.ID, "topic", event.EventType)
		}
		return nil
	})
}

func backoffSeconds(attempts int32) int64 {
	seconds := int64(1) << min(attempts, 8)
	if seconds > 300 {
		return 300
	}
	return seconds
}
