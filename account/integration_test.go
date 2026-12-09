package account_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	accountservice "github.com/sojinkshibu/go-backend/account/account"
	"github.com/sojinkshibu/go-backend/account/accountdb"
	balanceservice "github.com/sojinkshibu/go-backend/account/balance"
	ledgerservice "github.com/sojinkshibu/go-backend/account/ledger"
	repository "github.com/sojinkshibu/go-backend/account/repository"
	transactionservice "github.com/sojinkshibu/go-backend/account/transaction"
)

var ctx = context.Background()

type fixture struct {
	pool         *pgxpool.Pool
	store        *repository.Store
	accounts     *accountservice.Service
	transactions *transactionservice.Service
	balances     *balanceservice.Service
	ledger       *ledgerservice.Service
}

func setup(t *testing.T) *fixture {
	t.Helper()
	url := os.Getenv("ACCOUNTS_DATABASE_URL")
	if url == "" {
		t.Skip("set ACCOUNTS_DATABASE_URL to run integration tests")
	}
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		t.Skipf("database unavailable: %v", err)
	}
	t.Cleanup(pool.Close)

	store := repository.New(pool)
	queries := store.Queries()
	return &fixture{
		pool:         pool,
		store:        store,
		accounts:     accountservice.New(queries, store),
		transactions: transactionservice.New(queries, store),
		balances:     balanceservice.New(queries),
		ledger:       ledgerservice.New(queries),
	}
}

func customer(t *testing.T, f *fixture, currency string) (uuid.UUID, uuid.UUID) {
	t.Helper()
	owner := uuid.New()
	account, err := f.accounts.CreateForUser(ctx, owner, currency, "Test wallet")
	if err != nil {
		t.Fatal(err)
	}
	return owner, account.ID
}

func deposit(t *testing.T, f *fixture, accountID, ownerID uuid.UUID, amount int64, currency string) accountdb.Transaction {
	t.Helper()
	txn, err := f.transactions.Post(ctx, transactionservice.Input{
		ReferenceID: uuid.NewString(), Type: "deposit", Currency: currency,
		AmountMinor: amount, AccountID: accountID, OwnerID: ownerID,
	})
	if err != nil {
		t.Fatal(err)
	}
	return txn
}

func mustBalance(t *testing.T, f *fixture, accountID uuid.UUID, want int64) {
	t.Helper()
	got, err := f.balances.Get(ctx, accountID)
	if err != nil {
		t.Fatal(err)
	}
	if got.AvailableBalance != want {
		t.Fatalf("balance = %d, want %d", got.AvailableBalance, want)
	}
	ok, err := f.balances.Reconcile(ctx, accountID)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("balance projection does not match ledger")
	}
}

func TestCreateAccountCreatesBalance(t *testing.T) {
	f := setup(t)
	owner, accountID := customer(t, f, "USD")

	account, err := f.accounts.GetByID(ctx, accountID, owner)
	if err != nil {
		t.Fatal(err)
	}
	if account.AccountNumber == "" || account.Currency != "USD" {
		t.Fatalf("unexpected account: %+v", account)
	}
	mustBalance(t, f, accountID, 0)

	// A second wallet in the same currency for the same owner is rejected.
	_, err = f.accounts.CreateForUser(ctx, owner, "USD", "Duplicate")
	if !errors.Is(err, accountservice.ErrExists) {
		t.Fatalf("duplicate account error = %v, want ErrExists", err)
	}
}

func TestTransferIsBalanced(t *testing.T) {
	f := setup(t)
	ownerA, accountA := customer(t, f, "INR")
	ownerB, accountB := customer(t, f, "INR")
	deposit(t, f, accountA, ownerA, 5000, "INR")
	deposit(t, f, accountB, ownerB, 1000, "INR")

	txn, err := f.transactions.Post(ctx, transactionservice.Input{
		ReferenceID: uuid.NewString(), Type: "transfer", Currency: "INR",
		AmountMinor: 1000, AccountID: accountA,
		CounterpartyAccountID: accountB, OwnerID: ownerA,
	})
	if err != nil {
		t.Fatal(err)
	}
	balanced, err := f.ledger.Balanced(ctx, txn.ID)
	if err != nil || !balanced {
		t.Fatalf("transaction balanced = %v, err = %v", balanced, err)
	}
	mustBalance(t, f, accountA, 4000)
	mustBalance(t, f, accountB, 2000)
}

func TestInsufficientBalanceRollsBack(t *testing.T) {
	f := setup(t)
	ownerA, accountA := customer(t, f, "INR")
	_, accountB := customer(t, f, "INR")
	deposit(t, f, accountA, ownerA, 100, "INR")

	_, err := f.transactions.Post(ctx, transactionservice.Input{
		ReferenceID: uuid.NewString(), Type: "transfer", Currency: "INR",
		AmountMinor: 500, AccountID: accountA,
		CounterpartyAccountID: accountB, OwnerID: ownerA,
	})
	if !errors.Is(err, transactionservice.ErrInsufficientFunds) {
		t.Fatalf("error = %v, want ErrInsufficientFunds", err)
	}
	mustBalance(t, f, accountA, 100)
	mustBalance(t, f, accountB, 0)
}

func TestDuplicateIdempotencyKey(t *testing.T) {
	f := setup(t)
	ownerA, accountA := customer(t, f, "INR")
	_, accountB := customer(t, f, "INR")
	deposit(t, f, accountA, ownerA, 1000, "INR")
	key := uuid.NewString()

	in := transactionservice.Input{
		ReferenceID: uuid.NewString(), IdempotencyKey: key, Type: "transfer",
		Currency: "INR", AmountMinor: 100, AccountID: accountA,
		CounterpartyAccountID: accountB, OwnerID: ownerA,
	}
	first, err := f.transactions.Post(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	in.ReferenceID = uuid.NewString() // retry with a new reference, same key
	second, err := f.transactions.Post(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != second.ID {
		t.Fatalf("retry created a second transaction: %s vs %s", first.ID, second.ID)
	}
	mustBalance(t, f, accountA, 900)
	mustBalance(t, f, accountB, 100)
}

func TestCurrencyMismatch(t *testing.T) {
	f := setup(t)
	owner, accountID := customer(t, f, "USD")
	_, err := f.transactions.Post(ctx, transactionservice.Input{
		ReferenceID: uuid.NewString(), Type: "deposit", Currency: "INR",
		AmountMinor: 100, AccountID: accountID, OwnerID: owner,
	})
	if !errors.Is(err, transactionservice.ErrCurrencyMismatch) {
		t.Fatalf("error = %v, want ErrCurrencyMismatch", err)
	}
}

func TestConcurrentTransfers(t *testing.T) {
	f := setup(t)
	ownerA, accountA := customer(t, f, "INR")
	_, accountB := customer(t, f, "INR")
	deposit(t, f, accountA, ownerA, 1000, "INR")

	const n = 10
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := f.transactions.Post(ctx, transactionservice.Input{
				ReferenceID: uuid.NewString(), Type: "transfer", Currency: "INR",
				AmountMinor: 100, AccountID: accountA,
				CounterpartyAccountID: accountB, OwnerID: ownerA,
			})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent transfer failed: %v", err)
		}
	}
	mustBalance(t, f, accountA, 0)
	mustBalance(t, f, accountB, 1000)
}

func TestLedgerEntriesAreImmutable(t *testing.T) {
	f := setup(t)
	owner, accountID := customer(t, f, "INR")
	txn := deposit(t, f, accountID, owner, 100, "INR")

	entries, err := f.store.Queries().ListLedgerEntriesByTransaction(ctx, txn.ID)
	if err != nil || len(entries) != 2 {
		t.Fatalf("entries = %d, err = %v", len(entries), err)
	}
	_, err = f.pool.Exec(ctx,
		"UPDATE ledger_entries SET amount_minor = amount_minor + 1 WHERE id = $1",
		entries[0].ID,
	)
	if err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("expected immutability error, got %v", err)
	}
	mustBalance(t, f, accountID, 100)
}

func TestUnbalancedTransactionRejectedAtCommit(t *testing.T) {
	f := setup(t)
	_, accountID := customer(t, f, "INR")

	key := uuid.NewString()
	if _, err := f.store.Queries().CreateIdempotencyKey(ctx, accountdb.CreateIdempotencyKeyParams{
		Scope: "transaction", Key: key, RequestHash: "test", ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	txn, err := f.store.Queries().CreateTransaction(ctx, accountdb.CreateTransactionParams{
		ReferenceID: uuid.NewString(), TransactionType: "transfer", Status: "pending",
		Currency: "INR", AmountMinor: 100, IdempotencyScope: "transaction", IdempotencyKey: key,
	})
	if err != nil {
		t.Fatal(err)
	}

	dbTx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer dbTx.Rollback(ctx)
	if _, err := dbTx.Exec(ctx,
		`INSERT INTO ledger_entries
		 (transaction_id, account_id, entry_type, amount_minor, currency)
		 VALUES ($1, $2, 'debit', 100, 'INR')`,
		txn.ID, accountID,
	); err != nil {
		t.Fatal(err)
	}
	if err := dbTx.Commit(ctx); err == nil {
		t.Fatal("unbalanced transaction was accepted")
	}
}
