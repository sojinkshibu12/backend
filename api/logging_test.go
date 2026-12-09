package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/sojinkshibu/go-backend/account/handler"
	"github.com/sojinkshibu/go-backend/account/logging"
)

func TestRequestLogUsesRouteAndServerRequestID(t *testing.T) {
	var output bytes.Buffer
	logger, err := newLogger(&output, "json", "info")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/api/", handler.NewWithPrefix("/api", handler.Services{}))
	request := httptest.NewRequest(http.MethodGet, "/api/accounts/private-value/balance?token=query-secret", nil)
	request.Header.Set("X-User-ID", uuid.NewString())
	request.Header.Set("X-Request-ID", "caller-supplied")
	response := httptest.NewRecorder()

	logging.LogRequests(logger, mux).ServeHTTP(response, request)

	if response.Code != http.StatusBadRequest {
		t.Fatalf("response status = %d, want %d", response.Code, http.StatusBadRequest)
	}
	id := response.Header().Get("X-Request-ID")
	if _, err := uuid.Parse(id); err != nil {
		t.Fatalf("expected a generated X-Request-ID, got %q", id)
	}

	var record struct {
		RequestID string `json:"request_id"`
		Method    string `json:"method"`
		Route     string `json:"route"`
		Status    int    `json:"status"`
		Level     string `json:"level"`
	}
	if err := json.Unmarshal(output.Bytes(), &record); err != nil {
		t.Fatal(err)
	}
	if record.RequestID != id || record.Method != http.MethodGet || record.Route != "GET /api/accounts/{id}/balance" || record.Status != response.Code || record.Level != "WARN" {
		t.Fatalf("unexpected request log: %+v", record)
	}
	for _, value := range []string{"private-value", "query-secret", "caller-supplied", request.Header.Get("X-User-ID")} {
		if strings.Contains(output.String(), value) {
			t.Fatalf("request log contained %q", value)
		}
	}
}

func TestStartupFailureKeepsDatabaseCredentialsOutOfLogs(t *testing.T) {
	t.Setenv("USERS_DATABASE_URL", "postgres://demo:logging-redaction-marker@%zz/users")
	var output bytes.Buffer
	logger, err := newLogger(&output, "json", "info")
	if err != nil {
		t.Fatal(err)
	}
	if code := run(logger); code != 1 {
		t.Fatalf("startup exit code = %d, want 1", code)
	}
	log := output.String()
	if !strings.Contains(log, "could not configure database pool") || strings.Contains(log, "logging-redaction-marker") {
		t.Fatal("expected a database configuration error without credentials")
	}
}
