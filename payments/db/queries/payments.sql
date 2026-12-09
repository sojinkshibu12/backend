-- name: CreatePayment :one
INSERT INTO payments (
    customer_id, amount_minor, currency, status,
    idempotency_scope, idempotency_key, description
)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING *;

-- name: GetPaymentByID :one
SELECT *
FROM payments
WHERE id = $1;

-- name: GetPaymentByIdempotency :one
SELECT *
FROM payments
WHERE idempotency_scope = $1 AND idempotency_key = $2;

-- name: ListPaymentsByCustomer :many
SELECT *
FROM payments
WHERE customer_id = $1
ORDER BY created_at DESC
LIMIT $2 OFFSET $3;

-- name: UpdatePaymentStatus :exec
UPDATE payments
SET status = $2
WHERE id = $1;
