-- +goose Up
CREATE TABLE payment_events (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    payment_id UUID NOT NULL REFERENCES payments(id) ON DELETE RESTRICT,
    event_type VARCHAR(50) NOT NULL,
    payload JSONB NOT NULL DEFAULT '{}'::jsonb,
    occurred_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT payment_events_event_type_check
        CHECK (event_type IN (
            'created', 'authorized', 'captured',
            'failed', 'canceled', 'refunded'
        ))
);

CREATE INDEX payment_events_payment_occurred_idx
    ON payment_events (payment_id, occurred_at DESC);

-- +goose Down
DROP INDEX IF EXISTS payment_events_payment_occurred_idx;
DROP TABLE IF EXISTS payment_events;
