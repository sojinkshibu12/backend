package identity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sojinkshibu/go-backend/users/userdb"
)

const sessionCookie = "wallet_session"
const refreshCookie = "wallet_refresh"

var currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)
var emailAddress = regexp.MustCompile(`^[^@\s[:cntrl:]]+@[^@\s[:cntrl:]]+\.[^@\s[:cntrl:]]+$`)

type Config struct {
	SigningSeed     string
	Issuer          string
	Audience        string
	SecureCookies   bool
	DemoLedger      bool
	ProvisionWallet func(context.Context, uuid.UUID, string) error
}

type Service struct {
	pool     *pgxpool.Pool
	users    *userdb.Queries
	config   Config
	signer   signer
	logger   *slog.Logger
	hashWork chan struct{}
	attempts throttle
}

var _ ServerInterface = (*Service)(nil)

func New(pool *pgxpool.Pool, config Config, logger *slog.Logger) (*Service, error) {
	if config.Issuer == "" {
		config.Issuer = "ledgerline-identity"
	}
	if config.Audience == "" {
		config.Audience = "wallet"
	}
	if config.SecureCookies && config.SigningSeed == "" {
		return nil, errors.New("IDENTITY_SIGNING_SEED is required for HTTPS")
	}
	signer, err := newSigner(config.SigningSeed, config.Issuer, config.Audience)
	if err != nil {
		return nil, err
	}
	logger = logger.With("component", "identity")
	if config.SigningSeed == "" {
		logger.Warn("using an ephemeral identity signing key")
	}
	return &Service{pool: pool, users: userdb.New(pool), config: config, signer: signer, logger: logger,
		hashWork: make(chan struct{}, 4), attempts: throttle{entries: make(map[string]failures)}}, nil
}

func (s *Service) Health(w http.ResponseWriter, _ *http.Request) {
	jsonResponse(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Service) Ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	var migrated bool
	err := s.pool.QueryRow(ctx, `SELECT to_regclass('refresh_token_families') IS NOT NULL`).Scan(&migrated)
	if err != nil || !migrated {
		jsonResponse(w, http.StatusServiceUnavailable, map[string]string{"status": "not ready"})
		return
	}
	jsonResponse(w, http.StatusOK, map[string]string{"status": "ready"})
}

func (s *Service) Register(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !checkBrowserHeader(w, r) {
		return
	}
	var input Registration
	if !decodeJSON(w, r, &input) {
		return
	}
	email := strings.TrimSpace(input.Email)
	currency := "INR"
	if input.Currency != nil && *input.Currency != "" {
		currency = *input.Currency
	}
	if !validRegistration(email, input.Password, currency) {
		apiError(w, http.StatusBadRequest, "Enter a valid email, currency, and password of 12 to 256 bytes.")
		return
	}
	if !s.acquireHashSlot(w) {
		return
	}
	defer s.releaseHashSlot()
	user, err := s.users.CreateUser(r.Context(), userdb.CreateUserParams{Email: email, PasswordHash: passwordHash(input.Password)})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			apiError(w, http.StatusConflict, "Email already registered.")
			return
		}
		s.unavailable(w, r, "user registration failed", err)
		return
	}
	if s.config.ProvisionWallet != nil {
		if err := s.config.ProvisionWallet(r.Context(), user.ID, currency); err != nil {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 3*time.Second)
			defer cancel()
			if cleanupErr := s.users.DeleteUser(ctx, user.ID); cleanupErr != nil {
				s.logger.ErrorContext(ctx, "registration compensation failed", "error_type", fmt.Sprintf("%T", cleanupErr))
			}
			s.unavailable(w, r, "wallet provisioning failed", err)
			return
		}
	}
	jsonResponse(w, http.StatusCreated, map[string]any{"id": user.ID, "email": user.Email, "currency": currency})
}

func validRegistration(email, password, currency string) bool {
	return len(email) <= 320 && emailAddress.MatchString(email) && len(password) >= 12 && len(password) <= 256 &&
		currencyCode.MatchString(currency)
}

func (s *Service) Login(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !checkBrowserHeader(w, r) {
		return
	}
	var input Credentials
	if !decodeJSON(w, r, &input) {
		return
	}
	if input.Transport != nil && !input.Transport.Valid() {
		apiError(w, http.StatusBadRequest, "Transport must be cookie or token.")
		return
	}
	email := strings.TrimSpace(input.Email)
	if len(email) > 320 || len(input.Password) > 256 || input.Password == "" {
		apiError(w, http.StatusUnauthorized, "Invalid email or password.")
		return
	}
	account, ip := loginKeys(email, r.RemoteAddr)
	if delay := s.attempts.delay(time.Now(), account, ip); delay > 0 {
		tooMany(w, int((delay+time.Second-1)/time.Second))
		return
	}
	if !s.acquireHashSlot(w) {
		return
	}
	defer s.releaseHashSlot()
	user, err := s.users.GetUserByEmail(r.Context(), email)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		s.unavailable(w, r, "user login lookup failed", err)
		return
	}
	valid, upgrade := verifyPassword(input.Password, user.PasswordHash)
	if err != nil || !valid || user.Status != "active" {
		s.attempts.fail(time.Now(), account, ip)
		apiError(w, http.StatusUnauthorized, "Invalid email or password.")
		return
	}
	if upgrade {
		params := userdb.UpdateUserPasswordParams{ID: user.ID, PasswordHash: passwordHash(input.Password)}
		if err := s.users.UpdateUserPassword(r.Context(), params); err != nil {
			s.unavailable(w, r, "password migration failed", err)
			return
		}
	}
	token, expiry, err := s.startSession(r.Context(), user)
	if err != nil {
		s.unavailable(w, r, "could not persist login session", err)
		return
	}
	s.attempts.clearAccount(account)
	s.writeSession(w, user, token, expiry, input.Transport != nil && *input.Transport == Token)
}

type authenticatedUser struct {
	claims accessClaims
	user   userdb.User
}

func (s *Service) authenticate(r *http.Request) (authenticatedUser, bool) {
	var token string
	if authorization := r.Header.Get("Authorization"); authorization != "" {
		scheme, value, ok := strings.Cut(authorization, " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") {
			return authenticatedUser{}, false
		}
		token = value
	} else if cookie, err := r.Cookie(sessionCookie); err == nil {
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get("X-Wallet-Request") != "1" {
			return authenticatedUser{}, false
		}
		token = cookie.Value
	}
	claims, valid := s.signer.verify(token, time.Now())
	if !valid {
		return authenticatedUser{}, false
	}
	user, err := s.users.GetUserByID(r.Context(), claims.Subject)
	return authenticatedUser{claims: claims, user: user}, err == nil && user.Status == "active"
}

type principalKey struct{}

// RequireRole verifies the access token and, when a role is supplied, checks
// both the signed claim and the current user's roles.
func (s *Service) RequireRole(role string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			principal, ok := s.authenticate(r)
			if !ok {
				apiError(w, http.StatusUnauthorized, "Sign in to continue.")
				return
			}
			if role != "" && (!slices.Contains(principal.claims.Roles, role) || !slices.Contains(principal.user.Roles, role)) {
				apiError(w, http.StatusForbidden, "This action requires a different role.")
				return
			}
			authenticated := r.WithContext(context.WithValue(r.Context(), principalKey{}, principal.user))
			next.ServeHTTP(w, authenticated)
			r.Pattern = authenticated.Pattern
		})
	}
}

func (s *Service) Protect(next func(http.ResponseWriter, *http.Request, uuid.UUID)) http.HandlerFunc {
	return s.RequireRole("")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next(w, r, r.Context().Value(principalKey{}).(userdb.User).ID)
	})).ServeHTTP
}

func (s *Service) Profile(w http.ResponseWriter, r *http.Request) {
	s.profile(w, r, "")
}

func (s *Service) AdminProfile(w http.ResponseWriter, r *http.Request) {
	s.profile(w, r, "admin")
}

func (s *Service) profile(w http.ResponseWriter, r *http.Request, role string) {
	s.RequireRole(role)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := r.Context().Value(principalKey{}).(userdb.User)
		jsonResponse(w, http.StatusOK, map[string]any{"id": user.ID, "email": user.Email, "roles": user.Roles, "demo_ledger": s.config.DemoLedger})
	})).ServeHTTP(w, r)
}

func (s *Service) acquireHashSlot(w http.ResponseWriter) bool {
	select {
	case s.hashWork <- struct{}{}:
		return true
	default:
		tooMany(w, 1)
		return false
	}
}

func (s *Service) releaseHashSlot() { <-s.hashWork }

func tooMany(w http.ResponseWriter, seconds int) {
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	apiError(w, http.StatusTooManyRequests, "Too many authentication attempts. Try again shortly.")
}

func checkBrowserHeader(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("X-Wallet-Request") != "1" {
		apiError(w, http.StatusForbidden, "Missing request header.")
		return false
	}
	return true
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || contentType != "application/json" {
		apiError(w, http.StatusUnsupportedMediaType, "Send an application/json request body.")
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10))
	if err := dec.Decode(dst); err != nil || dec.Decode(new(any)) != io.EOF {
		apiError(w, http.StatusBadRequest, "Invalid JSON request.")
		return false
	}
	return true
}

func (s *Service) unavailable(w http.ResponseWriter, r *http.Request, message string, err error) {
	s.logger.ErrorContext(r.Context(), message, "error_type", fmt.Sprintf("%T", err))
	apiError(w, http.StatusServiceUnavailable, "Identity service is temporarily unavailable.")
}

func apiError(w http.ResponseWriter, status int, message string) {
	jsonResponse(w, status, map[string]string{"error": message})
}

func jsonResponse(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
