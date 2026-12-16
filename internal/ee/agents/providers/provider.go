// Package providers picks the AI provider every AI caller talks to.
package providers

import (
	"context"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/ee/agents/providers/chat"
	"github.com/flexprice/flexprice/internal/ee/agents/providers/openai"
	"github.com/flexprice/flexprice/internal/ee/agents/providers/openrouter"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// Client is a chat completions provider.
type Client interface {
	Complete(ctx context.Context, req *chat.Request) (*chat.Response, error)
	DefaultModel() string
	IsConfigured() bool
}

// NewClient returns the client of the configured AI provider: OpenRouter unless ai.provider says openai. It is the
// one place the provider is chosen, so the setting switches every AI caller. An unknown provider stops startup.
func NewClient(cfg *config.Configuration, logger *logger.Logger) (Client, error) {
	provider := types.AIProviderOpenRouter
	if cfg != nil {
		provider = lo.CoalesceOrEmpty(cfg.AI.Provider, provider)
	}
	if err := provider.Validate(); err != nil {
		return nil, err
	}
	if provider == types.AIProviderOpenAI {
		return openai.NewClient(cfg, logger), nil
	}
	return openrouter.NewClient(cfg, logger), nil
}
