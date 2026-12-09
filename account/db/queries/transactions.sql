-- name: CreateTransaction :one
INSERT INTO transactions (
    reference_id, transaction_type, status, currency,
    amount_minor, description, idempotency_scope, idempotency_key
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING *;

-- name: GetTransactionByID :one
SELECT *
FROM transactions
WHERE id = $1;

-- name: GetTransactionByIdempotency :one
SELECT *
FROM transactions
WHERE idempotency_scope = $1 AND idempotency_key = $2;

-- name: ListTransactionsByAccount :many
SELECT DISTINCT t.*
FROM transactions t
JOIN ledger_entries le ON le.transaction_id = t.id
WHERE le.account_id = $1
ORDER BY t.created_at DESC
LIMIT $2 OFFSET $3;

-- name: PostTransaction :exec
UPDATE transactions
SET status = 'posted', posted_at = NOW()
WHERE id = $1;

-- name: FailTransaction :exec
UPDATE transactions
SET status = 'failed'
WHERE id = $1;

-- name: MarkTransferReversed :one
UPDATE transactions
SET status = 'reversed'
WHERE id = $1 AND status = 'posted' AND transaction_type = 'transfer'
RETURNING id;
