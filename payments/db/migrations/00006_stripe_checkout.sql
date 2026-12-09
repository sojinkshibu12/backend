-- +goose Up
ALTER TABLE payments
    ADD COLUMN stripe_session_id TEXT UNIQUE,
    ADD COLUMN stripe_checkout_url TEXT,
    ADD COLUMN stripe_intent_id TEXT UNIQUE;

ALTER TABLE refunds ADD COLUMN stripe_refund_id TEXT UNIQUE;

-- +goose Down
ALTER TABLE refunds DROP COLUMN stripe_refund_id;
ALTER TABLE payments
    DROP COLUMN stripe_intent_id,
    DROP COLUMN stripe_checkout_url,
    DROP COLUMN stripe_session_id;
