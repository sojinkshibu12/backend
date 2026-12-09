-- +goose Up
CREATE TABLE accounts (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),

    -- External reference to the users database. NULL identifies a platform
    -- settlement/clearing account, which has no individual owner.
    owner_id UUID,

    account_number VARCHAR(32) NOT NULL,
    name VARCHAR(100) NOT NULL,
    currency CHAR(3) NOT NULL,
    account_type VARCHAR(20) NOT NULL,
    status VARCHAR(20) NOT NULL DEFAULT 'active',

    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT accounts_account_number_not_empty
        CHECK (account_number <> ''),
    CONSTRAINT accounts_name_not_empty
        CHECK (name <> '' AND name = BTRIM(name)),
    CONSTRAINT accounts_currency_iso
        CHECK (currency ~ '^[A-Z]{3}$'),
    CONSTRAINT accounts_account_type_check
        CHECK (account_type IN ('customer', 'settlement', 'clearing')),
    CONSTRAINT accounts_status_check
        CHECK (status IN ('active', 'frozen', 'closed')),
    CONSTRAINT accounts_account_number_key
        UNIQUE (account_number),
    -- One wallet per owner per currency. NULL owners do not conflict here;
    -- the partial index below pins one platform account per currency/type.
    CONSTRAINT accounts_owner_currency_key
        UNIQUE (owner_id, currency)
);

CREATE UNIQUE INDEX accounts_platform_currency_type_key
    ON accounts (currency, account_type)
    WHERE owner_id IS NULL;

CREATE TRIGGER accounts_updated_at_trigger
BEFORE UPDATE ON accounts
FOR EACH ROW
EXECUTE FUNCTION update_updated_at_column();

-- +goose Down
DROP TRIGGER IF EXISTS accounts_updated_at_trigger ON accounts;
DROP INDEX IF EXISTS accounts_platform_currency_type_key;
DROP TABLE IF EXISTS accounts;
