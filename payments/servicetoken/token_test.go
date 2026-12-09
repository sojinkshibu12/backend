package servicetoken

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestServiceToken(t *testing.T) {
	seed, public, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	signer, err := NewSigner(seed)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := NewVerifier(public)
	if err != nil {
		t.Fatal(err)
	}
	otherSeed, _, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	other, err := NewSigner(otherSeed)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	id := uuid.New()
	const path = "/api/payments"
	for _, tc := range []struct {
		name         string
		signer       *Signer
		issued       time.Time
		method, path string
		valid        bool
	}{
		{"valid", signer, now, http.MethodPost, path, true},
		{"wrong method", signer, now, http.MethodGet, path, false},
		{"wrong path", signer, now, http.MethodPost, path + "/elsewhere", false},
		{"expired", signer, now.Add(-time.Minute), http.MethodPost, path, false},
		{"wrong key", other, now, http.MethodPost, path, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token, err := tc.signer.Issue(id, http.MethodPost, path, tc.issued)
			if err != nil {
				t.Fatal(err)
			}
			got, err := verifier.Verify(token, tc.method, tc.path)
			if (err == nil) != tc.valid || (tc.valid && got != id) {
				t.Fatalf("unexpected service token verification result: %v", err)
			}
		})
	}
}
