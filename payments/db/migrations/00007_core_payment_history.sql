-- +goose Up
CREATE INDEX payments_core_owner_history_idx
    ON payments (customer_id, created_at DESC, id DESC)
    WHERE idempotency_scope = 'payment.core';

-- +goose Down
DROP INDEX payments_core_owner_history_idx;
