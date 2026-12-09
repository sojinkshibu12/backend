package ledger

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/sojinkshibu/go-backend/account/accountdb"
)

type fakeQueries struct {
	accountdb.Querier
	entries []accountdb.LedgerEntry
}

func (f *fakeQueries) ListLedgerEntriesByTransaction(context.Context, uuid.UUID) ([]accountdb.LedgerEntry, error) {
	return f.entries, nil
}

func TestBalanced(t *testing.T) {
	tests := []struct {
		name    string
		entries []accountdb.LedgerEntry
		want    bool
	}{
		{
			name: "balanced",
			entries: []accountdb.LedgerEntry{
				{EntryType: "debit", AmountMinor: 1000},
				{EntryType: "credit", AmountMinor: 1000},
			},
			want: true,
		},
		{
			name: "unbalanced",
			entries: []accountdb.LedgerEntry{
				{EntryType: "debit", AmountMinor: 1000},
				{EntryType: "credit", AmountMinor: 999},
			},
			want: false,
		},
		{
			name: "missing credit",
			entries: []accountdb.LedgerEntry{
				{EntryType: "debit", AmountMinor: 1000},
			},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service := New(&fakeQueries{entries: tt.entries})
			got, err := service.Balanced(context.Background(), uuid.New())
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Fatalf("Balanced() = %v, want %v", got, tt.want)
			}
		})
	}
}
