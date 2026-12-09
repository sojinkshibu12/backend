-- name: CreateOutboxEvent :one
INSERT INTO outbox (
    aggregate_type, aggregate_id, event_type, payload, available_at
)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: ListPendingOutboxEvents :many
SELECT *
FROM outbox
WHERE status IN ('pending', 'failed') AND available_at <= NOW()
ORDER BY available_at
LIMIT $1;

-- name: ClaimPendingOutboxEvents :many
SELECT *
FROM outbox
WHERE status IN ('pending', 'failed') AND available_at <= NOW()
ORDER BY available_at
LIMIT $1
FOR UPDATE SKIP LOCKED;

-- name: MarkOutboxPublished :exec
UPDATE outbox
SET status = 'published', published_at = NOW()
WHERE id = $1;

-- name: MarkOutboxFailed :exec
UPDATE outbox
SET status = 'failed',
    attempts = attempts + 1,
    available_at = NOW() + make_interval(secs => sqlc.arg(retry_seconds)::int),
    last_error = sqlc.arg(last_error)
WHERE id = sqlc.arg(id);
