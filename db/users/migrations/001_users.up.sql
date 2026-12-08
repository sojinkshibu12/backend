
BEGIN;

CREATE TABLE users (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),

    -- Authentication
    email VARCHAR(320) NOT NULL UNIQUE,
    password_hash TEXT NOT NULL,

    -- Account information
    email_verified_at TIMESTAMPTZ,
    last_login_at TIMESTAMPTZ,

    -- Account status
    status VARCHAR(20) NOT NULL DEFAULT 'active',

    -- Timestamps
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    -- Constraints
    CONSTRAINT users_email_not_empty
        CHECK (email <> '' AND email = BTRIM(email)),

    CONSTRAINT users_email_no_whitespace
        CHECK (email !~ '\s'),

    CONSTRAINT users_password_hash_not_empty
        CHECK (password_hash <> ''),

    CONSTRAINT users_status_check
        CHECK (status IN ('active', 'suspended', 'disabled'))
);

CREATE INDEX users_created_at_idx
    ON users (created_at DESC);

CREATE OR REPLACE FUNCTION update_users_updated_at()
RETURNS TRIGGER AS $$
BEGIN
    NEW.updated_at = NOW();
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER users_updated_at_trigger
BEFORE UPDATE ON users
FOR EACH ROW
EXECUTE FUNCTION update_users_updated_at();

COMMIT;
