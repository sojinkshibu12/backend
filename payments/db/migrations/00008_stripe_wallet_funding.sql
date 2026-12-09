-- +goose Up
ALTER TABLE payments
    ADD COLUMN wallet_account_id UUID,
    ADD COLUMN wallet_credit_transaction_id UUID,
    ADD COLUMN wallet_credit_due_at TIMESTAMPTZ,
    ADD CONSTRAINT payments_wallet_funding_scope CHECK (
        wallet_account_id IS NULL OR idempotency_scope = 'stripe.checkout'
    );

ALTER TABLE refunds
    ADD COLUMN wallet_debit_transaction_id UUID,
    ADD COLUMN wallet_restore_transaction_id UUID,
    ADD COLUMN wallet_refund_started_at TIMESTAMPTZ,
    ADD COLUMN wallet_refund_due_at TIMESTAMPTZ,
    ADD COLUMN wallet_refund_issue TEXT;

CREATE INDEX payments_stripe_owner_history_idx
    ON payments (customer_id, created_at DESC, id DESC)
    WHERE idempotency_scope = 'stripe.checkout';

CREATE INDEX payments_wallet_credit_due_idx ON payments (wallet_credit_due_at, id)
    WHERE wallet_credit_due_at IS NOT NULL;

CREATE INDEX refunds_wallet_refund_due_idx ON refunds (wallet_refund_due_at, id)
    WHERE wallet_refund_due_at IS NOT NULL;

-- +goose Down
DROP INDEX refunds_wallet_refund_due_idx;
DROP INDEX payments_wallet_credit_due_idx;
DROP INDEX payments_stripe_owner_history_idx;
ALTER TABLE refunds DROP COLUMN wallet_refund_issue, DROP COLUMN wallet_refund_due_at,
    DROP COLUMN wallet_refund_started_at, DROP COLUMN wallet_restore_transaction_id,
    DROP COLUMN wallet_debit_transaction_id;
ALTER TABLE payments DROP CONSTRAINT payments_wallet_funding_scope,
    DROP COLUMN wallet_credit_due_at, DROP COLUMN wallet_credit_transaction_id, DROP COLUMN wallet_account_id;
