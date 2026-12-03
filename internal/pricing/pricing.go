// Package pricing turns token usage into money.
//
// Amounts are int64 micro-USD (millionths of a dollar), the unit of
// requests.cost_micro_usd: integer arithmetic, exact sums, no float drift.
package pricing

import "github.com/elsant/llm-gateway/internal/gateway"

// Price is what one model costs, in micro-USD per million tokens, which is
// the same number as "USD per million tokens" times 10^6: $4/MTok is
// 4_000_000.
type Price struct {
	Input  int64
	Output int64
	// LongContext, when set, replaces Input/Output for the whole request
	// once its input exceeds LongContext.Threshold tokens (Claude Haiku 5.5
	// costs more for prompts over 100K tokens).
	LongContext *LongContextPrice
}

// LongContextPrice is the rate for requests with a long prompt.
type LongContextPrice struct {
	Threshold int // input tokens
	Input     int64
	Output    int64
}

// Table maps model IDs to prices. A model missing from the table is one
// the gateway does not serve: it could not bill it.
type Table map[string]Price

// Default holds Anthropic's first-party API rates, taken from the Claude
// API reference (cached 2026-11-03), plus the free echo provider. Update
// when prices change; the request log keeps what was charged at the time.
var Default = Table{
	"claude-fable-5-2":  {Input: 8_000_000, Output: 40_000_000},
	"claude-opus-5-5":   {Input: 4_000_000, Output: 20_000_000},
	"claude-sonnet-5-5": {Input: 2_000_000, Output: 10_000_000},
	"claude-haiku-5-5": {Input: 100_000, Output: 500_000,
		LongContext: &LongContextPrice{Threshold: 100_000, Input: 500_000, Output: 2_500_000}},
	"echo": {},
}

// Known reports whether model has a price.
func (t Table) Known(model string) bool {
	_, ok := t[model]
	return ok
}

// Cost returns the price of usage u on model in micro-USD, rounded up to a
// whole micro-dollar (never undercharge by rounding). ok is false for an
// unknown model; cost is then 0.
func (t Table) Cost(model string, u gateway.Usage) (cost int64, ok bool) {
	p, ok := t[model]
	if !ok {
		return 0, false
	}
	in, out := p.Input, p.Output
	if lc := p.LongContext; lc != nil && u.InputTokens > lc.Threshold {
		in, out = lc.Input, lc.Output
	}
	// tokens × (micro-USD per 10^6 tokens) / 10^6. Even 10^7 tokens at
	// $100/MTok is 10^15, far inside int64.
	total := int64(u.InputTokens)*in + int64(u.OutputTokens)*out
	return (total + 999_999) / 1_000_000, true
}
