-- +goose Up
ALTER TABLE accounts
    ADD COLUMN allow_negative BOOLEAN NOT NULL DEFAULT false;

-- Replace the unconditional checks with a rule that consults the account.
ALTER TABLE account_balances
    DROP CONSTRAINT account_balances_available_non_negative;
ALTER TABLE account_balances
    DROP CONSTRAINT account_balances_pending_non_negative;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION enforce_balance_non_negative()
RETURNS TRIGGER AS $$
DECLARE
    allowed BOOLEAN;
BEGIN
    SELECT allow_negative INTO allowed
    FROM accounts
    WHERE id = NEW.account_id;

    IF COALESCE(allowed, false) = false
       AND (NEW.available_balance < 0 OR NEW.pending_balance < 0) THEN
        RAISE EXCEPTION 'account balance cannot be negative';
    END IF;

    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

CREATE TRIGGER account_balances_non_negative
BEFORE INSERT OR UPDATE ON account_balances
FOR EACH ROW
EXECUTE FUNCTION enforce_balance_non_negative();

-- Platform settlement/clearing accounts represent the platform side of
-- external money movement and are allowed to go negative.
UPDATE accounts SET allow_negative = true WHERE owner_id IS NULL;

-- +goose Down
DROP TRIGGER IF EXISTS account_balances_non_negative ON account_balances;
DROP FUNCTION IF EXISTS enforce_balance_non_negative();
ALTER TABLE account_balances
    ADD CONSTRAINT account_balances_pending_non_negative
        CHECK (pending_balance >= 0);
ALTER TABLE account_balances
    ADD CONSTRAINT account_balances_available_non_negative
        CHECK (available_balance >= 0);
ALTER TABLE accounts DROP COLUMN allow_negative;
