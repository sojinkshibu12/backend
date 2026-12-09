package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/sojinkshibu/go-backend/payments/servicetoken"
)

type signingKey struct {
	id      string
	public  ed25519.PublicKey
	private ed25519.PrivateKey
}

func makeKey(t *testing.T, id string) signingKey {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return signingKey{id, public, private}
}

func testToken(t *testing.T, key signingKey, kid, subject, issuer, audience string, expiry time.Time) string {
	t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwtClaims{
		RegisteredClaims: jwt.RegisteredClaims{Subject: subject, Issuer: issuer, Audience: jwt.ClaimStrings{audience},
			ExpiresAt: jwt.NewNumericDate(expiry), IssuedAt: jwt.NewNumericDate(time.Now().Add(-time.Minute))},
		Roles: []string{"user", "admin"},
	})
	token.Header["kid"] = kid
	value, err := token.SignedString(key.private)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

type receivedRequest struct {
	Method  string
	Path    string
	Body    string
	Headers http.Header
}

type gatewayFixture struct {
	cfg        config
	cache      *jwksCache
	logger     *slog.Logger
	key        signingKey
	activeKey  atomic.Pointer[signingKey]
	fetches    atomic.Int64
	rejectKeys atomic.Bool
	hits       chan receivedRequest
	upstream   *httptest.Server
}

func newFixture(t *testing.T) *gatewayFixture {
	t.Helper()
	cfg, err := loadConfig("", "")
	if err != nil {
		t.Fatal(err)
	}
	f := &gatewayFixture{cfg: cfg, key: makeKey(t, "primary"), hits: make(chan receivedRequest, 32),
		logger: slog.New(slog.NewJSONHandler(io.Discard, nil))}
	f.activeKey.Store(&f.key)
	f.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/jwks.json" {
			f.fetches.Add(1)
			if f.rejectKeys.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			key := f.activeKey.Load()
			w.Header().Set("Content-Type", "application/json")
			if key == nil {
				_, _ = io.WriteString(w, `{"keys":[]}`)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
				"kid": key.id, "kty": "OKP", "crv": "Ed25519", "alg": "EdDSA", "use": "sig",
				"x": base64.RawURLEncoding.EncodeToString(key.public),
			}}})
			return
		}
		if r.URL.Query().Get("slow") == "yes" {
			<-r.Context().Done()
			return
		}
		body, _ := io.ReadAll(r.Body)
		f.hits <- receivedRequest{r.Method, r.URL.RequestURI(), string(body), r.Header.Clone()}
		w.Header().Set(correlationHeader, "upstream-id")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, "identity response")
	}))
	t.Cleanup(f.upstream.Close)
	f.cfg.Upstreams["identity"] = f.upstream.URL
	f.cfg.JWKS.URL = f.upstream.URL + "/.well-known/jwks.json"
	return f
}

func (f *gatewayFixture) handler(t *testing.T) http.Handler {
	t.Helper()
	f.cache = newJWKSCache(f.cfg.JWKS)
	if err := f.cache.refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	return newGateway(f.cfg, f.cache, nil, f.upstream.Client().Transport, f.logger)
}

func (f *gatewayFixture) bearer(t *testing.T, subject string) string {
	return testToken(t, f.key, f.key.id, subject, f.cfg.JWKS.Issuer, f.cfg.JWKS.Audience, time.Now().Add(time.Minute))
}

func TestGatewayProxyAndIdentityHeaders(t *testing.T) {
	f := newFixture(t)
	edge := f.handler(t)
	id := uuid.NewString()
	for _, tc := range []struct {
		name, method, path, token string
		protected                 bool
	}{
		{"public login", http.MethodPost, "/api/session?from=test", f.bearer(t, id), false},
		{"protected profile", http.MethodGet, "/api/session", f.bearer(t, id), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader("payload"))
			req.RemoteAddr = "192.0.2.50:5001"
			req.Header.Set("Authorization", "Bearer "+tc.token)
			req.Header.Set(userIDHeader, "client-user")
			req.Header.Set(rolesHeader, "client-role")
			req.Header.Set("X-Auth-User", "client-alias")
			req.Header.Set("X-Forwarded-For", "192.0.2.100")
			req.Header.Set("X-Forwarded-User", "client-forwarded-user")
			req.Header.Set("Connection", userIDHeader+", "+correlationHeader)
			req.Header.Set(correlationHeader, "trace-123")
			rec := httptest.NewRecorder()
			edge.ServeHTTP(rec, req)
			if rec.Code != http.StatusCreated || rec.Body.String() != "identity response" {
				t.Fatalf("proxy returned HTTP %d with %q", rec.Code, rec.Body.String())
			}
			if values := rec.Header().Values(correlationHeader); len(values) != 1 || values[0] != "trace-123" {
				t.Fatalf("unexpected response correlation ID: %v", values)
			}
			got := <-f.hits
			if got.Method != tc.method || got.Path != tc.path || got.Body != "payload" || got.Headers.Get(correlationHeader) != "trace-123" {
				t.Fatalf("upstream did not receive the expected request fields")
			}
			if got.Headers.Get("X-Auth-User") != "" || got.Headers.Get("X-Forwarded-User") != "" ||
				got.Headers.Get("X-Forwarded-For") != "192.0.2.50" {
				t.Fatal("untrusted forwarding or identity headers reached the upstream")
			}
			if tc.protected {
				if got.Headers.Get(userIDHeader) != id || got.Headers.Get(rolesHeader) != "user,admin" {
					t.Fatal("verified identity was not forwarded")
				}
			} else if got.Headers.Get(userIDHeader) != "" || got.Headers.Get(rolesHeader) != "" {
				t.Fatal("public request forwarded an identity header")
			}
		})
	}
}

func TestGatewayJWTValidationAndCache(t *testing.T) {
	f := newFixture(t)
	edge := f.handler(t)
	id := uuid.NewString()
	now := time.Now()
	other := makeKey(t, "other")
	valid := f.bearer(t, id)
	for _, tc := range []struct {
		name, token string
		status      int
	}{
		{"valid", valid, 201},
		{"missing", "", 401},
		{"expired", testToken(t, f.key, f.key.id, id, f.cfg.JWKS.Issuer, f.cfg.JWKS.Audience, now.Add(-time.Second)), 401},
		{"wrong issuer", testToken(t, f.key, f.key.id, id, "wrong", f.cfg.JWKS.Audience, now.Add(time.Minute)), 401},
		{"wrong audience", testToken(t, f.key, f.key.id, id, f.cfg.JWKS.Issuer, "wrong", now.Add(time.Minute)), 401},
		{"wrong key", testToken(t, other, f.key.id, id, f.cfg.JWKS.Issuer, f.cfg.JWKS.Audience, now.Add(time.Minute)), 401},
		{"unknown key ID", testToken(t, f.key, "unknown", id, f.cfg.JWKS.Issuer, f.cfg.JWKS.Audience, now.Add(time.Minute)), 401},
		{"invalid subject", testToken(t, f.key, f.key.id, "not-a-uuid", f.cfg.JWKS.Issuer, f.cfg.JWKS.Audience, now.Add(time.Minute)), 401},
		{"malformed", valid + ".invalid", 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := call(edge, http.MethodGet, "/api/session", tc.token, "198.51.100.10:1234")
			if rec.Code != tc.status {
				t.Fatalf("got HTTP %d, want %d", rec.Code, tc.status)
			}
		})
	}
	cookieReq := httptest.NewRequest(http.MethodGet, "/api/session", nil)
	cookieReq.AddCookie(&http.Cookie{Name: "wallet_session", Value: valid})
	rec := httptest.NewRecorder()
	edge.ServeHTTP(rec, cookieReq)
	if rec.Code != 201 || f.fetches.Load() != 1 || len(f.hits) != 2 {
		t.Fatalf("expected two verified requests and one JWKS fetch")
	}
}

func call(edge http.Handler, method, path, token, remote string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	req.RemoteAddr = remote
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	edge.ServeHTTP(rec, req)
	return rec
}

func TestGatewayJWKSRotationAndOutage(t *testing.T) {
	f := newFixture(t)
	f.cfg.JWKS.RefreshInterval = duration{20 * time.Millisecond}
	f.cfg.JWKS.MaxAge = duration{250 * time.Millisecond}
	edge := f.handler(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go f.cache.refreshPeriodically(ctx, f.logger)
	old := f.bearer(t, uuid.NewString())
	peer := "198.51.100.11:2000"
	updated := makeKey(t, "rotated")
	f.activeKey.Store(&updated)
	eventually(t, func() bool {
		set := f.cache.current.Load()
		return set != nil && set.keys[updated.id] != nil
	})
	latest := testToken(t, updated, updated.id, uuid.NewString(), f.cfg.JWKS.Issuer, f.cfg.JWKS.Audience, time.Now().Add(time.Minute))
	if call(edge, http.MethodGet, "/api/session", old, peer).Code != 401 ||
		call(edge, http.MethodGet, "/api/session", latest, peer).Code != 201 {
		t.Fatal("rotation did not replace the original key")
	}
	f.rejectKeys.Store(true)
	if call(edge, http.MethodGet, "/api/session", latest, peer).Code != 201 {
		t.Fatal("gateway discarded fresh keys during a brief outage")
	}
	eventually(t, func() bool { return f.cache.fresh() == nil })
	if call(edge, http.MethodGet, "/api/session", latest, peer).Code != 503 ||
		call(edge, http.MethodGet, "/readyz", "", peer).Code != 503 ||
		call(edge, http.MethodPost, "/api/session", "", peer).Code != 201 {
		t.Fatal("stale keys should fail protected routes and readiness while public routes stay available")
	}
	f.rejectKeys.Store(false)
	eventually(t, func() bool { return f.cache.fresh() != nil })
	if call(edge, http.MethodGet, "/readyz", "", peer).Code != 200 {
		t.Fatal("gateway did not become ready again when JWKS recovered")
	}
	f.activeKey.Store(nil)
	eventually(t, func() bool { return len(f.cache.current.Load().keys) == 0 })
	if call(edge, http.MethodGet, "/api/session", latest, peer).Code != 503 {
		t.Fatal("explicit key removal left a previously trusted token usable")
	}
}

func eventually(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition was not met before the deadline")
}

func TestGatewayCORSBodyLimitsAndTimeout(t *testing.T) {
	f := newFixture(t)
	f.cfg.MaxBodyBytes = 4
	f.cfg.UpstreamTimeout = duration{50 * time.Millisecond}
	edge := f.handler(t)

	preflight := httptest.NewRequest(http.MethodOptions, "/api/session", nil)
	preflight.Header.Set("Origin", "http://localhost:8020")
	preflight.Header.Set("Access-Control-Request-Method", "GET")
	preflight.Header.Set("Access-Control-Request-Headers", "authorization,x-correlation-id")
	res := httptest.NewRecorder()
	edge.ServeHTTP(res, preflight)
	if res.Code != 204 || res.Header().Get("Access-Control-Allow-Origin") != "http://localhost:8020" ||
		res.Header().Get("Access-Control-Allow-Credentials") != "true" || len(f.hits) != 0 {
		t.Fatal("allowed preflight did not terminate at the gateway")
	}
	for _, unknownSize := range []bool{false, true} {
		req := httptest.NewRequest(http.MethodPost, "/api/session", strings.NewReader("12345"))
		if unknownSize {
			req.ContentLength = -1
			req.TransferEncoding = []string{"chunked"}
		}
		req.Header.Set(correlationHeader, "invalid ID with spaces")
		res = httptest.NewRecorder()
		edge.ServeHTTP(res, req)
		if _, err := uuid.Parse(res.Header().Get(correlationHeader)); res.Code != 413 || err != nil || len(f.hits) != 0 {
			t.Fatal("oversize request was not rejected with a generated correlation ID")
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/api/session", strings.NewReader("1234"))
	req.Header.Set("Origin", "https://unapproved.example")
	res = httptest.NewRecorder()
	edge.ServeHTTP(res, req)
	if res.Code != 201 || res.Header().Get("Access-Control-Allow-Origin") != "" || (<-f.hits).Body != "1234" {
		t.Fatal("allowed body did not pass or upstream CORS bypassed the allowlist")
	}
	if res := call(edge, http.MethodPost, "/api/session?slow=yes", "", "198.51.100.22:2000"); res.Code != 504 {
		t.Fatalf("slow upstream returned HTTP %d", res.Code)
	}
	if res := call(edge, http.MethodPost, "/unconfigured", "", "198.51.100.22:2000"); res.Code != 404 {
		t.Fatalf("unconfigured route returned HTTP %d", res.Code)
	}
}

func TestGatewayRateLimitsPerUserAndIP(t *testing.T) {
	f := newFixture(t)
	f.cfg.Rate = rateConfig{IPRate: 0.01, IPBurst: 2, UserRate: 0.01, UserBurst: 1}
	edge := f.handler(t)
	token := f.bearer(t, uuid.NewString())
	another := f.bearer(t, uuid.NewString())
	for _, tc := range []struct {
		path, token, peer string
		want              int
	}{
		{"/api/session", token, "198.51.100.1:1001", 201},
		{"/api/session", token, "198.51.100.2:1001", 429},
		{"/api/session", another, "198.51.100.2:1002", 201},
		{"/api/session", another, "198.51.100.2:1003", 429},
	} {
		res := call(edge, http.MethodGet, tc.path, tc.token, tc.peer)
		if res.Code != tc.want || (res.Code == 429 && res.Header().Get("Retry-After") == "") {
			t.Fatalf("rate limit returned HTTP %d, want %d", res.Code, tc.want)
		}
	}
	if len(f.hits) != 2 {
		t.Fatal("rate limited requests reached the upstream")
	}
}

func TestGatewayDelegatesPaymentRequests(t *testing.T) {
	f := newFixture(t)
	seed, public, err := servicetoken.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	signer, err := servicetoken.NewSigner(seed)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := servicetoken.NewVerifier(public)
	if err != nil {
		t.Fatal(err)
	}
	owner := uuid.New()
	paymentPath := "/api/payments/" + uuid.NewString()
	edgeToken := f.bearer(t, owner.String())
	var hits atomic.Int64
	payment := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		id, err := verifier.Verify(token, r.Method, r.URL.Path)
		if err != nil || id != owner || token == edgeToken || r.Header.Get("Cookie") != "" || r.Header.Get("X-User-ID") != owner.String() {
			t.Error("gateway did not delegate only the verified payment identity")
			w.WriteHeader(401)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(payment.Close)
	f.cfg.Upstreams["payments"] = payment.URL
	disabled := f.handler(t)
	if got := call(disabled, http.MethodGet, paymentPath, edgeToken, "198.51.100.5:1000"); got.Code != 503 {
		t.Fatalf("unconfigured payment signer returned %d", got.Code)
	}
	edge := newGateway(f.cfg, f.cache, signer, f.upstream.Client().Transport, f.logger)
	if got := call(edge, http.MethodGet, paymentPath, "", "198.51.100.5:1000"); got.Code != 401 {
		t.Fatalf("unverified payment request returned %d", got.Code)
	}
	req := httptest.NewRequest(http.MethodGet, paymentPath, nil)
	req.AddCookie(&http.Cookie{Name: "wallet_session", Value: edgeToken})
	req.Header.Set("X-User-ID", uuid.NewString())
	rec := httptest.NewRecorder()
	edge.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || hits.Load() != 1 {
		t.Fatalf("authorized payment request returned %d, upstream got %d requests", rec.Code, hits.Load())
	}
}
