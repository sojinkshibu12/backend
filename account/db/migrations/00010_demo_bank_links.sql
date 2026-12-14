-- +goose Up
CREATE TABLE demo_banks (
    code TEXT PRIMARY KEY,
    name TEXT NOT NULL UNIQUE
);

INSERT INTO demo_banks (code, name) VALUES
    ('monsoon', 'Monsoon Demo Bank'),
    ('deccan', 'Deccan Demo Bank'),
    ('lotus', 'Lotus Demo Bank');

CREATE TABLE demo_bank_links (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    wallet_id UUID NOT NULL REFERENCES accounts(id),
    bank_code TEXT NOT NULL REFERENCES demo_banks(code),
    UNIQUE (wallet_id, bank_code)
);

-- +goose Down
DROP TABLE demo_bank_links;
DROP TABLE demo_banks;
