
BEGIN;

-- Drop trigger
DROP TRIGGER IF EXISTS users_updated_at_trigger ON users;

-- Drop trigger function
DROP FUNCTION IF EXISTS update_users_updated_at();

-- Drop indexes
DROP INDEX IF EXISTS users_created_at_idx;

-- Drop users table
DROP TABLE IF EXISTS users;

COMMIT;
