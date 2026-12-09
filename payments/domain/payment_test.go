package domain

import "testing"

func TestMoney(t *testing.T) {
	for _, test := range []struct {
		name, code string
		minor      int64
		valid      bool
	}{
		{"INR", "INR", 100, true},
		{"zero decimal currency", "JPY", 2, true},
		{"zero amount", "USD", 0, false},
		{"negative amount", "USD", -1, false},
		{"lowercase", "usd", 100, false},
		{"unknown code", "ZZZ", 100, false},
		{"no currency", "XXX", 100, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			money, err := NewMoney(test.minor, test.code)
			if (err == nil) != test.valid || (test.valid && (money.Currency != Currency(test.code) || money.Minor != test.minor)) {
				t.Fatalf("NewMoney = %+v, %v", money, err)
			}
		})
	}
}

func TestOnlyPendingPaymentsAreEditable(t *testing.T) {
	for _, status := range []PaymentStatus{Pending, Authorized, Captured, Failed, Canceled} {
		if status.IsEditable() != (status == Pending) {
			t.Fatalf("unexpected editable result for %s", status)
		}
	}
}
