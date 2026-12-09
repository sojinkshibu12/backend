-- +goose Up
ALTER TABLE users ADD COLUMN roles TEXT[] NOT NULL DEFAULT ARRAY['user']::TEXT[];
ALTER TABLE users ADD CONSTRAINT users_roles_valid
    CHECK (cardinality(roles) BETWEEN 1 AND 2 AND roles <@ ARRAY['user', 'admin']::TEXT[]
           AND array_position(roles, NULL) IS NULL);

CREATE TABLE refresh_token_families (
    id UUID PRIMARY KEY,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    expires_at TIMESTAMPTZ NOT NULL,
    revoked_at TIMESTAMPTZ,
    UNIQUE (id, user_id)
);

INSERT INTO refresh_token_families (id, user_id, expires_at)
SELECT family_id, user_id, MAX(expires_at) FROM refresh_tokens GROUP BY family_id, user_id;

ALTER TABLE refresh_tokens ADD CONSTRAINT refresh_tokens_family_fk
    FOREIGN KEY (family_id, user_id) REFERENCES refresh_token_families(id, user_id) ON DELETE CASCADE;
CREATE INDEX refresh_token_families_expiry_idx ON refresh_token_families (expires_at);

-- +goose Down
ALTER TABLE refresh_tokens DROP CONSTRAINT refresh_tokens_family_fk;
DROP TABLE refresh_token_families;
ALTER TABLE users DROP COLUMN roles;
