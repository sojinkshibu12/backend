//go:build integration

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	accountservice "github.com/sojinkshibu/go-backend/account/account"
	"github.com/sojinkshibu/go-backend/account/handler"
	accountrepo "github.com/sojinkshibu/go-backend/account/repository"
	transactionservice "github.com/sojinkshibu/go-backend/account/transaction"
)

func TestDemoBankLinksAndWalletPayments(t *testing.T) {
	_, db := fundingTestPools(t)
	ctx := t.Context()
	repo := accountrepo.New(db)
	accounts := accountservice.New(repo.Queries(), repo)
	ledger := transactionservice.New(repo.Queries(), repo)
	owner, recipient := uuid.New(), uuid.New()
	source, err := accounts.CreateForUser(ctx, owner, "INR", "Sender")
	if err != nil {
		t.Fatal(err)
	}
	target, err := accounts.CreateForUser(ctx, recipient, "INR", "Recipient")
	if err != nil {
		t.Fatal(err)
	}
	banks := demoBankGateway{db}
	connect := func(user uuid.UUID, body string, want int) demoBankLink {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/demo-bank-links", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		banks.link(w, req, user)
		if w.Code != want {
			t.Fatalf("connect = %d, want %d: %s", w.Code, want, w.Body)
		}
		var link demoBankLink
		if want == http.StatusOK && json.Unmarshal(w.Body.Bytes(), &link) != nil {
			t.Fatal("invalid bank link response")
		}
		return link
	}
	body := fmt.Sprintf(`{"wallet_id":%q,"bank_code":"lotus"}`, source.ID.String())
	connect(recipient, body, http.StatusNotFound)
	connect(owner, strings.TrimSuffix(body, "}")+`,"account_number":"12345"}`, http.StatusBadRequest)
	link := connect(owner, body, http.StatusOK)
	if duplicate := connect(owner, body, http.StatusOK); link.ID == uuid.Nil || duplicate != link {
		t.Fatal("a replay did not return the original bank link")
	}

	listLinks := func(user uuid.UUID) []demoBankLink {
		t.Helper()
		w := httptest.NewRecorder()
		banks.list(w, httptest.NewRequest(http.MethodGet, "/api/demo-banks", nil), user)
		var result struct{ Links []demoBankLink }
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil {
			t.Fatalf("could not list demo banks: %d %s", w.Code, w.Body)
		}
		return result.Links
	}
	unlink := func(user uuid.UUID, want int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodDelete, "/api/demo-bank-links/"+link.ID.String(), nil)
		req.SetPathValue("id", link.ID.String())
		w := httptest.NewRecorder()
		banks.unlink(w, req, user)
		if w.Code != want {
			t.Fatalf("unlink = %d, want %d", w.Code, want)
		}
	}
	if len(listLinks(recipient)) != 0 || len(listLinks(owner)) != 1 {
		t.Fatal("bank links are not isolated by owner")
	}
	unlink(recipient, http.StatusNotFound)
	unlink(owner, http.StatusNoContent)
	if len(listLinks(owner)) != 0 {
		t.Fatal("disconnected bank still listed")
	}

	if _, err := ledger.Post(ctx, transactionservice.Input{ReferenceID: uuid.NewString(), OwnerID: owner,
		AccountID: source.ID, Type: "deposit", Currency: "INR", AmountMinor: 1000}); err != nil {
		t.Fatal(err)
	}
	wallet := handler.NewWithPrefix("/api", handler.Services{Transactions: ledger})
	pay := func(ownerID, key string, verified uuid.UUID, amount int, want int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/transactions/transfer", strings.NewReader(fmt.Sprintf(
			`{"from_account_id":%q,"to_account_id":%q,"currency":"INR","amount_minor":%d,"reference_id":%q}`,
			source.ID.String(), target.ID.String(), amount, key)))
		req.Header.Set("X-User-ID", ownerID)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		wallet.ServeHTTP(w, handler.WithVerifiedUser(req, verified))
		if w.Code != want {
			t.Fatalf("payment = %d, want %d: %s", w.Code, want, w.Body)
		}
	}
	key := uuid.NewString()
	pay(owner.String(), uuid.NewString(), recipient, 300, http.StatusForbidden)
	pay(recipient.String(), key, owner, 300, http.StatusCreated)
	pay(recipient.String(), key, owner, 300, http.StatusCreated)
	pay(recipient.String(), key, owner, 400, http.StatusConflict)
	for id, want := range map[uuid.UUID]int64{source.ID: 700, target.ID: 300} {
		balance, err := repo.Queries().GetAccountBalance(ctx, id)
		if err != nil || balance.AvailableBalance != want {
			t.Fatalf("wallet %s balance = %d, want %d: %v", id, balance.AvailableBalance, want, err)
		}
	}
}
