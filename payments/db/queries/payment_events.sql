-- name: CreatePaymentEvent :one
INSERT INTO payment_events (payment_id, event_type, payload)
VALUES ($1, $2, $3)
RETURNING *;

-- name: ListPaymentEvents :many
SELECT *
FROM payment_events
WHERE payment_id = $1
ORDER BY occurred_at DESC;
