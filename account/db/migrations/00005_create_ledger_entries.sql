-- +goose Up
CREATE TABLE ledger_entries (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    transaction_id UUID NOT NULL REFERENCES transactions(id) ON DELETE RESTRICT,
    account_id UUID NOT NULL REFERENCES accounts(id) ON DELETE RESTRICT,
    entry_type VARCHAR(6) NOT NULL,
    amount_minor BIGINT NOT NULL,
    currency CHAR(3) NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT ledger_entries_entry_type_check
        CHECK (entry_type IN ('debit', 'credit')),
    CONSTRAINT ledger_entries_amount_positive
        CHECK (amount_minor > 0),
    CONSTRAINT ledger_entries_currency_iso
        CHECK (currency ~ '^[A-Z]{3}$')
);

CREATE INDEX ledger_entries_transaction_idx ON ledger_entries (transaction_id);
CREATE INDEX ledger_entries_account_created_idx
    ON ledger_entries (account_id, created_at DESC);

-- Posted entries are immutable. Corrections must use a reversal transaction.
-- Maintenance work can temporarily set: SET ledger.admin = 'on'.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION prevent_ledger_mutation()
RETURNS TRIGGER AS $$
BEGIN
    IF COALESCE(current_setting('ledger.admin', true), '') <> 'on' THEN
        RAISE EXCEPTION 'ledger entries are immutable; use a reversal transaction';
    END IF;

    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

CREATE TRIGGER ledger_entries_immutable
BEFORE UPDATE OR DELETE ON ledger_entries
FOR EACH ROW
EXECUTE FUNCTION prevent_ledger_mutation();

-- Deferred check: at COMMIT, every transaction must be balanced per currency.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION validate_balanced_transaction()
RETURNS TRIGGER AS $$
DECLARE
    target_id UUID;
BEGIN
    target_id := COALESCE(NEW.transaction_id, OLD.transaction_id);

    IF EXISTS (
        SELECT 1
        FROM ledger_entries e
        WHERE e.transaction_id = target_id
        GROUP BY e.currency
        HAVING SUM(CASE WHEN e.entry_type = 'debit' THEN e.amount_minor ELSE 0 END)
            <> SUM(CASE WHEN e.entry_type = 'credit' THEN e.amount_minor ELSE 0 END)
    ) THEN
        RAISE EXCEPTION 'unbalanced transaction: %', target_id;
    END IF;

    RETURN NULL;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

CREATE CONSTRAINT TRIGGER ledger_entries_balanced
AFTER INSERT OR UPDATE OR DELETE ON ledger_entries
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW
EXECUTE FUNCTION validate_balanced_transaction();

-- +goose Down
DROP TRIGGER IF EXISTS ledger_entries_balanced ON ledger_entries;
DROP TRIGGER IF EXISTS ledger_entries_immutable ON ledger_entries;
DROP FUNCTION IF EXISTS validate_balanced_transaction();
DROP FUNCTION IF EXISTS prevent_ledger_mutation();
DROP INDEX IF EXISTS ledger_entries_account_created_idx;
DROP INDEX IF EXISTS ledger_entries_transaction_idx;
DROP TABLE IF EXISTS ledger_entries;
