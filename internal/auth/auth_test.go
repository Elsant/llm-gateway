package auth

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNewKey(t *testing.T) {
	k := NewKey()
	if !strings.HasPrefix(k.Plain, Prefix) || len(k.Plain) != len(Prefix)+43 {
		t.Errorf("key %q: want %s + 43 base64url chars", k.Plain, Prefix)
	}
	if !strings.HasPrefix(k.Plain, k.Display) || len(k.Display) != 12 {
		t.Errorf("display %q is not the first 12 chars of the key", k.Display)
	}
	if !bytes.Equal(k.Hash, Hash(k.Plain)) || len(k.Hash) != 32 {
		t.Errorf("hash mismatch or wrong length %d", len(k.Hash))
	}
	if other := NewKey(); other.Plain == k.Plain {
		t.Error("two keys are equal")
	}
}

func TestFromRequest(t *testing.T) {
	valid := NewKey().Plain
	tests := []struct {
		name    string
		headers map[string]string
		wantOK  bool
	}{
		{"bearer", map[string]string{"Authorization": "Bearer " + valid}, true},
		{"bearer is case-insensitive", map[string]string{"Authorization": "bearer " + valid}, true},
		{"x-api-key", map[string]string{"X-Api-Key": valid}, true},
		{"none", nil, false},
		{"basic auth", map[string]string{"Authorization": "Basic " + valid}, false},
		{"provider key", map[string]string{"X-Api-Key": "sk-ant-" + strings.Repeat("x", 40)}, false},
		{"truncated", map[string]string{"Authorization": "Bearer " + valid[:20]}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/", nil)
			for k, v := range tt.headers {
				r.Header.Set(k, v)
			}
			got, ok := FromRequest(r)
			if ok != tt.wantOK || (ok && got != valid) {
				t.Errorf("FromRequest = (%q, %v), want ok=%v", got, ok, tt.wantOK)
			}
		})
	}
}
