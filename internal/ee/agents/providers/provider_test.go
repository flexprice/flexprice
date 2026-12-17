package providers

import (
	"testing"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/ee/agents/providers/openai"
	"github.com/flexprice/flexprice/internal/ee/agents/providers/openrouter"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

// ai.provider picks the client every AI caller gets; OpenRouter is the default.
func TestNewClientPicksTheConfiguredProvider(t *testing.T) {
	cfg := func(provider types.AIProvider) *config.Configuration {
		return &config.Configuration{
			AI:         config.AIConfig{Provider: provider},
			OpenAI:     config.OpenAIConfig{APIKey: "sk-openai", Model: "gpt-4.1-mini"},
			OpenRouter: config.OpenRouterConfig{APIKey: "sk-or", Model: "google/gemini-2.5-pro"},
		}
	}
	tests := []struct {
		name      string
		cfg       *config.Configuration
		want      Client
		wantModel string
	}{
		{name: "openai", cfg: cfg(types.AIProviderOpenAI), want: &openai.Client{}, wantModel: "gpt-4.1-mini"},
		{name: "openrouter", cfg: cfg(types.AIProviderOpenRouter), want: &openrouter.Client{}, wantModel: "google/gemini-2.5-pro"},
		{name: "unset", cfg: cfg(""), want: &openrouter.Client{}, wantModel: "google/gemini-2.5-pro"},
		{name: "no configuration", cfg: nil, want: &openrouter.Client{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NewClient(tt.cfg, logger.NewNoopLogger())
			require.NoError(t, err)
			require.IsType(t, tt.want, got)
			require.Equal(t, tt.wantModel, got.DefaultModel())
		})
	}
}

// An unknown ai.provider stops startup instead of quietly falling back to OpenRouter.
func TestNewClientRefusesAnUnknownProvider(t *testing.T) {
	_, err := NewClient(&config.Configuration{AI: config.AIConfig{Provider: "opneai"}}, logger.NewNoopLogger())
	require.True(t, ierr.IsValidation(err), "%v", err)
}
