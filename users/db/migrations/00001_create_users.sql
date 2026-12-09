-- +goose Up
CREATE TABLE users (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),

    -- Authentication
    email VARCHAR(320) NOT NULL,
    password_hash TEXT NOT NULL,

    -- Account information
    email_verified_at TIMESTAMPTZ,
    last_login_at TIMESTAMPTZ,

    -- Account status
    status VARCHAR(20) NOT NULL DEFAULT 'active',

    -- Timestamps
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT users_email_not_empty
        CHECK (email <> '' AND email = BTRIM(email)),
    CONSTRAINT users_email_no_whitespace
        CHECK (email !~ '\s'),
    CONSTRAINT users_password_hash_not_empty
        CHECK (password_hash <> ''),
    CONSTRAINT users_status_check
        CHECK (status IN ('active', 'suspended', 'disabled'))
);

CREATE UNIQUE INDEX users_email_key ON users (email);
CREATE INDEX users_created_at_idx ON users (created_at DESC);

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION update_users_updated_at()
RETURNS TRIGGER AS $$
BEGIN
    NEW.updated_at = NOW();
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

CREATE TRIGGER users_updated_at_trigger
BEFORE UPDATE ON users
FOR EACH ROW
EXECUTE FUNCTION update_users_updated_at();

-- +goose Down
DROP TRIGGER IF EXISTS users_updated_at_trigger ON users;
DROP FUNCTION IF EXISTS update_users_updated_at();
DROP INDEX IF EXISTS users_created_at_idx;
DROP INDEX IF EXISTS users_email_key;
DROP TABLE IF EXISTS users;
