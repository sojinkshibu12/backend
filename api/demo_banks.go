package main

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sojinkshibu/go-backend/account/logging"
	"github.com/sojinkshibu/go-backend/users/identity"
)

type demoBankGateway struct{ db *pgxpool.Pool }

type demoBank struct {
	Code string `json:"code"`
	Name string `json:"name"`
}

type demoBankLink struct {
	ID       uuid.UUID `json:"id"`
	WalletID uuid.UUID `json:"wallet_id"`
	BankCode string    `json:"bank_code"`
}

func demoBankDBError(w http.ResponseWriter, r *http.Request, err error) {
	logging.RequestLogger(r.Context()).Error("demo bank database operation failed", logging.DatabaseError(err))
	paymentError(w, http.StatusServiceUnavailable, "Demo bank connections are temporarily unavailable.")
}

func (g demoBankGateway) register(mux *http.ServeMux, auth *identity.Service) {
	mux.HandleFunc("GET /api/demo-banks", auth.Protect(g.list))
	mux.HandleFunc("POST /api/demo-bank-links", auth.Protect(g.link))
	mux.HandleFunc("DELETE /api/demo-bank-links/{id}", auth.Protect(g.unlink))
}

func (g demoBankGateway) list(w http.ResponseWriter, r *http.Request, owner uuid.UUID) {
	ctx := r.Context()
	rows, err := g.db.Query(ctx, `SELECT code,name FROM demo_banks ORDER BY name`)
	if err != nil {
		demoBankDBError(w, r, err)
		return
	}
	banks, err := pgx.CollectRows(rows, pgx.RowToStructByPos[demoBank])
	if err != nil {
		demoBankDBError(w, r, err)
		return
	}
	rows, err = g.db.Query(ctx, `SELECT links.id,links.wallet_id,links.bank_code FROM demo_bank_links links
		JOIN accounts wallet ON wallet.id=links.wallet_id WHERE wallet.owner_id=$1 ORDER BY links.bank_code`, owner)
	if err != nil {
		demoBankDBError(w, r, err)
		return
	}
	links, err := pgx.CollectRows(rows, pgx.RowToStructByPos[demoBankLink])
	if err != nil {
		demoBankDBError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"banks": banks, "links": links})
}

func (g demoBankGateway) link(w http.ResponseWriter, r *http.Request, owner uuid.UUID) {
	var request struct {
		WalletID uuid.UUID `json:"wallet_id"`
		BankCode string    `json:"bank_code"`
	}
	contentType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if contentType != "application/json" {
		paymentError(w, http.StatusUnsupportedMediaType, "Send an application/json request body.")
		return
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048))
	decoder.DisallowUnknownFields()
	err := decoder.Decode(&request)
	if err == nil {
		err = decoder.Decode(new(any))
	}
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		paymentError(w, http.StatusRequestEntityTooLarge, "Request body is too large.")
		return
	case err != io.EOF || request.WalletID == uuid.Nil || request.BankCode == "" || len(request.BankCode) > 32:
		paymentError(w, http.StatusBadRequest, "Select a demo bank and an INR wallet.")
		return
	}
	var link demoBankLink
	err = g.db.QueryRow(r.Context(), `INSERT INTO demo_bank_links (wallet_id,bank_code)
		SELECT wallet.id, bank.code FROM accounts wallet CROSS JOIN demo_banks bank
		WHERE wallet.id=$1 AND wallet.owner_id=$2 AND wallet.currency='INR'
		  AND wallet.account_type='customer' AND wallet.status='active' AND bank.code=$3
		ON CONFLICT (wallet_id,bank_code) DO UPDATE SET bank_code=EXCLUDED.bank_code
		RETURNING id,wallet_id,bank_code`, request.WalletID, owner, request.BankCode).
		Scan(&link.ID, &link.WalletID, &link.BankCode)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		paymentError(w, http.StatusNotFound, "Demo bank or eligible INR wallet not found.")
	case err != nil:
		demoBankDBError(w, r, err)
	default:
		writeJSON(w, http.StatusOK, link)
	}
}

func (g demoBankGateway) unlink(w http.ResponseWriter, r *http.Request, owner uuid.UUID) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		paymentError(w, http.StatusNotFound, "Bank link not found.")
		return
	}
	tag, err := g.db.Exec(r.Context(), `DELETE FROM demo_bank_links links USING accounts wallet
		WHERE links.id=$1 AND wallet.id=links.wallet_id AND wallet.owner_id=$2`, id, owner)
	switch {
	case err != nil:
		demoBankDBError(w, r, err)
	case tag.RowsAffected() != 1:
		paymentError(w, http.StatusNotFound, "Bank link not found.")
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}
