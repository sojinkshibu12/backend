-- +goose Up
CREATE TABLE outbox (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    aggregate_type VARCHAR(50) NOT NULL,
    aggregate_id UUID NOT NULL,
    event_type VARCHAR(100) NOT NULL,
    payload JSONB NOT NULL,

    status VARCHAR(20) NOT NULL DEFAULT 'pending',
    attempts INT NOT NULL DEFAULT 0,
    available_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    published_at TIMESTAMPTZ,
    last_error TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT outbox_aggregate_type_not_empty
        CHECK (aggregate_type <> '' AND aggregate_type = BTRIM(aggregate_type)),
    CONSTRAINT outbox_event_type_not_empty
        CHECK (event_type <> ''),
    CONSTRAINT outbox_status_check
        CHECK (status IN ('pending', 'published', 'failed')),
    CONSTRAINT outbox_attempts_non_negative
        CHECK (attempts >= 0),
    CONSTRAINT outbox_published_after_created
        CHECK (published_at IS NULL OR published_at >= created_at)
);

CREATE INDEX outbox_pending_idx
    ON outbox (available_at)
    WHERE status IN ('pending', 'failed');
CREATE INDEX outbox_aggregate_idx ON outbox (aggregate_type, aggregate_id);

-- +goose Down
DROP INDEX IF EXISTS outbox_aggregate_idx;
DROP INDEX IF EXISTS outbox_pending_idx;
DROP TABLE IF EXISTS outbox;
