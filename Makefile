
# Database URLs
POSTGRES_URL := postgres://postgres:password@127.0.0.1:5433/postgres?sslmode=disable
USERS_URL := postgres://users_service:users_password@127.0.0.1:5433/users?sslmode=disable
PAYMENTS_URL := postgres://payments_service:payments_password@127.0.0.1:5433/payments?sslmode=disable
ACCOUNTS_URL := postgres://account_service:account_password@127.0.0.1:5433/accounts?sslmode=disable

USERS_MIGRATIONS := users/db/migrations
PAYMENTS_MIGRATIONS := payments/db/migrations
ACCOUNTS_MIGRATIONS := account/db/migrations
GOOSE := goose

# Users service migrations
migrate-users-up:
	$(GOOSE) -dir $(USERS_MIGRATIONS) postgres "$(USERS_URL)" up

migrate-users-down:
	$(GOOSE) -dir $(USERS_MIGRATIONS) postgres "$(USERS_URL)" down

migrate-users-status:
	$(GOOSE) -dir $(USERS_MIGRATIONS) postgres "$(USERS_URL)" status

migrate-users-reset:
	$(GOOSE) -dir $(USERS_MIGRATIONS) postgres "$(USERS_URL)" reset

# Payments service migrations
migrate-payments-up:
	$(GOOSE) -dir $(PAYMENTS_MIGRATIONS) postgres "$(PAYMENTS_URL)" up

migrate-payments-down:
	$(GOOSE) -dir $(PAYMENTS_MIGRATIONS) postgres "$(PAYMENTS_URL)" down

migrate-payments-status:
	$(GOOSE) -dir $(PAYMENTS_MIGRATIONS) postgres "$(PAYMENTS_URL)" status

migrate-payments-reset:
	$(GOOSE) -dir $(PAYMENTS_MIGRATIONS) postgres "$(PAYMENTS_URL)" reset

# Account service migrations
migrate-accounts-up:
	$(GOOSE) -dir $(ACCOUNTS_MIGRATIONS) postgres "$(ACCOUNTS_URL)" up

migrate-accounts-down:
	$(GOOSE) -dir $(ACCOUNTS_MIGRATIONS) postgres "$(ACCOUNTS_URL)" down

migrate-accounts-status:
	$(GOOSE) -dir $(ACCOUNTS_MIGRATIONS) postgres "$(ACCOUNTS_URL)" status

migrate-accounts-reset:
	$(GOOSE) -dir $(ACCOUNTS_MIGRATIONS) postgres "$(ACCOUNTS_URL)" reset

# Show the current migration version for all services
migrate-versions:
	@echo "==> users"
	$(GOOSE) -dir $(USERS_MIGRATIONS) postgres "$(USERS_URL)" version
	@echo "==> payments"
	$(GOOSE) -dir $(PAYMENTS_MIGRATIONS) postgres "$(PAYMENTS_URL)" version
	@echo "==> accounts"
	$(GOOSE) -dir $(ACCOUNTS_MIGRATIONS) postgres "$(ACCOUNTS_URL)" version

# Generate sqlc code for all services
sqlc:
	cd users && sqlc generate
	cd payments && sqlc generate
	cd account && sqlc generate

# Run unit tests and integration tests against the local accounts database
.PHONY: test api

test:
	"C:/Windows/System32/WindowsPowerShell/v1.0/powershell.exe" -NoProfile -Command "$$env:ACCOUNTS_DATABASE_URL='$(ACCOUNTS_URL)'; $$env:USERS_DATABASE_URL='$(USERS_URL)'; $$env:PAYMENTS_DATABASE_URL='$(PAYMENTS_URL)'; go test ./account/... ./api/... ./gateway/... ./payments/... ./users/..."

# Sync module dependencies across the workspace
work-sync:
	go work sync

# Run the HTTP API (outbox publisher included)
api:
	go run ./api
