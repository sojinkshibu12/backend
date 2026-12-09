-- +goose Up
CREATE TABLE account_balances (
    account_id UUID PRIMARY KEY REFERENCES accounts(id) ON DELETE RESTRICT,
    available_balance BIGINT NOT NULL DEFAULT 0,
    pending_balance BIGINT NOT NULL DEFAULT 0,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    -- Overdrafts are not enabled in v1. Reversals and entries are the only
    -- supported way to change a balance.
    CONSTRAINT account_balances_available_non_negative
        CHECK (available_balance >= 0),
    CONSTRAINT account_balances_pending_non_negative
        CHECK (pending_balance >= 0)
);

CREATE TRIGGER account_balances_updated_at_trigger
BEFORE UPDATE ON account_balances
FOR EACH ROW
EXECUTE FUNCTION update_updated_at_column();

-- +goose Down
DROP TRIGGER IF EXISTS account_balances_updated_at_trigger ON account_balances;
DROP TABLE IF EXISTS account_balances;
