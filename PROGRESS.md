# Progress

## Account Management & Double-Entry Ledger

### Done

- [x] Inspected existing Go workspace and reused its conventions (Goose, sqlc/pgx/v5, one DB per service).
- [x] Designed the ledger schema before implementation:
  - [x] `accounts`, `account_balances`, `transactions`, `ledger_entries`, `outbox`, `idempotency_keys`.
  - [x] Money as `BIGINT` minor units + `CHAR(3)` ISO currency, mapped to `int64`/`string` in Go.
  - [x] Unique owner+currency, unique account number, CHECK constraints, partial and covering indexes.
  - [x] Deferred constraint trigger enforcing debit == credit per transaction and currency at COMMIT.
  - [x] Immutability trigger on `ledger_entries` (corrections require reversal transactions).
  - [x] `allow_negative` flag so only platform settlement/clearing accounts can go below zero.
- [x] Added `accounts` database and `account_service` role to the Docker init script.
- [x] Added Apache Kafka (KRaft) to Docker Compose and an outbox publisher with retry/backoff.
- [x] Added Goose migrations `00001`–`00007` (sequential, up/down in one file; applied migrations never edited).
- [x] Generated sqlc code with pgx/v5 and type overrides (UUID, timestamptz, int8, bpchar).
- [x] Implemented clean-architecture services: `account`, `transaction`, `balance`, `ledger`, `repository`, `outbox`, HTTP `handler`.
- [x] Implemented atomic transaction posting: validate -> idempotency claim -> lock balances in sorted order -> transaction row -> debit/credit entries -> projection update -> post -> outbox -> commit.
- [x] Failure path records `transaction.failed` and marks idempotency keys failed in a separate transaction.
- [x] Implemented REST endpoints for accounts, balances, transfers, deposits, withdrawals and transaction history.
- [x] Added `POST /api/users`: creates a user and provisions the default wallet synchronously, with compensation if provisioning fails.
- [x] JWT-backed ownership checks on the public API.
- [x] Unit tests for validation and debit/credit balancing.
- [x] Integration tests: account creation, transfer, insufficient balance, duplicate idempotency, currency mismatch, concurrent transfers, ledger immutability, unbalanced rejection, balance reconciliation.

### Known limitations / next steps

- [x] Salt passwords with PBKDF2-SHA256 and upgrade older hashes on login.
- [x] Serve the Ledgerline frontend, including registration, login, and wallet activity.
- [x] Integrate Stripe Checkout, signed webhooks, and full refunds.
- [ ] Add a real user-registration outbox event + Kafka consumer for eventual wallet provisioning.
- [x] Let recipients post a compensating reversal for a received transfer.
- [x] Quote and post currency conversions between owned wallets.
- [ ] Add `pending_balance` usage (authorization/capture flows) instead of the current single-step posting.
- [x] Persist consumed wallet events and deduplicate by `event_id`.
- [ ] Consider `SERIALIZABLE` isolation or explicit ledger checksums for stronger audit guarantees.
- [ ] Add CI wiring for `make test` and `sqlc generate` drift checks.

### Verification commands

```bash
docker compose up -d
make migrate-users-up migrate-payments-up migrate-accounts-up
make migrate-versions
make sqlc
make test
go run ./api
```
