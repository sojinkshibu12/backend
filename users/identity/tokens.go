package identity

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
)

const accessLifetime = 15 * time.Minute
const refreshLifetime = 30 * 24 * time.Hour

var tokenEncoding = base64.RawURLEncoding.Strict()

type accessClaims struct {
	Subject  uuid.UUID `json:"sub"`
	Issuer   string    `json:"iss"`
	Audience string    `json:"aud"`
	IssuedAt int64     `json:"iat"`
	Expires  int64     `json:"exp"`
	Roles    []string  `json:"roles"`
}

type signer struct {
	private                       ed25519.PrivateKey
	public                        ed25519.PublicKey
	kid, issuer, audience, header string
}

func newSigner(seed, issuer, audience string) (signer, error) {
	var raw []byte
	if seed == "" {
		raw = make([]byte, ed25519.SeedSize)
		rand.Read(raw)
	} else {
		var err error
		raw, err = base64.StdEncoding.Strict().DecodeString(seed)
		if err != nil || len(raw) != ed25519.SeedSize {
			return signer{}, errors.New("IDENTITY_SIGNING_SEED must be a base64-encoded 32-byte Ed25519 seed")
		}
	}
	private := ed25519.NewKeyFromSeed(raw)
	public := private.Public().(ed25519.PublicKey)
	thumbprint := sha256.Sum256(public)
	kid := tokenEncoding.EncodeToString(thumbprint[:])
	header, _ := json.Marshal(map[string]string{"alg": "EdDSA", "typ": "JWT", "kid": kid})
	return signer{private: private, public: public, kid: kid, issuer: issuer, audience: audience, header: tokenEncoding.EncodeToString(header)}, nil
}

func (s signer) issue(id uuid.UUID, roles []string, now time.Time) string {
	payload, _ := json.Marshal(accessClaims{
		Subject: id, Issuer: s.issuer, Audience: s.audience, IssuedAt: now.Unix(),
		Expires: now.Add(accessLifetime).Unix(), Roles: roles,
	})
	message := s.header + "." + tokenEncoding.EncodeToString(payload)
	return message + "." + tokenEncoding.EncodeToString(ed25519.Sign(s.private, []byte(message)))
}

func (s signer) verify(token string, now time.Time) (accessClaims, bool) {
	var claims accessClaims
	if len(token) > 4096 {
		return claims, false
	}
	header, rest, ok := strings.Cut(token, ".")
	body, signature, found := strings.Cut(rest, ".")
	if !ok || !found || header != s.header {
		return claims, false
	}
	sig, err := tokenEncoding.DecodeString(signature)
	if err != nil || !ed25519.Verify(s.public, []byte(header+"."+body), sig) {
		return claims, false
	}
	raw, err := tokenEncoding.DecodeString(body)
	if err != nil || json.Unmarshal(raw, &claims) != nil {
		return claims, false
	}
	return claims, claims.Subject != uuid.Nil && claims.Issuer == s.issuer && claims.Audience == s.audience &&
		claims.IssuedAt <= now.Unix() && claims.Expires > now.Unix() &&
		claims.IssuedAt >= now.Add(-accessLifetime).Unix() && claims.Expires == claims.IssuedAt+int64(accessLifetime.Seconds())
}

func (s *Service) JWKS(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "public, max-age=300")
	jsonResponse(w, http.StatusOK, map[string]any{"keys": []map[string]string{{
		"kty": "OKP", "crv": "Ed25519", "alg": "EdDSA", "use": "sig", "kid": s.signer.kid,
		"x": tokenEncoding.EncodeToString(s.signer.public),
	}}})
}

func newRefreshToken() (string, string) {
	raw := make([]byte, 32)
	rand.Read(raw)
	token := tokenEncoding.EncodeToString(raw)
	return token, refreshHash(token)
}

func refreshHash(token string) string {
	digest := sha256.Sum256([]byte(token))
	return hex.EncodeToString(digest[:])
}

func validRefreshToken(token string) bool {
	if len(token) != tokenEncoding.EncodedLen(32) {
		return false
	}
	raw, err := tokenEncoding.DecodeString(token)
	return err == nil && len(raw) == 32
}
