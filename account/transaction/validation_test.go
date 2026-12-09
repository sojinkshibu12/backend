package transaction

import (
	"testing"

	"github.com/google/uuid"
)

func TestValidate(t *testing.T) {
	valid := Input{
		ReferenceID: "ref-1", Type: "transfer", Currency: "INR",
		AmountMinor: 100, AccountID: uuid.New(), CounterpartyAccountID: uuid.New(),
	}
	if err := validate(valid); err != nil {
		t.Fatalf("valid input rejected: %v", err)
	}

	tests := []struct {
		name   string
		mutate func(*Input)
	}{
		{"zero amount", func(in *Input) { in.AmountMinor = 0 }},
		{"negative amount", func(in *Input) { in.AmountMinor = -1 }},
		{"lowercase currency", func(in *Input) { in.Currency = "inr" }},
		{"wrong currency length", func(in *Input) { in.Currency = "RUPEE" }},
		{"unknown type", func(in *Input) { in.Type = "magic" }},
		{"missing reference", func(in *Input) { in.ReferenceID = "" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := valid
			tt.mutate(&in)
			if err := validate(in); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}
