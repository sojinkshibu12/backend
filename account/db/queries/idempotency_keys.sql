-- name: CreateIdempotencyKey :one
INSERT INTO idempotency_keys (scope, key, request_hash, expires_at)
VALUES ($1, $2, $3, $4)
RETURNING *;

-- name: GetIdempotencyKey :one
SELECT *
FROM idempotency_keys
WHERE scope = $1 AND key = $2;

-- name: CompleteIdempotencyKey :exec
UPDATE idempotency_keys
SET status = 'completed', response = $3, completed_at = NOW()
WHERE scope = $1 AND key = $2;

-- name: FailIdempotencyKey :exec
UPDATE idempotency_keys
SET status = 'failed', completed_at = NOW()
WHERE scope = $1 AND key = $2;

-- name: DeleteExpiredIdempotencyKeys :exec
DELETE FROM idempotency_keys
WHERE expires_at < NOW();
