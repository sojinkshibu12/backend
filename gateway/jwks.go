package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"sync/atomic"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

var errKeysUnavailable = errors.New("JWT verification keys unavailable")
var errInvalidJWT = errors.New("invalid access token")
var keyIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)
var rolePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

type jwtClaims struct {
	jwt.RegisteredClaims
	Roles []string `json:"roles"`
}

type principal struct {
	userID uuid.UUID
	roles  []string
}

type snapshot struct {
	keys    map[string]ed25519.PublicKey
	fetched time.Time
}

type jwksCache struct {
	cfg     jwksConfig
	client  *http.Client
	parser  *jwt.Parser
	current atomic.Pointer[snapshot]
}

func newJWKSCache(cfg jwksConfig) *jwksCache {
	return &jwksCache{
		cfg: cfg,
		client: &http.Client{
			Timeout:       cfg.Timeout.Duration,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		parser: jwt.NewParser(jwt.WithValidMethods([]string{jwt.SigningMethodEdDSA.Alg()}),
			jwt.WithIssuer(cfg.Issuer), jwt.WithAudience(cfg.Audience), jwt.WithExpirationRequired(),
			jwt.WithIssuedAt(), jwt.WithStrictDecoding()),
	}
}

func (c *jwksCache) fresh() *snapshot {
	value := c.current.Load()
	if value == nil || len(value.keys) == 0 || time.Since(value.fetched) >= c.cfg.MaxAge.Duration {
		return nil
	}
	return value
}

func (c *jwksCache) verify(raw string) (principal, error) {
	if len(raw) == 0 || len(raw) > 4096 {
		return principal{}, errInvalidJWT
	}
	keys := c.fresh()
	if keys == nil {
		return principal{}, errKeysUnavailable
	}
	var claims jwtClaims
	token, err := c.parser.ParseWithClaims(raw, &claims, func(token *jwt.Token) (any, error) {
		kid, ok := token.Header["kid"].(string)
		if !ok || !keyIDPattern.MatchString(kid) {
			return nil, errInvalidJWT
		}
		key, ok := keys.keys[kid]
		if !ok {
			return nil, errInvalidJWT
		}
		return key, nil
	})
	if err != nil || !token.Valid {
		return principal{}, errInvalidJWT
	}
	id, err := uuid.Parse(claims.Subject)
	if err != nil || id == uuid.Nil || len(claims.Roles) > 16 {
		return principal{}, errInvalidJWT
	}
	for _, role := range claims.Roles {
		if !rolePattern.MatchString(role) {
			return principal{}, errInvalidJWT
		}
	}
	return principal{userID: id, roles: claims.Roles}, nil
}

func (c *jwksCache) refresh(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.cfg.URL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("JWKS returned HTTP %d", resp.StatusCode)
	}
	const maxJWKSBytes = 64 << 10
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxJWKSBytes+1))
	if err != nil {
		return err
	}
	if len(raw) > maxJWKSBytes {
		return errors.New("JWKS response too large")
	}
	var set struct {
		Keys []struct {
			ID    string `json:"kid"`
			Kind  string `json:"kty"`
			Curve string `json:"crv"`
			Alg   string `json:"alg"`
			Use   string `json:"use"`
			X     string `json:"x"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(raw, &set); err != nil || set.Keys == nil {
		return errors.New("invalid JWKS document")
	}
	keys := make(map[string]ed25519.PublicKey)
	for _, key := range set.Keys {
		if key.Kind != "OKP" || key.Curve != "Ed25519" || (key.Alg != "" && key.Alg != "EdDSA") || (key.Use != "" && key.Use != "sig") {
			continue
		}
		decoded, err := base64.RawURLEncoding.Strict().DecodeString(key.X)
		if err != nil || len(decoded) != ed25519.PublicKeySize || !keyIDPattern.MatchString(key.ID) || keys[key.ID] != nil {
			return errors.New("invalid or duplicate Ed25519 signing key in JWKS")
		}
		keys[key.ID] = ed25519.PublicKey(decoded)
	}
	c.current.Store(&snapshot{keys: keys, fetched: time.Now()})
	return nil
}

func (c *jwksCache) refreshPeriodically(ctx context.Context, logger *slog.Logger) {
	ticker := time.NewTicker(c.cfg.RefreshInterval.Duration)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := c.refresh(ctx); err != nil && ctx.Err() == nil {
				logger.Warn("JWKS refresh failed", "error", err)
			}
		}
	}
}
