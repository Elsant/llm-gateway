package pricing

import (
	"testing"

	"github.com/elsant/llm-gateway/internal/gateway"
)

func TestCost(t *testing.T) {
	tests := []struct {
		name   string
		model  string
		usage  gateway.Usage
		want   int64
		wantOK bool
	}{
		{"opus: 1M in + 1M out", "claude-opus-5-5", gateway.Usage{InputTokens: 1_000_000, OutputTokens: 1_000_000}, 24_000_000, true},
		{"opus: one output token is 20 micro-USD", "claude-opus-5-5", gateway.Usage{OutputTokens: 1}, 20, true},
		{"haiku: rounds up, never down", "claude-haiku-5-5", gateway.Usage{InputTokens: 1}, 1, true}, // 0.1 µ$
		{"haiku: 10 input tokens are exactly 1 micro-USD", "claude-haiku-5-5", gateway.Usage{InputTokens: 10}, 1, true},
		{"haiku: at the threshold, short rate", "claude-haiku-5-5", gateway.Usage{InputTokens: 100_000, OutputTokens: 1000}, 10_000 + 500, true},
		{"haiku: over it, long rate for the whole request", "claude-haiku-5-5", gateway.Usage{InputTokens: 100_001, OutputTokens: 1000}, 50_001 + 2_500, true},
		{"zero usage is free", "claude-fable-5-2", gateway.Usage{}, 0, true},
		{"echo is free", "echo", gateway.Usage{InputTokens: 100, OutputTokens: 100}, 0, true},
		{"unknown model", "gpt-5", gateway.Usage{InputTokens: 1}, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := Default.Cost(tt.model, tt.usage)
			if got != tt.want || ok != tt.wantOK {
				t.Errorf("Cost = (%d, %v), want (%d, %v)", got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

func TestKnown(t *testing.T) {
	if !Default.Known("claude-opus-5-5") || Default.Known("claude-opus-5-5-20260101") {
		t.Error("Known must match exact model IDs only")
	}
}
