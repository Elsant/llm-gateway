package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
)

// maxBodyBytes caps a request body. A prompt is text; 1 MiB is plenty, and
// without a cap a client could make the server buffer any amount.
const maxBodyBytes = 1 << 20

// Error types of the API. Clients switch on these, not on messages.
const (
	errInvalidRequest   = "invalid_request"
	errUnauthorized     = "unauthorized"
	errClientClosed     = "client_closed" // request log only: the client hung up mid-stream
	errNotFound         = "not_found"
	errMethodNotAllowed = "method_not_allowed"
	errTooLarge         = "request_too_large"
	errRateLimited      = "rate_limited"
	errBudgetExceeded   = "budget_exceeded"
	errUpstream         = "upstream_error"
	errUpstreamTimeout  = "upstream_timeout"
	errInternal         = "internal_error"
)

// errorBody is the one shape every error response has:
//
//	{"error": {"type": "invalid_request", "message": "...", "fields": {"max_tokens": "must be positive"}}}
type errorBody struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Type    string            `json:"type"`
	Message string            `json:"message"`
	Fields  map[string]string `json:"fields,omitempty"` // validation errors, per JSON field
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil { // only for unsupported types: a programming error
		http.Error(w, `{"error":{"type":"internal_error","message":"encode response"}}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(append(body, '\n')) // the client went away; nothing to do
}

func writeError(w http.ResponseWriter, status int, typ, msg string) {
	writeJSON(w, status, errorBody{Error: errorDetail{Type: typ, Message: msg}})
}

// requestError is a client mistake found while decoding or validating; it
// becomes a 4xx response as is.
type requestError struct {
	status int
	typ    string
	msg    string
	fields map[string]string
}

func (e *requestError) Error() string { return e.msg }

func (e *requestError) write(w http.ResponseWriter) {
	writeJSON(w, e.status, errorBody{Error: errorDetail{Type: e.typ, Message: e.msg, Fields: e.fields}})
}

func badRequest(format string, args ...any) *requestError {
	return &requestError{status: http.StatusBadRequest, typ: errInvalidRequest, msg: fmt.Sprintf(format, args...)}
}

// decodeJSON reads exactly one JSON object from r's body into dst.
//
// Strict on purpose: an unknown field is an error (a typo like "max_token"
// would otherwise be silently ignored and the default used), and so is
// anything after the object. Decoder errors are rewritten into messages a
// client can act on; the raw ones mention Go types.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) *requestError {
	// Content-Type is required, not just checked when present: a browser
	// sends a cross-site POST without a CORS preflight only for "simple"
	// types (form, text/plain) or no type at all. Insisting on JSON makes
	// any cross-site request preflighted, and we answer no preflight.
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		return &requestError{status: http.StatusUnsupportedMediaType, typ: errInvalidRequest, msg: "Content-Type must be application/json"}
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()

	if err := dec.Decode(dst); err != nil {
		return decodeError(err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return badRequest("body must contain a single JSON object")
	}
	return nil
}

func decodeError(err error) *requestError {
	var (
		syntaxErr *json.SyntaxError
		typeErr   *json.UnmarshalTypeError
		maxErr    *http.MaxBytesError
	)
	switch {
	case errors.Is(err, io.EOF):
		return badRequest("body must not be empty")
	case errors.As(err, &syntaxErr):
		return badRequest("malformed JSON at byte %d", syntaxErr.Offset)
	case errors.Is(err, io.ErrUnexpectedEOF):
		return badRequest("malformed JSON: unexpected end of body")
	case errors.As(err, &typeErr):
		if typeErr.Field != "" {
			return badRequest("field %q must be %s, got %s", typeErr.Field, jsonType(typeErr.Type.Kind().String()), typeErr.Value)
		}
		return badRequest("body must be a JSON object, got %s", typeErr.Value)
	case strings.HasPrefix(err.Error(), "json: unknown field "):
		// encoding/json has no typed error for this one (golang/go#29035).
		return badRequest("unknown field %s", strings.TrimPrefix(err.Error(), "json: unknown field "))
	case errors.As(err, &maxErr):
		return &requestError{status: http.StatusRequestEntityTooLarge, typ: errTooLarge, msg: fmt.Sprintf("body must not exceed %d bytes", maxErr.Limit)}
	default:
		return badRequest("read body: %v", err)
	}
}

// jsonType names a Go kind the way a JSON client thinks of it.
func jsonType(kind string) string {
	switch kind {
	case "string":
		return "a string"
	case "bool":
		return "a boolean"
	case "slice", "array":
		return "an array"
	case "struct", "map":
		return "an object"
	default:
		return "a number"
	}
}
