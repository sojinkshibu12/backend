package main

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/sojinkshibu/go-backend/users/userdb"
)

const (
	sessionDuration = 15 * time.Minute
	sessionCookie   = "wallet_session"
	passwordRounds  = 600_000
)

type sessions struct {
	key      []byte
	users    *userdb.Queries
	secure   bool
	authWork chan struct{}
	attempts *passwordAttempts
}

type passwordAttempts struct {
	mu       sync.Mutex
	counters map[string]int
	resetAt  time.Time
}

func (a *passwordAttempts) allow(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	if !now.Before(a.resetAt) {
		a.counters = make(map[string]int)
		a.resetAt = now.Add(time.Minute)
	}
	count, present := a.counters[host]
	if count >= 20 || (!present && len(a.counters) >= 8192) {
		return false
	}
	a.counters[host] = count + 1
	return true
}

type claims struct {
	Subject  uuid.UUID `json:"sub"`
	Issuer   string    `json:"iss"`
	Audience string    `json:"aud"`
	Expires  int64     `json:"exp"`
}

var tokenEncoding = base64.RawURLEncoding
var jwtHeader = tokenEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))

func (s sessions) sign(message string) []byte {
	mac := hmac.New(sha256.New, s.key)
	_, _ = mac.Write([]byte(message))
	return mac.Sum(nil)
}

func (s sessions) issue(id uuid.UUID, now time.Time) string {
	body, _ := json.Marshal(claims{id, "wallet-api", "wallet", now.Add(sessionDuration).Unix()})
	message := jwtHeader + "." + tokenEncoding.EncodeToString(body)
	return message + "." + tokenEncoding.EncodeToString(s.sign(message))
}

func (s sessions) verify(token string, now time.Time) uuid.UUID {
	if len(token) > 2048 {
		return uuid.Nil
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != jwtHeader {
		return uuid.Nil
	}
	signature, err := tokenEncoding.DecodeString(parts[2])
	if err != nil || !hmac.Equal(s.sign(parts[0]+"."+parts[1]), signature) {
		return uuid.Nil
	}
	raw, err := tokenEncoding.DecodeString(parts[1])
	var data claims
	if err != nil || json.Unmarshal(raw, &data) != nil || data.Issuer != "wallet-api" ||
		data.Audience != "wallet" || data.Expires <= now.Unix() ||
		data.Expires > now.Add(sessionDuration).Unix() {
		return uuid.Nil
	}
	return data.Subject
}

func (s sessions) identity(r *http.Request) uuid.UUID {
	var token string
	if authorization := r.Header.Get("Authorization"); authorization != "" {
		scheme, value, ok := strings.Cut(authorization, " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") {
			return uuid.Nil
		}
		token = value
	} else if cookie, err := r.Cookie(sessionCookie); err == nil {
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get("X-Wallet-Request") != "1" {
			return uuid.Nil
		}
		token = cookie.Value
	}
	id := s.verify(token, time.Now())
	if id != uuid.Nil {
		if user, err := s.users.GetUserByID(r.Context(), id); err == nil && user.Status == "active" {
			return id
		}
	}
	return uuid.Nil
}

func (s sessions) protect(next func(http.ResponseWriter, *http.Request, uuid.UUID)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id := s.identity(r)
		if id == uuid.Nil {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "Sign in to continue."})
			return
		}
		next(w, r, id)
	}
}

func (s sessions) setCookie(w http.ResponseWriter, token string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: token, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: s.secure, SameSite: http.SameSiteStrictMode,
	})
}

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

func passwordHash(password string) string {
	salt := make([]byte, 16)
	rand.Read(salt)
	digest, _ := pbkdf2.Key(sha256.New, password, salt, passwordRounds, 32)
	return "pbkdf2-sha256$600000$" + hex.EncodeToString(salt) + "$" + hex.EncodeToString(digest)
}

func verifyPassword(password, stored string) (valid, legacy bool) {
	fields := strings.Split(stored, "$")
	if len(fields) == 4 && fields[0] == "pbkdf2-sha256" && fields[1] == "600000" {
		salt, saltErr := hex.DecodeString(fields[2])
		expected, hashErr := hex.DecodeString(fields[3])
		if saltErr == nil && hashErr == nil && len(salt) == 16 && len(expected) == 32 {
			actual, _ := pbkdf2.Key(sha256.New, password, salt, passwordRounds, 32)
			return subtle.ConstantTimeCompare(actual, expected) == 1, false
		}
	}
	// Keep the expensive computation comparable for missing accounts and old hashes.
	_, _ = pbkdf2.Key(sha256.New, password, make([]byte, 16), passwordRounds, 32)
	expected, err := hex.DecodeString(stored)
	digest := sha256.Sum256([]byte(password))
	return err == nil && subtle.ConstantTimeCompare(digest[:], expected) == 1, true
}

func (s sessions) limitPasswordWork(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.attempts.allow(r.RemoteAddr) {
			w.Header().Set("Retry-After", "60")
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "Too many authentication requests. Try again shortly."})
			return
		}
		select {
		case s.authWork <- struct{}{}:
			defer func() { <-s.authWork }()
			next(w, r)
		default:
			w.Header().Set("Retry-After", "1")
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "Too many authentication requests. Try again shortly."})
		}
	}
}

func (s sessions) login(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var request registerRequest
	if !walletJSON(w, r, &request) {
		return
	}
	if len(request.Password) > 256 || len(request.Email) > 320 {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "Invalid email or password."})
		return
	}
	user, err := s.users.GetUserByEmail(r.Context(), strings.TrimSpace(request.Email))
	valid, legacy := verifyPassword(request.Password, user.PasswordHash)
	if err != nil || !valid || user.Status != "active" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "Invalid email or password."})
		return
	}
	if legacy {
		params := userdb.UpdateUserPasswordParams{ID: user.ID, PasswordHash: passwordHash(request.Password)}
		if err := s.users.UpdateUserPassword(r.Context(), params); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Sign-in is temporarily unavailable."})
			return
		}
	}
	token := s.issue(user.ID, time.Now())
	s.setCookie(w, token, int(sessionDuration.Seconds()))
	writeJSON(w, http.StatusOK, map[string]any{"id": user.ID, "email": user.Email})
}
