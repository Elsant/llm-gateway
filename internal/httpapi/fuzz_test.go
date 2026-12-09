package httpapi

import (
	"net/http"
	"testing"

	"github.com/elsant/llm-gateway/internal/provider/echo"
)

// FuzzMessages throws arbitrary bodies at POST /v1/messages through the
// whole handler chain (auth, decode, validate, echo provider). Whatever
// the body, the answer is a 200 or a client error with the JSON error
// shape: never a 500, never a panic.
func FuzzMessages(f *testing.F) {
	for _, seed := range []string{
		validBody,
		streamBody,
		`{}`,
		`{"max_tokens": 1, "messages": [{"role": "assistant", "content": "x"}]}`,
		`{"max_tokens": 1e9, "messages": []}`,
		`{"max_tokens": 5, "messages": [{"role": "user", "content": "q"}]} {"again": true}`,
		`{"max_tokens": 5, "messages": [{"role": "user", "content": "\u0000"}], "unknown": 1}`,
		`[`,
		``,
	} {
		f.Add(seed)
	}
	s, _ := newTestServer(echo.Provider{})
	h := s.Handler()
	f.Fuzz(func(t *testing.T, body string) {
		rec := do(t, h, http.MethodPost, "/v1/messages", body)
		switch {
		case rec.Code == http.StatusOK:
		case rec.Code >= 400 && rec.Code < 500:
			if decodeErrorBody(t, rec).Type == "" {
				t.Errorf("%d without an error type: %s", rec.Code, rec.Body)
			}
		default:
			t.Errorf("body %q: status %d %s", body, rec.Code, rec.Body)
		}
	})
}
