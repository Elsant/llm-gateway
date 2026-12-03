// Package registry builds a gateway.Provider from provider names, the way
// both binaries take them on the command line (-provider anthropic,echo).
//
// It is the one place that knows every provider package, so the CLI and the
// HTTP server don't each carry their own copy of the switch.
package registry

import (
	"errors"
	"fmt"
	"time"

	"github.com/elsant/llm-gateway/internal/gateway"
	"github.com/elsant/llm-gateway/internal/hedge"
	"github.com/elsant/llm-gateway/internal/provider/anthropic"
	"github.com/elsant/llm-gateway/internal/provider/echo"
)

// EnvAnthropicAPIKey is the environment variable holding the Anthropic key.
const EnvAnthropicAPIKey = "ANTHROPIC_API_KEY"

// ErrNoAPIKey is returned when the anthropic provider is requested without
// an API key.
var ErrNoAPIKey = errors.New(EnvAnthropicAPIKey + " is not set")

// Options carries what individual providers need.
type Options struct {
	AnthropicAPIKey string
	// HedgeDelay is how long each provider of a list gets before the next
	// one is started (see hedge.Provider.Delay).
	HedgeDelay time.Duration
}

// New returns the provider itself for one name and a hedge across them, in
// order, for several.
func New(names []string, opts Options) (gateway.Provider, error) {
	providers := make([]gateway.Provider, 0, len(names))
	for _, name := range names {
		p, err := newNamed(name, opts)
		if err != nil {
			return nil, err
		}
		providers = append(providers, p)
	}
	switch len(providers) {
	case 0:
		return nil, errors.New("no -provider given")
	case 1:
		return providers[0], nil
	default:
		return &hedge.Provider{Providers: providers, Delay: opts.HedgeDelay}, nil
	}
}

func newNamed(name string, opts Options) (gateway.Provider, error) {
	switch name {
	case "anthropic":
		if opts.AnthropicAPIKey == "" {
			return nil, ErrNoAPIKey
		}
		return anthropic.New(opts.AnthropicAPIKey), nil
	case "echo":
		return echo.Provider{}, nil
	default:
		return nil, fmt.Errorf("unknown -provider %q (want anthropic or echo)", name)
	}
}
