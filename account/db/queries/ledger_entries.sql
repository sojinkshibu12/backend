-- name: CreateLedgerEntry :one
INSERT INTO ledger_entries (
    transaction_id, account_id, entry_type, amount_minor, currency
)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: ListLedgerEntriesByTransaction :many
SELECT *
FROM ledger_entries
WHERE transaction_id = $1
ORDER BY created_at, id;

-- name: ListLedgerEntriesByAccount :many
SELECT *
FROM ledger_entries
WHERE account_id = $1
ORDER BY created_at DESC
LIMIT $2 OFFSET $3;

-- name: CalculateAccountBalance :one
SELECT COALESCE(
    SUM(CASE WHEN entry_type = 'credit' THEN amount_minor ELSE -amount_minor END),
    0
)::bigint AS balance
FROM ledger_entries
WHERE account_id = $1;
