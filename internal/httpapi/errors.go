package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"

	"p3/internal/catalog"
	"p3/internal/checkout"
	"p3/internal/control"
	"p3/internal/postgres"
	"p3/internal/pricing"
	"p3/internal/quotes"
	"p3/internal/rules"
)

// APIError is a typed error response:
// {"error": {"code", "message", "details"}} (docs/api.md).
type APIError struct {
	Status  int    `json:"-"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Details any    `json:"details,omitempty"`
}

func (e *APIError) Error() string { return e.Code + ": " + e.Message }

func errInvalid(path, msg string) *APIError {
	e := &APIError{Status: http.StatusBadRequest, Code: "invalid_request", Message: msg}
	if path != "" {
		e.Details = map[string]string{"path": path}
	}
	return e
}

func errStatus(status int, code, msg string) *APIError {
	return &APIError{Status: status, Code: code, Message: msg}
}

// Shared typed errors.
var (
	ErrUnauthenticated  = errors.New("unauthenticated")
	ErrForbidden        = errors.New("forbidden")
	ErrCustomerMismatch = errors.New("customer_mismatch")
	ErrNotReady         = errors.New("not_ready")
	ErrBusy             = errors.New("retry_later: worker pool full")
)

// errorTable maps every error a service returns; Map reports false for an
// error not in it (a test sweep fails on that: no accidental 500).
var errorTable = []struct {
	err    error
	status int
	code   string
}{
	{ErrBadSignature, http.StatusUnauthorized, "bad_signature"},
	{ErrUnauthenticated, http.StatusUnauthorized, "unauthenticated"},
	{ErrForbidden, http.StatusForbidden, "forbidden"},
	{ErrCustomerMismatch, http.StatusForbidden, "customer_mismatch"},
	{checkout.ErrForbidden, http.StatusForbidden, "forbidden"},
	{quotes.ErrReservedScope, http.StatusForbidden, "forbidden"},
	{control.ErrFourEyes, http.StatusForbidden, "forbidden"},
	{checkout.ErrNotFound, http.StatusNotFound, "not_found"},
	{postgres.ErrNotFound, http.StatusNotFound, "not_found"},
	{checkout.ErrInvalidUnits, http.StatusBadRequest, "invalid_units"},
	{catalog.ErrUnknownSKU, http.StatusBadRequest, "unknown_sku"},
	{catalog.ErrNoPrice, http.StatusBadRequest, "unknown_sku"},
	{catalog.ErrInvalidLines, http.StatusBadRequest, "invalid_request"},
	{pricing.ErrCartTooLarge, http.StatusBadRequest, "cart_too_large"},
	{pricing.ErrInvalidInput, http.StatusBadRequest, "invalid_request"},
	{quotes.ErrBadStamp, http.StatusBadRequest, "invalid_request"},
	{checkout.ErrKeyReused, http.StatusUnprocessableEntity, "idempotency_key_reused"},
	{quotes.ErrIdempotency, http.StatusUnprocessableEntity, "idempotency_key_reused"},
	{control.ErrIdempotency, http.StatusUnprocessableEntity, "idempotency_key_reused"},
	{postgres.ErrOperationReused, http.StatusUnprocessableEntity, "idempotency_key_reused"},
	{postgres.ErrFingerprint, http.StatusUnprocessableEntity, "idempotency_key_reused"},
	{control.ErrNoSimulation, http.StatusUnprocessableEntity, "rule_validation_failed"},
	{control.ErrDraftKind, http.StatusBadRequest, "invalid_request"},
	{control.ErrEmpty, http.StatusUnprocessableEntity, "rule_validation_failed"},
	{postgres.ErrIncompletePair, http.StatusUnprocessableEntity, "rule_validation_failed"},
	{control.ErrStale, http.StatusConflict, "version_conflict"},
	{postgres.ErrStaleEpoch, http.StatusConflict, "version_conflict"},
	{control.ErrSimulationBusy, http.StatusTooManyRequests, "rate_limited"},
	{checkout.ErrRetryLater, http.StatusServiceUnavailable, "retry_later"},
	{postgres.ErrRetryLater, http.StatusServiceUnavailable, "retry_later"},
	{ErrBusy, http.StatusServiceUnavailable, "retry_later"},
	{ErrNotReady, http.StatusServiceUnavailable, "not_ready"},
	{postgres.ErrNoActive, http.StatusServiceUnavailable, "not_ready"},
	{quotes.ErrVersionUnavailable, http.StatusServiceUnavailable, "version_unavailable"},
	{quotes.ErrUnsupported, http.StatusServiceUnavailable, "replay_unsupported"},
	{pricing.ErrSemanticsVersion, http.StatusServiceUnavailable, "replay_unsupported"},
	{pricing.ErrSearchBudget, http.StatusServiceUnavailable, "search_budget_exceeded"},
	{context.DeadlineExceeded, http.StatusServiceUnavailable, "retry_later"},
}

// Map turns a service error into its typed response. ok is false for an
// unmapped error (served as 500 internal and logged).
func Map(err error) (e *APIError, ok bool) {
	var api *APIError
	if errors.As(err, &api) {
		return api, true
	}
	var rv *rules.ValidationError
	if errors.As(err, &rv) {
		return &APIError{Status: http.StatusUnprocessableEntity, Code: "rule_validation_failed", Message: "the rule set is invalid", Details: rv}, true
	}
	var cv *catalog.ValidationError
	if errors.As(err, &cv) {
		out := make([]rules.FieldError, len(cv.Errors))
		for i, f := range cv.Errors {
			out[i] = rules.FieldError{Path: f.Path, Reason: f.Reason}
		}
		return &APIError{Status: http.StatusUnprocessableEntity, Code: "rule_validation_failed", Message: "the catalog is invalid", Details: map[string]any{"errors": out}}, true
	}
	var pe *rules.ParseError
	if errors.As(err, &pe) {
		return &APIError{Status: http.StatusUnprocessableEntity, Code: "rule_validation_failed", Message: "the document is not valid JSON"}, true
	}
	var he *postgres.HistoryError
	if errors.As(err, &he) {
		out := make([]rules.FieldError, len(he.Violations))
		for i, v := range he.Violations {
			out[i] = rules.FieldError{Path: fmt.Sprintf("/rules/%d/id", v.Index), Reason: "retired: an ID can never be reused"}
			if v.Kind != "retired" {
				out[i] = rules.FieldError{Path: fmt.Sprintf("/rules/%d/limit_key", v.Index), Reason: "limit_key cannot change (was " + strconv.Quote(v.Previous) + ")"}
			}
		}
		return &APIError{Status: http.StatusUnprocessableEntity, Code: "rule_validation_failed", Message: "the rule set conflicts with promotion history", Details: map[string]any{"errors": out}}, true
	}
	for _, m := range errorTable {
		if errors.Is(err, m.err) {
			return &APIError{Status: m.status, Code: m.code, Message: publicMessage(m.code)}, true
		}
	}
	return &APIError{Status: http.StatusInternalServerError, Code: "internal", Message: "internal error"}, false
}

// publicMessage never carries the wrapped error text (SQL, IDs of other
// principals, internals).
func publicMessage(code string) string {
	switch code {
	case "not_found":
		return "not found"
	case "forbidden":
		return "not allowed for this caller"
	case "customer_mismatch":
		return "the quote belongs to another customer"
	case "retry_later":
		return "temporarily busy; retry with the same Idempotency-Key"
	case "idempotency_key_reused":
		return "the Idempotency-Key was used for a different request"
	}
	return code
}

// WriteError writes err as a typed error (the gateway uses it too).
func WriteError(w http.ResponseWriter, r *http.Request, err error) { writeError(w, r, err) }

// WriteRaw writes a JSON body with its status.
func WriteRaw(w http.ResponseWriter, status int, b []byte) { writeRaw(w, status, b) }

// WriteJSON encodes v with its status.
func WriteJSON(w http.ResponseWriter, status int, v any) { writeJSON(w, status, v) }

// errorCodeRecorder is implemented by response wrappers that track error codes
// and unmapped errors for observability.
type errorCodeRecorder interface {
	SetErrorCode(code string, unmapped bool)
}

// writeError writes err as a typed error; a client that went away gets
// nothing.
func writeError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, context.Canceled) && r.Context().Err() != nil {
		return
	}
	e, ok := Map(err)
	if !ok {
		slog.Error("unmapped error", "path", r.URL.Path, "err", err)
	}
	if rec, has := w.(errorCodeRecorder); has {
		rec.SetErrorCode(e.Code, !ok)
	}
	if e.Status == http.StatusTooManyRequests {
		w.Header().Set("Retry-After", "1")
	}
	writeJSON(w, e.Status, struct {
		Error *APIError `json:"error"`
	}{e})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		status, b = http.StatusInternalServerError, []byte(`{"error":{"code":"internal","message":"internal error"}}`)
	}
	writeRaw(w, status, b)
}

func writeRaw(w http.ResponseWriter, status int, b []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", itoa(len(b)))
	w.WriteHeader(status)
	w.Write(b) //nolint:errcheck // client gone
}

func itoa(n int) string { return strconv.Itoa(n) }
