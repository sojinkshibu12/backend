-- +goose Up
CREATE TABLE refunds (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    payment_id UUID NOT NULL REFERENCES payments(id) ON DELETE RESTRICT,
    event_id UUID REFERENCES payment_events(id) ON DELETE SET NULL,

    amount_minor BIGINT NOT NULL,
    currency CHAR(3) NOT NULL,
    status VARCHAR(20) NOT NULL DEFAULT 'pending',
    reason TEXT,

    idempotency_scope VARCHAR(50) NOT NULL,
    idempotency_key TEXT NOT NULL,

    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT refunds_amount_positive
        CHECK (amount_minor > 0),
    CONSTRAINT refunds_currency_iso
        CHECK (currency ~ '^[A-Z]{3}$'),
    CONSTRAINT refunds_status_check
        CHECK (status IN ('pending', 'succeeded', 'failed', 'canceled')),
    CONSTRAINT refunds_idempotency_scope_not_empty
        CHECK (idempotency_scope <> '' AND idempotency_scope = BTRIM(idempotency_scope)),
    CONSTRAINT refunds_idempotency_key_not_empty
        CHECK (idempotency_key <> ''),
    CONSTRAINT refunds_idempotency_key_fkey
        FOREIGN KEY (idempotency_scope, idempotency_key)
        REFERENCES idempotency_keys (scope, key)
        ON UPDATE RESTRICT ON DELETE RESTRICT,
    CONSTRAINT refunds_idempotency_key_key
        UNIQUE (idempotency_scope, idempotency_key)
);

CREATE INDEX refunds_payment_created_idx ON refunds (payment_id, created_at DESC);
CREATE INDEX refunds_status_created_idx ON refunds (status, created_at DESC);

-- Note: "refund amount <= payment amount" cannot be a CHECK constraint because it
-- spans rows/tables. Enforce it in the service layer when issuing a refund.

CREATE TRIGGER refunds_updated_at_trigger
BEFORE UPDATE ON refunds
FOR EACH ROW
EXECUTE FUNCTION update_updated_at_column();

-- +goose Down
DROP TRIGGER IF EXISTS refunds_updated_at_trigger ON refunds;
DROP INDEX IF EXISTS refunds_status_created_idx;
DROP INDEX IF EXISTS refunds_payment_created_idx;
DROP TABLE IF EXISTS refunds;
