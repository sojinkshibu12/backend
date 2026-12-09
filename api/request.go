package main

import (
	"encoding/json"
	"net/http"
)

func walletJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	if r.Header.Get("X-Wallet-Request") != "1" && r.Header.Get("Authorization") == "" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "Missing request header."})
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid request."})
		return false
	}
	return true
}
