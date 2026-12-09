// Package outbox writes events in the same transaction as the domain changes.
package outbox

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/sojinkshibu/go-backend/account/accountdb"
)

// Write appends an event to the transactional outbox.
func Write(ctx context.Context, q accountdb.Querier, aggregateType string, aggregateID uuid.UUID, eventType string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = q.CreateOutboxEvent(ctx, accountdb.CreateOutboxEventParams{
		AggregateType: aggregateType,
		AggregateID:   aggregateID,
		EventType:     eventType,
		Payload:       data,
		AvailableAt:   time.Now(),
	})
	return err
}
