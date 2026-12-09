-- +goose Up
CREATE TABLE payments (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),

    -- External reference to the users database; no cross-database FK.
    customer_id UUID NOT NULL,

    -- Money is always BIGINT minor units + ISO-4217 CHAR(3) currency.
    amount_minor BIGINT NOT NULL,
    currency CHAR(3) NOT NULL,

    status VARCHAR(20) NOT NULL DEFAULT 'pending',

    idempotency_scope VARCHAR(50) NOT NULL,
    idempotency_key TEXT NOT NULL,

    description TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT payments_amount_positive
        CHECK (amount_minor > 0),
    CONSTRAINT payments_currency_iso
        CHECK (currency ~ '^[A-Z]{3}$'),
    CONSTRAINT payments_status_check
        CHECK (status IN ('pending', 'authorized', 'captured', 'failed', 'canceled')),
    CONSTRAINT payments_idempotency_scope_not_empty
        CHECK (idempotency_scope <> '' AND idempotency_scope = BTRIM(idempotency_scope)),
    CONSTRAINT payments_idempotency_key_not_empty
        CHECK (idempotency_key <> ''),
    CONSTRAINT payments_idempotency_key_fkey
        FOREIGN KEY (idempotency_scope, idempotency_key)
        REFERENCES idempotency_keys (scope, key)
        ON UPDATE RESTRICT ON DELETE RESTRICT,
    CONSTRAINT payments_idempotency_key_key
        UNIQUE (idempotency_scope, idempotency_key)
);

CREATE INDEX payments_customer_created_idx ON payments (customer_id, created_at DESC);
CREATE INDEX payments_status_created_idx ON payments (status, created_at DESC);
CREATE INDEX payments_created_at_idx ON payments (created_at DESC);

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION update_updated_at_column()
RETURNS TRIGGER AS $$
BEGIN
    NEW.updated_at = NOW();
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

CREATE TRIGGER payments_updated_at_trigger
BEFORE UPDATE ON payments
FOR EACH ROW
EXECUTE FUNCTION update_updated_at_column();

-- +goose Down
DROP TRIGGER IF EXISTS payments_updated_at_trigger ON payments;
DROP FUNCTION IF EXISTS update_updated_at_column();
DROP INDEX IF EXISTS payments_created_at_idx;
DROP INDEX IF EXISTS payments_status_created_idx;
DROP INDEX IF EXISTS payments_customer_created_idx;
DROP TABLE IF EXISTS payments;
