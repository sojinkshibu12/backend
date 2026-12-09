//go:build integration

package identity

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sojinkshibu/go-backend/users/userdb"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
)

func identityDatabase(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("IDENTITY_TEST_DATABASE_URL")
	withContainer := dsn == ""
	if withContainer {
		container, err := postgres.Run(t.Context(), "postgres:17-alpine",
			postgres.WithDatabase("identity_test"), postgres.WithUsername("identity_test"),
			postgres.WithPassword("identity_test"), postgres.BasicWaitStrategies())
		if container != nil {
			t.Cleanup(func() {
				if err := testcontainers.TerminateContainer(container); err != nil {
					t.Error(err)
				}
			})
		}
		if err != nil {
			t.Fatal(err)
		}
		dsn, err = container.ConnectionString(t.Context(), "sslmode=disable")
		if err != nil {
			t.Fatal(err)
		}
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal("could not configure identity test database")
	}
	t.Cleanup(pool.Close)
	if withContainer {
		migrations, err := filepath.Glob("../db/migrations/*.sql")
		if err != nil || len(migrations) == 0 {
			t.Fatal("identity migrations were not found")
		}
		for _, name := range migrations {
			data, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			up, _, ok := strings.Cut(string(data), "-- +goose Down")
			if !ok {
				t.Fatalf("missing Down marker in %s", name)
			}
			if _, err := pool.Exec(t.Context(), up); err != nil {
				t.Fatalf("apply %s: %v", name, err)
			}
		}
	}
	return pool
}

func TestIdentityPostgres(t *testing.T) {
	pool := identityDatabase(t)
	service, err := New(pool, Config{}, testLogger())
	if err != nil {
		t.Fatal(err)
	}
	router := Handler(service)
	request := func(method, path, payload, access string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(payload))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Wallet-Request", "1")
		if access != "" {
			r.Header.Set("Authorization", "Bearer "+access)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}
	if w := request(http.MethodGet, "/readyz", "", ""); w.Code != 200 {
		t.Fatalf("readiness returned %d", w.Code)
	}
	email := "identity-" + uuid.NewString() + "@example.com"
	credentials := `{"email":"` + email + `","password":"local-test-password","transport":"token"}`
	registration := `{"email":"` + email + `","password":"local-test-password"}`
	if w := request(http.MethodPost, "/api/users", registration, ""); w.Code != 201 {
		t.Fatalf("registration returned %d", w.Code)
	}
	q := userdb.New(pool)
	user, err := q.GetUserByEmail(t.Context(), email)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := q.DeleteUser(ctx, user.ID); err != nil {
			t.Error(err)
		}
	})
	if !strings.HasPrefix(user.PasswordHash, phcPrefix) {
		t.Fatal("registration did not persist an Argon2id PHC hash")
	}
	if w := request(http.MethodPost, "/api/users", registration, ""); w.Code != 409 {
		t.Fatalf("duplicate registration returned %d", w.Code)
	}
	decode := func(w *httptest.ResponseRecorder) Session {
		t.Helper()
		var session Session
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &session) != nil || session.RefreshToken == nil || session.AccessToken == nil {
			t.Fatalf("token response returned %d", w.Code)
		}
		return session
	}
	first := decode(request(http.MethodPost, "/api/session", credentials, ""))
	if w := request(http.MethodGet, "/api/admin/session", "", *first.AccessToken); w.Code != 403 {
		t.Fatalf("ordinary user's admin request returned %d", w.Code)
	}
	if _, err := pool.Exec(t.Context(), `UPDATE users SET roles=ARRAY['user','admin'] WHERE id=$1`, user.ID); err != nil {
		t.Fatal(err)
	}
	old, err := q.GetRefreshToken(t.Context(), refreshHash(*first.RefreshToken))
	if err != nil || old.TokenHash == *first.RefreshToken {
		t.Fatal("refresh token was not persisted as a hash")
	}
	payload := func(token string) string { return `{"refresh_token":"` + token + `"}` }
	responses := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() {
			responses <- request(http.MethodPost, "/api/session/refresh", payload(*first.RefreshToken), "")
		}()
	}
	a, b := <-responses, <-responses
	if a.Code == 401 {
		a, b = b, a
	}
	second := decode(a)
	if b.Code != 401 || *first.RefreshToken == *second.RefreshToken {
		t.Fatal("concurrent refresh did not rotate once and reject reuse")
	}
	if w := request(http.MethodPost, "/api/session/refresh", payload(*second.RefreshToken), ""); w.Code != 401 {
		t.Fatalf("revoked family's replacement returned %d", w.Code)
	}
	fresh := decode(request(http.MethodPost, "/api/session", credentials, ""))
	if w := request(http.MethodGet, "/api/admin/session", "", *fresh.AccessToken); w.Code != 200 {
		t.Fatalf("admin role returned %d", w.Code)
	}
	if w := request(http.MethodDelete, "/api/session", payload(*fresh.RefreshToken), ""); w.Code != 204 {
		t.Fatalf("logout returned %d", w.Code)
	}
	if w := request(http.MethodPost, "/api/session/refresh", payload(*fresh.RefreshToken), ""); w.Code != 401 {
		t.Fatalf("logged-out session refreshed with %d", w.Code)
	}
	browser := request(http.MethodPost, "/api/session", registration, "")
	if browser.Code != 200 || strings.Contains(browser.Body.String(), "refresh_token") {
		t.Fatal("browser login did not use cookie-only credentials")
	}
	var browserRefresh *http.Cookie
	for _, cookie := range browser.Result().Cookies() {
		if cookie.Name == refreshCookie && cookie.HttpOnly && cookie.SameSite == http.SameSiteStrictMode {
			browserRefresh = cookie
		}
	}
	if browserRefresh == nil {
		t.Fatal("browser refresh cookie missing")
	}
	r := httptest.NewRequest(http.MethodPost, "/api/session/refresh", nil)
	r.AddCookie(browserRefresh)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatalf("refresh without CSRF header returned %d", w.Code)
	}
	r.Header.Set("X-Wallet-Request", "1")
	w = httptest.NewRecorder()
	router.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("browser refresh returned %d", w.Code)
	}
}
