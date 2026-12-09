package identity

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/sojinkshibu/go-backend/users/userdb"
)

var errInvalidRefresh = errors.New("invalid refresh token")

func (s *Service) startSession(ctx context.Context, user userdb.User) (string, time.Time, error) {
	token, hash := newRefreshToken()
	family, expiry := uuid.New(), time.Now().Add(refreshLifetime)
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := userdb.New(tx)
		if err := q.CreateRefreshFamily(ctx, userdb.CreateRefreshFamilyParams{ID: family, UserID: user.ID, ExpiresAt: expiry}); err != nil {
			return err
		}
		if _, err := q.CreateRefreshToken(ctx, userdb.CreateRefreshTokenParams{
			UserID: user.ID, TokenHash: hash, FamilyID: family, ExpiresAt: expiry,
		}); err != nil {
			return err
		}
		return q.UpdateLastLogin(ctx, user.ID)
	})
	return token, expiry, err
}

// Lock the family before rereading the token. Every rotation and revocation
// takes this same lock so concurrent descendants cannot escape reuse detection.
func lockRefresh(ctx context.Context, q *userdb.Queries, hash string) (userdb.RefreshToken, userdb.RefreshTokenFamily, error) {
	initial, err := q.GetRefreshToken(ctx, hash)
	if err != nil {
		return userdb.RefreshToken{}, userdb.RefreshTokenFamily{}, err
	}
	family, err := q.LockRefreshFamily(ctx, initial.FamilyID)
	if err != nil {
		return userdb.RefreshToken{}, family, err
	}
	token, err := q.GetRefreshToken(ctx, hash)
	return token, family, err
}

func revokeFamily(ctx context.Context, q *userdb.Queries, id uuid.UUID) error {
	if err := q.RevokeRefreshFamily(ctx, id); err != nil {
		return err
	}
	return q.RevokeFamilyTokens(ctx, id)
}

func (s *Service) rotate(ctx context.Context, raw string) (userdb.User, string, time.Time, error) {
	var user userdb.User
	var replacement string
	var expiry time.Time
	var reused bool
	if !validRefreshToken(raw) {
		return user, "", expiry, errInvalidRefresh
	}
	err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		q := userdb.New(tx)
		old, family, err := lockRefresh(ctx, q, refreshHash(raw))
		if err != nil {
			return err
		}
		if family.RevokedAt != nil || !time.Now().Before(family.ExpiresAt) {
			return errInvalidRefresh
		}
		if old.ReplacedBy != nil {
			reused = true
			return revokeFamily(ctx, q, family.ID)
		}
		if old.RevokedAt != nil || !time.Now().Before(old.ExpiresAt) {
			return errInvalidRefresh
		}
		user, err = q.GetUserByID(ctx, old.UserID)
		if err != nil {
			return err
		}
		if user.Status != "active" {
			return errInvalidRefresh
		}
		raw, hash := newRefreshToken()
		fresh, err := q.CreateRefreshToken(ctx, userdb.CreateRefreshTokenParams{
			UserID: user.ID, TokenHash: hash, FamilyID: family.ID, ExpiresAt: family.ExpiresAt,
		})
		if err != nil {
			return err
		}
		replacement, expiry = raw, family.ExpiresAt
		return q.ReplaceRefreshToken(ctx, userdb.ReplaceRefreshTokenParams{ID: old.ID, ReplacedBy: &fresh.ID})
	})
	if err == nil && reused {
		s.logger.WarnContext(ctx, "refresh token reuse detected; family revoked")
		err = errInvalidRefresh
	}
	if errors.Is(err, pgx.ErrNoRows) {
		err = errInvalidRefresh
	}
	return user, replacement, expiry, err
}

func (s *Service) Refresh(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	token, explicit, ok := readRefresh(w, r)
	if !ok {
		return
	}
	user, replacement, expiry, err := s.rotate(r.Context(), token)
	if errors.Is(err, errInvalidRefresh) {
		apiError(w, http.StatusUnauthorized, "Sign in to continue.")
		return
	}
	if err != nil {
		s.unavailable(w, r, "refresh rotation failed", err)
		return
	}
	s.writeSession(w, user, replacement, expiry, explicit)
}

func (s *Service) Logout(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	token, explicit, ok := readRefresh(w, r)
	if !ok {
		return
	}
	if validRefreshToken(token) {
		ctx := r.Context()
		err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
			q := userdb.New(tx)
			_, family, err := lockRefresh(ctx, q, refreshHash(token))
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			return revokeFamily(ctx, q, family.ID)
		})
		if err != nil {
			s.unavailable(w, r, "session revocation failed", err)
			return
		}
	}
	if !explicit {
		s.setCookie(w, sessionCookie, "/", "", -1)
		s.setCookie(w, refreshCookie, "/api/session", "", -1)
	}
	w.WriteHeader(http.StatusNoContent)
}

func readRefresh(w http.ResponseWriter, r *http.Request) (token string, explicit, ok bool) {
	if r.Body != http.NoBody && r.ContentLength != 0 {
		var input RefreshRequest
		if !decodeJSON(w, r, &input) {
			return "", true, false
		}
		return input.RefreshToken, true, true
	}
	if !checkBrowserHeader(w, r) {
		return "", false, false
	}
	cookie, err := r.Cookie(refreshCookie)
	if err != nil {
		return "", false, true
	}
	return cookie.Value, false, true
}

func (s *Service) writeSession(w http.ResponseWriter, user userdb.User, refresh string, expiry time.Time, explicit bool) {
	access := s.signer.issue(user.ID, user.Roles, time.Now())
	expiresIn := int(accessLifetime.Seconds())
	response := Session{Id: user.ID.String(), Email: user.Email, Roles: user.Roles, ExpiresIn: expiresIn}
	if explicit {
		tokenType := "Bearer"
		response.AccessToken, response.RefreshToken, response.TokenType = &access, &refresh, &tokenType
	} else {
		s.setCookie(w, sessionCookie, "/", access, expiresIn)
		s.setCookie(w, refreshCookie, "/api/session", refresh, max(1, int(time.Until(expiry).Seconds())))
	}
	jsonResponse(w, http.StatusOK, response)
}

func (s *Service) setCookie(w http.ResponseWriter, name, path, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: name, Path: path, Value: value, MaxAge: maxAge, HttpOnly: true,
		Secure: s.config.SecureCookies, SameSite: http.SameSiteStrictMode})
}
