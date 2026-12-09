package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/sojinkshibu/go-backend/payments/domain"
	"github.com/sojinkshibu/go-backend/payments/internal/transactions"
	"github.com/sojinkshibu/go-backend/payments/servicetoken"
)

type createRequest struct {
	AmountMinor int64  `json:"amount_minor"`
	Currency    string `json:"currency"`
	Description string `json:"description,omitempty"`
}

type updateRequest struct {
	Description *string `json:"description"`
}

type paymentResponse struct {
	ID          uuid.UUID `json:"id"`
	AmountMinor int64     `json:"amount_minor"`
	Currency    string    `json:"currency"`
	Status      string    `json:"status"`
	Description string    `json:"description"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

type historyResponse struct {
	Payments   []paymentResponse `json:"payments"`
	NextCursor string            `json:"next_cursor,omitempty"`
}

type server struct {
	payments *transactions.Service
	auth     *servicetoken.Verifier
	logger   *slog.Logger
}

func New(payments *transactions.Service, auth *servicetoken.Verifier, logger *slog.Logger) http.Handler {
	s := server{payments: payments, auth: auth, logger: logger}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, "application/json", map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", s.ready)
	mux.HandleFunc("POST /api/payments", s.protected(s.create))
	mux.HandleFunc("GET /api/payments", s.protected(s.history))
	mux.HandleFunc("GET /api/payments/{id}", s.protected(s.get))
	mux.HandleFunc("PATCH /api/payments/{id}", s.protected(s.update))
	mux.HandleFunc("DELETE /api/payments/{id}", s.protected(s.cancel))
	return mux
}

func (s server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.payments.Ready(ctx); err != nil {
		problem(w, r, http.StatusServiceUnavailable, "The payments service is not ready.")
		return
	}
	writeJSON(w, http.StatusOK, "application/json", map[string]string{"status": "ready"})
}

func (s server) protected(next func(http.ResponseWriter, *http.Request, uuid.UUID)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var raw string
		if values := r.Header.Values("Authorization"); len(values) == 1 {
			scheme, token, ok := strings.Cut(values[0], " ")
			if ok && strings.EqualFold(scheme, "Bearer") {
				raw = token
			}
		}
		owner, err := s.auth.Verify(raw, r.Method, r.URL.Path)
		if err != nil {
			w.Header().Set("WWW-Authenticate", "Bearer")
			problem(w, r, http.StatusUnauthorized, "A valid gateway service token is required.")
			return
		}
		next(w, r, owner)
	}
}

var idempotencyPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)

func (s server) create(w http.ResponseWriter, r *http.Request, owner uuid.UUID) {
	var input createRequest
	if !decode(w, r, &input) {
		return
	}
	money, err := domain.NewMoney(input.AmountMinor, input.Currency)
	if err != nil {
		problem(w, r, http.StatusBadRequest, err.Error())
		return
	}
	description, valid := cleanDescription(input.Description)
	if !valid {
		problem(w, r, http.StatusBadRequest, "Description must be at most 500 bytes and contain no NUL characters.")
		return
	}
	var key string
	if keys := r.Header.Values("Idempotency-Key"); len(keys) > 0 {
		if len(keys) != 1 || !idempotencyPattern.MatchString(keys[0]) {
			problem(w, r, http.StatusBadRequest, "Idempotency-Key must be a single identifier of 1 to 128 characters.")
			return
		}
		key = keys[0]
	}
	item, created, err := s.payments.Create(r.Context(), owner, money, description, key)
	if err != nil {
		s.paymentError(w, r, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	w.Header().Set("Location", "/api/payments/"+item.ID.String())
	writeJSON(w, status, "application/json", response(item))
}

func (s server) get(w http.ResponseWriter, r *http.Request, owner uuid.UUID) {
	id, valid := paymentID(w, r)
	if !valid {
		return
	}
	item, err := s.payments.Get(r.Context(), owner, id)
	if err != nil {
		s.paymentError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, "application/json", response(item))
}

func (s server) history(w http.ResponseWriter, r *http.Request, owner uuid.UUID) {
	query := r.URL.Query()
	limit := 20
	if query.Has("limit") {
		n, err := strconv.Atoi(query.Get("limit"))
		if err != nil || n < 1 || n > 100 {
			problem(w, r, http.StatusBadRequest, "Limit must be an integer from 1 through 100.")
			return
		}
		limit = n
	}
	var before *transactions.Cursor
	if query.Has("cursor") {
		var err error
		before, err = transactions.ParseCursor(query.Get("cursor"))
		if err != nil {
			problem(w, r, http.StatusBadRequest, "Cursor must be the next_cursor from a payment history response.")
			return
		}
	}
	items, next, err := s.payments.List(r.Context(), owner, before, limit)
	if err != nil {
		s.paymentError(w, r, err)
		return
	}
	result := historyResponse{Payments: make([]paymentResponse, len(items))}
	for i, item := range items {
		result.Payments[i] = response(item)
	}
	if next != nil {
		result.NextCursor = next.Encode()
	}
	writeJSON(w, http.StatusOK, "application/json", result)
}

func (s server) update(w http.ResponseWriter, r *http.Request, owner uuid.UUID) {
	id, valid := paymentID(w, r)
	if !valid {
		return
	}
	var input updateRequest
	if !decode(w, r, &input) {
		return
	}
	if input.Description == nil {
		problem(w, r, http.StatusBadRequest, "Description is required. Use an empty string to clear it.")
		return
	}
	description, valid := cleanDescription(*input.Description)
	if !valid {
		problem(w, r, http.StatusBadRequest, "Description must be at most 500 bytes and contain no NUL characters.")
		return
	}
	item, err := s.payments.UpdateDescription(r.Context(), owner, id, description)
	if err != nil {
		s.paymentError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, "application/json", response(item))
}

func (s server) cancel(w http.ResponseWriter, r *http.Request, owner uuid.UUID) {
	id, valid := paymentID(w, r)
	if !valid {
		return
	}
	if err := s.payments.Cancel(r.Context(), owner, id); err != nil {
		s.paymentError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s server) paymentError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, transactions.ErrNotFound):
		problem(w, r, http.StatusNotFound, "Payment not found.")
	case errors.Is(err, transactions.ErrState), errors.Is(err, transactions.ErrKeyConflict):
		problem(w, r, http.StatusConflict, err.Error())
	default:
		s.logger.ErrorContext(r.Context(), "payment database operation failed")
		problem(w, r, http.StatusServiceUnavailable, "Payments are temporarily unavailable.")
	}
}

func paymentID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil || id == uuid.Nil {
		problem(w, r, http.StatusBadRequest, "Payment ID must be a UUID.")
		return uuid.Nil, false
	}
	return id, true
}

func response(item domain.Payment) paymentResponse {
	return paymentResponse{ID: item.ID, AmountMinor: item.Money.Minor, Currency: string(item.Money.Currency),
		Status: string(item.Status), Description: item.Description, CreatedAt: item.CreatedAt, UpdatedAt: item.UpdatedAt}
}

func cleanDescription(text string) (string, bool) {
	return strings.TrimSpace(text), len(text) <= 500 && !strings.ContainsRune(text, 0)
}

func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		problem(w, r, http.StatusUnsupportedMediaType, "Send an application/json request body.")
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10))
	dec.DisallowUnknownFields()
	err = dec.Decode(dst)
	if err == nil {
		err = dec.Decode(new(any))
		if err == io.EOF {
			return true
		}
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		problem(w, r, http.StatusRequestEntityTooLarge, "Request body is too large.")
	} else {
		problem(w, r, http.StatusBadRequest, "Send one valid JSON object with the documented fields.")
	}
	return false
}

type problemDetails struct {
	Type     string `json:"type"`
	Title    string `json:"title"`
	Status   int    `json:"status"`
	Detail   string `json:"detail"`
	Instance string `json:"instance"`
}

func problem(w http.ResponseWriter, r *http.Request, status int, detail string) {
	writeJSON(w, status, "application/problem+json", problemDetails{
		Type: "about:blank", Title: http.StatusText(status), Status: status, Detail: detail, Instance: r.URL.EscapedPath(),
	})
}

func writeJSON(w http.ResponseWriter, status int, contentType string, value any) {
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
