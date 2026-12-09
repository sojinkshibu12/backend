-- +goose Up
CREATE TABLE transactions (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    reference_id VARCHAR(100) NOT NULL,
    transaction_type VARCHAR(20) NOT NULL,
    status VARCHAR(20) NOT NULL DEFAULT 'pending',
    currency CHAR(3) NOT NULL,
    amount_minor BIGINT NOT NULL,
    description TEXT,
    idempotency_scope VARCHAR(50) NOT NULL DEFAULT 'transaction',
    idempotency_key TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    posted_at TIMESTAMPTZ,

    CONSTRAINT transactions_amount_positive
        CHECK (amount_minor > 0),
    CONSTRAINT transactions_currency_iso
        CHECK (currency ~ '^[A-Z]{3}$'),
    CONSTRAINT transactions_type_check
        CHECK (transaction_type IN ('deposit', 'withdrawal', 'transfer', 'reversal')),
    CONSTRAINT transactions_status_check
        CHECK (status IN ('pending', 'posted', 'failed', 'reversed')),
    CONSTRAINT transactions_posted_at_check
        CHECK (status <> 'posted' OR posted_at IS NOT NULL),
    CONSTRAINT transactions_reference_key
        UNIQUE (reference_id),
    CONSTRAINT transactions_idempotency_key_key
        UNIQUE (idempotency_scope, idempotency_key),
    CONSTRAINT transactions_idempotency_key_fkey
        FOREIGN KEY (idempotency_scope, idempotency_key)
        REFERENCES idempotency_keys (scope, key)
        ON UPDATE RESTRICT ON DELETE RESTRICT
);

CREATE INDEX transactions_created_at_idx ON transactions (created_at DESC);
CREATE INDEX transactions_type_status_idx
    ON transactions (transaction_type, status, created_at DESC);

-- +goose Down
DROP INDEX IF EXISTS transactions_type_status_idx;
DROP INDEX IF EXISTS transactions_created_at_idx;
DROP TABLE IF EXISTS transactions;
