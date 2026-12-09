-- Runs only when the Postgres data volume is empty.
-- Each service gets its own database and its own login role.

-- Users service
CREATE ROLE users_service LOGIN PASSWORD 'users_password';
CREATE DATABASE users OWNER users_service;
REVOKE ALL ON DATABASE users FROM PUBLIC;

-- Payments service
CREATE ROLE payments_service LOGIN PASSWORD 'payments_password';
CREATE DATABASE payments OWNER payments_service;
REVOKE ALL ON DATABASE payments FROM PUBLIC;

-- Account service (accounts, ledger, balances)
CREATE ROLE account_service LOGIN PASSWORD 'account_password';
CREATE DATABASE accounts OWNER account_service;
REVOKE ALL ON DATABASE accounts FROM PUBLIC;
