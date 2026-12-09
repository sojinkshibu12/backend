-- name: CreateRefund :one
INSERT INTO refunds (
    payment_id, amount_minor, currency, reason,
    idempotency_scope, idempotency_key
)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING *;

-- name: GetRefundByID :one
SELECT *
FROM refunds
WHERE id = $1;

-- name: ListRefundsByPayment :many
SELECT *
FROM refunds
WHERE payment_id = $1
ORDER BY created_at DESC;

-- name: UpdateRefundStatus :exec
UPDATE refunds
SET status = $2
WHERE id = $1;
