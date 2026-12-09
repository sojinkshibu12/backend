// Package servicetoken authenticates payment requests delegated by the gateway.
package servicetoken

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

const issuer = "ledgerline-gateway"
const audience = "ledgerline-payments"
const tokenType = "service+jwt"
const lifetime = 30 * time.Second

var encoding = base64.StdEncoding.Strict()
var ErrInvalid = errors.New("invalid payment service token")

type claims struct {
	jwt.RegisteredClaims
	Method string `json:"method"`
	Path   string `json:"path"`
}

type Signer struct{ key ed25519.PrivateKey }

type Verifier struct {
	key    ed25519.PublicKey
	parser *jwt.Parser
}

func GenerateKey() (seed, public string, err error) {
	key, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", "", err
	}
	return encoding.EncodeToString(private.Seed()), encoding.EncodeToString(key), nil
}

func NewSigner(seed string) (*Signer, error) {
	key, err := encoding.DecodeString(strings.TrimSpace(seed))
	if err != nil || len(key) != ed25519.SeedSize {
		return nil, errors.New("GATEWAY_PAYMENT_SIGNING_SEED must be a base64-encoded Ed25519 seed")
	}
	return &Signer{key: ed25519.NewKeyFromSeed(key)}, nil
}

func NewVerifier(public string) (*Verifier, error) {
	key, err := encoding.DecodeString(strings.TrimSpace(public))
	if err != nil || len(key) != ed25519.PublicKeySize {
		return nil, errors.New("PAYMENTS_GATEWAY_PUBLIC_KEY must be a base64-encoded Ed25519 public key")
	}
	return &Verifier{key: key, parser: jwt.NewParser(
		jwt.WithValidMethods([]string{jwt.SigningMethodEdDSA.Alg()}), jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(), jwt.WithIssuer(issuer), jwt.WithAudience(audience), jwt.WithStrictDecoding(),
	)}, nil
}

func (s *Signer) Issue(owner uuid.UUID, method, path string, now time.Time) (string, error) {
	if owner == uuid.Nil || method == "" || !strings.HasPrefix(path, "/") {
		return "", ErrInvalid
	}
	token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims{
		RegisteredClaims: jwt.RegisteredClaims{Issuer: issuer, Audience: jwt.ClaimStrings{audience}, Subject: owner.String(),
			IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(lifetime)), ID: uuid.NewString()},
		Method: method, Path: path,
	})
	token.Header["typ"] = tokenType
	return token.SignedString(s.key)
}

func (v *Verifier) Verify(raw, method, path string) (uuid.UUID, error) {
	if len(raw) > 2048 || raw == "" {
		return uuid.Nil, ErrInvalid
	}
	var data claims
	token, err := v.parser.ParseWithClaims(raw, &data, func(t *jwt.Token) (any, error) {
		if t.Header["typ"] != tokenType {
			return nil, ErrInvalid
		}
		return v.key, nil
	})
	if err != nil || !token.Valid || data.IssuedAt == nil || data.ExpiresAt == nil || len(data.Audience) != 1 ||
		data.ExpiresAt.Sub(data.IssuedAt.Time) != lifetime || data.Method != method || data.Path != path {
		return uuid.Nil, ErrInvalid
	}
	id, err := uuid.Parse(data.Subject)
	if err != nil || id == uuid.Nil {
		return uuid.Nil, ErrInvalid
	}
	return id, nil
}
