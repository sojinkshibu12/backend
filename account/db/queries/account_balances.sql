-- name: CreateAccountBalance :one
INSERT INTO account_balances (account_id)
VALUES ($1)
RETURNING *;

-- name: GetAccountBalance :one
SELECT *
FROM account_balances
WHERE account_id = $1;

-- name: LockAccountBalance :one
SELECT *
FROM account_balances
WHERE account_id = $1
FOR UPDATE;

-- name: UpdateAccountBalance :exec
UPDATE account_balances
SET available_balance = $2, pending_balance = $3
WHERE account_id = $1;

-- name: EnsureAccountBalance :exec
INSERT INTO account_balances (account_id) VALUES ($1) ON CONFLICT (account_id) DO NOTHING;
