-- +goose Up
ALTER TABLE transactions DROP CONSTRAINT transactions_type_check;
ALTER TABLE transactions ADD CONSTRAINT transactions_type_check
    CHECK (transaction_type IN ('deposit', 'withdrawal', 'transfer', 'reversal', 'exchange'));

-- +goose Down
ALTER TABLE transactions DROP CONSTRAINT transactions_type_check;
ALTER TABLE transactions ADD CONSTRAINT transactions_type_check
    CHECK (transaction_type IN ('deposit', 'withdrawal', 'transfer', 'reversal'));
