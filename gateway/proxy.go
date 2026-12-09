package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rs/cors"
	"github.com/sojinkshibu/go-backend/payments/servicetoken"
)

const correlationHeader = "X-Correlation-ID"
const userIDHeader = "X-User-ID"
const rolesHeader = "X-User-Roles"

type correlationKey struct{}
type principalKey struct{}
type serviceTokenKey struct{}

var correlationPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,63}$`)

func newGateway(cfg config, keys *jwksCache, serviceSigner *servicetoken.Signer, transport http.RoundTripper, logger *slog.Logger) http.Handler {
	router := http.NewServeMux()
	router.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, "status", "ok")
	})
	router.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if keys.fresh() == nil {
			writeJSON(w, http.StatusServiceUnavailable, "status", "verification keys unavailable")
			return
		}
		writeJSON(w, http.StatusOK, "status", "ready")
	})

	limits := &requestLimits{buckets: make(map[string]bucket)}
	proxies := make(map[string]http.Handler, len(cfg.Upstreams))
	for name, raw := range cfg.Upstreams {
		target, _ := url.Parse(raw) // Validated while loading the configuration.
		proxies[name] = newProxy(target, transport, logger)
	}
	for _, route := range cfg.Routes {
		proxy := proxies[route.Upstream]
		pattern := route.Path
		if pattern == "/" {
			pattern = "/{$}"
		}
		router.HandleFunc(route.Method+" "+pattern, func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			if route.Auth == "required" {
				token := requestToken(r)
				user, err := keys.verify(token)
				if errors.Is(err, errKeysUnavailable) {
					writeJSON(w, http.StatusServiceUnavailable, "error", "Access token verification is temporarily unavailable.")
					return
				}
				if err != nil {
					w.Header().Set("WWW-Authenticate", "Bearer")
					writeJSON(w, http.StatusUnauthorized, "error", "A valid access token is required.")
					return
				}
				if seconds := limits.allow("user:"+user.userID.String(), cfg.Rate.UserRate, cfg.Rate.UserBurst, time.Now()); seconds > 0 {
					tooManyRequests(w, seconds)
					return
				}
				ctx = context.WithValue(ctx, principalKey{}, user)
				if route.PaymentServiceToken {
					if serviceSigner == nil {
						writeJSON(w, http.StatusServiceUnavailable, "error", "Payment service authentication is not configured.")
						return
					}
					token, err := serviceSigner.Issue(user.userID, r.Method, r.URL.Path, time.Now())
					if err != nil {
						writeJSON(w, http.StatusServiceUnavailable, "error", "Could not authorize the payment request.")
						return
					}
					ctx = context.WithValue(ctx, serviceTokenKey{}, token)
				}
			}
			if !limitBody(w, r, cfg.MaxBodyBytes) {
				return
			}
			ctx, cancel := context.WithTimeout(ctx, cfg.UpstreamTimeout.Duration)
			defer cancel()
			proxy.ServeHTTP(w, r.WithContext(ctx))
		})
	}

	limitIP := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		if seconds := limits.allow("ip:"+host, cfg.Rate.IPRate, cfg.Rate.IPBurst, time.Now()); seconds > 0 {
			tooManyRequests(w, seconds)
			return
		}
		router.ServeHTTP(w, r)
	})
	allowedOrigins := make(map[string]bool, len(cfg.CORSOrigins))
	for _, origin := range cfg.CORSOrigins {
		allowedOrigins[origin] = true
	}
	withCORS := cors.New(cors.Options{
		AllowOriginFunc:  func(origin string) bool { return allowedOrigins[origin] },
		AllowedMethods:   []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions},
		AllowedHeaders:   []string{"Authorization", "Content-Type", correlationHeader, "X-Wallet-Request", "Idempotency-Key"},
		ExposedHeaders:   []string{correlationHeader, "Retry-After", "Location"},
		AllowCredentials: true,
	}).Handler(limitIP)
	return correlate(withCORS)
}

func requestToken(r *http.Request) string {
	if values := r.Header.Values("Authorization"); len(values) > 0 {
		if len(values) != 1 {
			return ""
		}
		scheme, value, ok := strings.Cut(values[0], " ")
		if ok && strings.EqualFold(scheme, "Bearer") {
			return value
		}
		return ""
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get("X-Wallet-Request") != "1" {
		return ""
	}
	if cookie, err := r.Cookie("wallet_session"); err == nil {
		return cookie.Value
	}
	return ""
}

func correlate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var id string
		if values := r.Header.Values(correlationHeader); len(values) == 1 && correlationPattern.MatchString(values[0]) {
			id = values[0]
		} else {
			id = uuid.NewString()
		}
		w.Header().Set(correlationHeader, id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), correlationKey{}, id)))
	})
}

func newProxy(target *url.URL, transport http.RoundTripper, logger *slog.Logger) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(request *httputil.ProxyRequest) {
			request.SetURL(target)
			stripIdentityHeaders(request.Out.Header)
			request.Out.Trailer = nil
			request.SetXForwarded()
			id, _ := request.In.Context().Value(correlationKey{}).(string)
			request.Out.Header.Set(correlationHeader, id)
			if user, ok := request.In.Context().Value(principalKey{}).(principal); ok {
				request.Out.Header.Set(userIDHeader, user.userID.String())
				request.Out.Header.Set(rolesHeader, strings.Join(user.roles, ","))
			}
			if token, ok := request.In.Context().Value(serviceTokenKey{}).(string); ok {
				request.Out.Header.Set("Authorization", "Bearer "+token)
				request.Out.Header.Del("Cookie")
			}
		},
		ModifyResponse: func(response *http.Response) error {
			response.Header.Del(correlationHeader)
			for name := range response.Header {
				if strings.HasPrefix(strings.ToLower(name), "access-control-") {
					delete(response.Header, name)
				}
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			id, _ := r.Context().Value(correlationKey{}).(string)
			var networkErr net.Error
			if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &networkErr) && networkErr.Timeout()) {
				logger.Warn("upstream request timed out", "correlation_id", id)
				writeJSON(w, http.StatusGatewayTimeout, "error", "Upstream request timed out.")
				return
			}
			logger.Warn("upstream request failed", "correlation_id", id)
			writeJSON(w, http.StatusBadGateway, "error", "Upstream service is unavailable.")
		},
	}
}

func stripIdentityHeaders(headers http.Header) {
	for name := range headers {
		switch lower := strings.ToLower(name); {
		case strings.HasPrefix(lower, "x-user-"), strings.HasPrefix(lower, "x-auth-"), strings.HasPrefix(lower, "x-authenticated-"),
			strings.HasPrefix(lower, "x-identity-"), strings.HasPrefix(lower, "x-forwarded-"), strings.HasPrefix(lower, "x-remote-"),
			lower == "x-user", lower == "x-role", lower == "x-roles", lower == "remote-user", lower == "forwarded":
			delete(headers, name)
		}
	}
}

func limitBody(w http.ResponseWriter, r *http.Request, maxBytes int64) bool {
	if r.ContentLength > maxBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, "error", "Request body is too large.")
		return false
	}
	if r.Body == nil || r.Body == http.NoBody {
		return true
	}
	bounded := http.MaxBytesReader(w, r.Body, maxBytes)
	body, err := io.ReadAll(bounded)
	bounded.Close()
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		writeJSON(w, http.StatusRequestEntityTooLarge, "error", "Request body is too large.")
		return false
	case err != nil:
		writeJSON(w, http.StatusBadRequest, "error", "Could not read request body.")
		return false
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	r.TransferEncoding = nil
	return true
}

func tooManyRequests(w http.ResponseWriter, retryAfter int64) {
	w.Header().Set("Retry-After", strconv.FormatInt(retryAfter, 10))
	writeJSON(w, http.StatusTooManyRequests, "error", "Too many requests.")
}

func writeJSON(w http.ResponseWriter, status int, key, value string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{key: value})
}
