package registry

import (
	"errors"
	"strings"
	"testing"

	"github.com/elsant/llm-gateway/internal/hedge"
)

func TestNew(t *testing.T) {
	withKey := Options{AnthropicAPIKey: "sk-test"}
	tests := []struct {
		name      string
		names     []string
		opts      Options
		wantErr   string // empty = success
		wantHedge bool
	}{
		{"anthropic with key", []string{"anthropic"}, withKey, "", false},
		{"anthropic without key", []string{"anthropic"}, Options{}, "ANTHROPIC_API_KEY is not set", false},
		{"echo needs no key", []string{"echo"}, Options{}, "", false},
		{"unknown provider", []string{"openai"}, Options{}, `unknown -provider "openai"`, false},
		{"several providers are hedged", []string{"anthropic", "echo"}, withKey, "", true},
		{"one bad name fails the list", []string{"echo", "openai"}, Options{}, `unknown -provider "openai"`, false},
		{"no providers", nil, Options{}, "no -provider given", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := New(tt.names, tt.opts)
			if tt.wantErr == "" {
				if err != nil || p == nil {
					t.Fatalf("got (%v, %v), want a provider", p, err)
				}
				if _, isHedge := p.(*hedge.Provider); isHedge != tt.wantHedge {
					t.Errorf("provider = %T, want hedge: %v", p, tt.wantHedge)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestNew_NoKeyIsSentinel(t *testing.T) {
	if _, err := New([]string{"anthropic"}, Options{}); !errors.Is(err, ErrNoAPIKey) {
		t.Errorf("err = %v, want ErrNoAPIKey", err)
	}
}
