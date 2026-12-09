-- name: ClaimCorePaymentKey :execrows
INSERT INTO idempotency_keys (scope, key, request_hash, expires_at)
VALUES ('payment.core', $1, $2, $3)
ON CONFLICT (scope, key) DO NOTHING;

-- name: GetOwnedCorePaymentByKey :one
SELECT * FROM payments
WHERE idempotency_key = $1 AND customer_id = $2 AND idempotency_scope = 'payment.core';

-- name: GetOwnedCorePayment :one
SELECT * FROM payments
WHERE id = $1 AND customer_id = $2 AND idempotency_scope = 'payment.core';

-- name: LockOwnedCorePayment :one
SELECT * FROM payments
WHERE id = $1 AND customer_id = $2 AND idempotency_scope = 'payment.core'
FOR UPDATE;

-- name: ListOwnedCorePayments :many
SELECT * FROM payments
WHERE customer_id = sqlc.arg(customer_id) AND idempotency_scope = 'payment.core'
  AND (sqlc.narg(before_at)::timestamptz IS NULL
    OR (created_at, id) < (sqlc.narg(before_at)::timestamptz, sqlc.narg(before_id)::uuid))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(page_size);

-- name: UpdateOwnedCorePaymentDescription :one
UPDATE payments SET description = $3
WHERE id = $1 AND customer_id = $2 AND idempotency_scope = 'payment.core' AND status = 'pending'
RETURNING *;

-- name: CancelOwnedCorePayment :one
UPDATE payments SET status = 'canceled'
WHERE id = $1 AND customer_id = $2 AND idempotency_scope = 'payment.core' AND status = 'pending'
RETURNING *;
