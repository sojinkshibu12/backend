
# Database configuration
DB_URL := postgres://postgres:password@127.0.0.1:5433/payments?sslmode=disable

MIGRATIONS_DIR := db/users/migrations

# Apply all up migrations
migrate-up:
	migrate -path $(MIGRATIONS_DIR) -database "$(DB_URL)" up

# Rollback the latest migration
migrate-down:
	migrate -path $(MIGRATIONS_DIR) -database "$(DB_URL)" down 1

# Rollback all migrations
migrate-down-all:
	migrate -path $(MIGRATIONS_DIR) -database "$(DB_URL)" down

# Show current migration version
migrate-version:
	migrate -path $(MIGRATIONS_DIR) -database "$(DB_URL)" version

# Apply one migration
migrate-up-1:
	migrate -path $(MIGRATIONS_DIR) -database "$(DB_URL)" up 1

# Show migration status (version and dirty state)
migrate-force:
	@read -p "Enter migration version: " version; \
	migrate -path $(MIGRATIONS_DIR) -database "$(DB_URL)" force $$version

# Generate sqlc code
sqlc:
	sqlc generate
