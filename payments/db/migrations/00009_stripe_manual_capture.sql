-- +goose Up
ALTER TABLE payments ADD COLUMN stripe_manual_capture BOOLEAN NOT NULL DEFAULT FALSE,
    ADD CONSTRAINT payments_manual_capture_wallet CHECK (
        NOT stripe_manual_capture OR (idempotency_scope = 'stripe.checkout' AND wallet_account_id IS NOT NULL)
    );

-- +goose Down
ALTER TABLE payments DROP CONSTRAINT payments_manual_capture_wallet, DROP COLUMN stripe_manual_capture;
