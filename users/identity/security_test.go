package identity

import (
	"crypto/ed25519"
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestAccessTokenValidation(t *testing.T) {
	trusted, err := newSigner("", "identity", "wallet")
	if err != nil {
		t.Fatal(err)
	}
	wrong, err := newSigner("", "identity", "wallet")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Second)
	user := uuid.New()
	token := trusted.issue(user, []string{"user", "admin"}, now)
	parts := strings.Split(token, ".")
	tampered := parts[0] + "." + tokenEncoding.EncodeToString([]byte(`{"roles":["admin"]}`)) + "." + parts[2]
	wrongKey := parts[0] + "." + parts[1] + "." + tokenEncoding.EncodeToString(ed25519.Sign(wrong.private, []byte(parts[0]+"."+parts[1])))
	for _, test := range []struct {
		name, token string
		at          time.Time
		valid       bool
	}{
		{"valid", token, now, true},
		{"expired", token, now.Add(accessLifetime), false},
		{"tampered", tampered, now, false},
		{"wrong key", wrongKey, now, false},
		{"unknown key ID", wrong.issue(user, []string{"user"}, now), now, false},
		{"future issue time", token, now.Add(-time.Second), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			claims, valid := trusted.verify(test.token, test.at)
			if valid != test.valid || (valid && (claims.Subject != user || !slices.Contains(claims.Roles, "admin"))) {
				t.Fatalf("valid = %v, expected %v", valid, test.valid)
			}
		})
	}
	recorder := httptest.NewRecorder()
	(&Service{signer: trusted}).JWKS(recorder, httptest.NewRequest(http.MethodGet, "/.well-known/jwks.json", nil))
	var jwks struct{ Keys []map[string]string }
	if err := json.Unmarshal(recorder.Body.Bytes(), &jwks); err != nil || len(jwks.Keys) != 1 {
		t.Fatalf("invalid JWKS: %v", err)
	}
	jwk := jwks.Keys[0]
	public, err := tokenEncoding.DecodeString(jwk["x"])
	sig, sigErr := tokenEncoding.DecodeString(parts[2])
	if err != nil || sigErr != nil || jwk["kid"] != trusted.kid || jwk["kty"] != "OKP" || jwk["crv"] != "Ed25519" || jwk["d"] != "" ||
		!ed25519.Verify(public, []byte(parts[0]+"."+parts[1]), sig) {
		t.Fatal("public JWKS cannot verify the access token")
	}
}

func TestPasswordHashes(t *testing.T) {
	const password = "a correct test password"
	encoded := passwordHash(password)
	if !strings.HasPrefix(encoded, phcPrefix) || encoded == passwordHash(password) {
		t.Fatal("expected a salted Argon2id PHC hash")
	}
	legacySHA := sha256.Sum256([]byte(password))
	salt := make([]byte, saltSize)
	legacyPBKDF, err := pbkdf2.Key(sha256.New, password, salt, 600_000, digestSize)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, password, hash string
		valid, upgrade       bool
	}{
		{"correct", password, encoded, true, false},
		{"incorrect", "unmatched password", encoded, false, false},
		{"malformed", password, phcPrefix + "invalid", false, false},
		{"legacy SHA-256", password, hex.EncodeToString(legacySHA[:]), true, true},
		{"legacy PBKDF2", password, "pbkdf2-sha256$600000$" + hex.EncodeToString(salt) + "$" + hex.EncodeToString(legacyPBKDF), true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			valid, upgrade := verifyPassword(test.password, test.hash)
			if valid != test.valid || upgrade != test.upgrade {
				t.Fatalf("got valid=%v, upgrade=%v", valid, upgrade)
			}
		})
	}
}

func TestRegistrationValidation(t *testing.T) {
	for _, test := range []struct {
		name, email, password, currency string
		valid                           bool
	}{
		{"valid", "test@example.com", "valid password", "INR", true},
		{"invalid email", "test@example", "valid password", "INR", false},
		{"short password", "test@example.com", "short", "INR", false},
		{"bad currency", "test@example.com", "valid password", "usd", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := validRegistration(test.email, test.password, test.currency); got != test.valid {
				t.Fatalf("valid=%v, want %v", got, test.valid)
			}
		})
	}
}

func TestFailureDelay(t *testing.T) {
	now := time.Now()
	limiter := throttle{entries: make(map[string]failures)}
	account, ip := loginKeys("User@example.com", "127.0.0.1:8200")
	for i, expected := range []time.Duration{0, 0, time.Second, 2 * time.Second, 4 * time.Second} {
		limiter.fail(now, account, ip)
		for _, key := range []string{account, ip} {
			if actual := limiter.delay(now, key); actual != expected {
				t.Fatalf("attempt %d: got %s, want %s", i+1, actual, expected)
			}
		}
	}
	limiter.clearAccount(account)
	if limiter.delay(now, account) != 0 || limiter.delay(now, ip) != 4*time.Second || limiter.delay(now.Add(attemptWindow), ip) != 0 {
		t.Fatal("account success should reset only the account counter and failures should expire")
	}
}

func testLogger() *slog.Logger { return slog.New(slog.NewJSONHandler(io.Discard, nil)) }
