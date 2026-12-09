-- +goose Up
CREATE TABLE idempotency_keys (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    scope VARCHAR(50) NOT NULL,
    key TEXT NOT NULL,
    request_hash TEXT NOT NULL,
    response JSONB,
    status VARCHAR(20) NOT NULL DEFAULT 'in_progress',
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    completed_at TIMESTAMPTZ,

    CONSTRAINT idempotency_keys_scope_not_empty
        CHECK (scope <> '' AND scope = BTRIM(scope)),
    CONSTRAINT idempotency_keys_key_not_empty
        CHECK (key <> ''),
    CONSTRAINT idempotency_keys_request_hash_not_empty
        CHECK (request_hash <> ''),
    CONSTRAINT idempotency_keys_status_check
        CHECK (status IN ('in_progress', 'completed', 'failed')),
    CONSTRAINT idempotency_keys_expires_after_created
        CHECK (expires_at > created_at),
    CONSTRAINT idempotency_keys_completed_after_created
        CHECK (completed_at IS NULL OR completed_at >= created_at),
    CONSTRAINT idempotency_keys_scope_key_key
        UNIQUE (scope, key)
);

CREATE INDEX idempotency_keys_expires_idx ON idempotency_keys (expires_at);

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION update_updated_at_column()
RETURNS TRIGGER AS $$
BEGIN
    NEW.updated_at = NOW();
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

-- +goose Down
DROP FUNCTION IF EXISTS update_updated_at_column();
DROP INDEX IF EXISTS idempotency_keys_expires_idx;
DROP TABLE IF EXISTS idempotency_keys;
