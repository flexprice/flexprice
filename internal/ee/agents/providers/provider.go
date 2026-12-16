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
)

// Client is a chat completions provider.
type Client interface {
	Complete(ctx context.Context, req *chat.Request) (*chat.Response, error)
	DefaultModel() string
	IsConfigured() bool
}

// NewClient returns the client of the configured AI provider: OpenAI when ai.provider is openai, OpenRouter
// otherwise. It is the one place the provider is chosen, so the setting switches every AI caller.
func NewClient(cfg *config.Configuration, logger *logger.Logger) Client {
	if cfg != nil && cfg.AI.Provider == types.AIProviderOpenAI {
		return openai.NewClient(cfg, logger)
	}
	return openrouter.NewClient(cfg, logger)
}
