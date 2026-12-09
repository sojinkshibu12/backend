-- name: CreateAccount :one
INSERT INTO accounts (owner_id, account_number, name, currency, account_type, status, allow_negative)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING *;

-- name: GetAccountByID :one
SELECT *
FROM accounts
WHERE id = $1;

-- name: GetOwnedAccountByID :one
SELECT * FROM accounts WHERE id=$1 AND owner_id=$2;

-- name: GetAccountByOwnerAndCurrency :one
SELECT *
FROM accounts
WHERE owner_id = $1 AND currency = $2;

-- name: GetPlatformAccount :one
SELECT *
FROM accounts
WHERE owner_id IS NULL AND currency = $1 AND account_type = $2;

-- name: ListAccountsByOwner :many
SELECT *
FROM accounts
WHERE owner_id = $1
ORDER BY created_at DESC;

-- name: UpdateAccountStatus :exec
UPDATE accounts
SET status = $2
WHERE id = $1;

-- name: EnsurePlatformAccount :one
INSERT INTO accounts (account_number, name, currency, account_type, status, allow_negative)
VALUES ($1, $2, $3, $4, 'active', true)
ON CONFLICT (currency, account_type) WHERE owner_id IS NULL
DO UPDATE SET name = accounts.name
RETURNING *;
