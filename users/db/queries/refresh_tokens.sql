-- name: CreateRefreshFamily :exec
INSERT INTO refresh_token_families (id, user_id, expires_at) VALUES ($1, $2, $3);

-- name: CreateRefreshToken :one
INSERT INTO refresh_tokens (user_id, token_hash, family_id, expires_at)
VALUES ($1, $2, $3, $4)
RETURNING *;

-- name: GetRefreshToken :one
SELECT * FROM refresh_tokens WHERE token_hash = $1;

-- name: LockRefreshFamily :one
SELECT * FROM refresh_token_families WHERE id = $1 FOR UPDATE;

-- name: ReplaceRefreshToken :exec
UPDATE refresh_tokens SET replaced_by = $2, revoked_at = NOW() WHERE id = $1;

-- name: RevokeRefreshFamily :exec
UPDATE refresh_token_families SET revoked_at = NOW()
WHERE id = $1 AND revoked_at IS NULL;

-- name: RevokeFamilyTokens :exec
UPDATE refresh_tokens SET revoked_at = NOW() WHERE family_id = $1 AND revoked_at IS NULL;
