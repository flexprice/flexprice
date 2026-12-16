package openrouter

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/flexprice/flexprice/internal/config"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

func openAIConfig(baseURL string) *config.Configuration {
	return &config.Configuration{
		AI:         config.AIConfig{Provider: types.AIProviderOpenAI},
		OpenAI:     config.OpenAIConfig{APIKey: "sk-openai", BaseURL: baseURL, Model: "gpt-4.1-mini"},
		OpenRouter: config.OpenRouterConfig{APIKey: "sk-or", Model: "google/gemini-2.5-pro", ZDR: true},
	}
}

// The configured provider decides which key, model and endpoint every AI call uses; OpenRouter is the default.
func TestNewClientPicksTheConfiguredProvider(t *testing.T) {
	cfg := openAIConfig("")
	openAI := NewClient(cfg, logger.NewNoopLogger())
	require.Equal(t, "gpt-4.1-mini", openAI.DefaultModel())
	require.True(t, openAI.IsConfigured())

	cfg.AI.Provider = ""
	require.Equal(t, "google/gemini-2.5-pro", NewClient(cfg, logger.NewNoopLogger()).DefaultModel())
	cfg.AI.Provider = types.AIProviderOpenRouter
	require.Equal(t, "google/gemini-2.5-pro", NewClient(cfg, logger.NewNoopLogger()).DefaultModel())

	cfg.AI.Provider, cfg.OpenAI.APIKey = types.AIProviderOpenAI, ""
	require.False(t, NewClient(cfg, logger.NewNoopLogger()).IsConfigured(), "OpenAI without its key is not configured")
}

// OpenAI gets the same chat completion with tools, under its own key and model name, and none of OpenRouter's
// routing options.
func TestOpenAICompleteWithToolCalls(t *testing.T) {
	for _, tt := range []struct{ model, wantModel string }{
		{model: "openai/gpt-4.1-mini", wantModel: "gpt-4.1-mini"},
		{model: "gpt-4.1-mini", wantModel: "gpt-4.1-mini"},
	} {
		t.Run(tt.model, func(t *testing.T) {
			var body map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "/chat/completions", r.URL.Path)
				require.Equal(t, "Bearer sk-openai", r.Header.Get("Authorization"))
				raw, _ := io.ReadAll(r.Body)
				require.NoError(t, json.Unmarshal(raw, &body))
				_, _ = w.Write([]byte(`{"id":"chatcmpl-1","model":"gpt-4.1-mini-2025-04-14","choices":[{"finish_reason":"tool_calls","message":{"content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"search_customers","arguments":"{\"query\":\"acme\"}"}}]}}],"usage":{"prompt_tokens":12,"completion_tokens":7}}`))
			}))
			t.Cleanup(srv.Close)

			resp, err := NewClient(openAIConfig(srv.URL), logger.NewNoopLogger()).Complete(context.Background(), &Request{
				Model:      tt.model,
				Messages:   []Message{{Role: RoleUser, Content: []ContentPart{{Type: ContentTypeText, Text: "who paid?"}}}},
				Tools:      []Tool{{Type: ToolTypeFunction, Function: ToolFunction{Name: "search_customers", Parameters: json.RawMessage(`{"type":"object"}`)}}},
				ToolChoice: &ToolChoice{Mode: ToolChoiceAuto},
			})
			require.NoError(t, err)
			require.Equal(t, tt.wantModel, body["model"])
			require.NotContains(t, body, "provider", "OpenRouter routing options are not sent to OpenAI")
			require.Len(t, body["tools"], 1)
			require.Equal(t, ToolChoiceAuto, body["tool_choice"])
			require.Equal(t, FinishReasonToolCalls, resp.FinishReason)
			require.Equal(t, []ToolCall{{ID: "call_1", Type: ToolTypeFunction, Function: ToolCallFunction{Name: "search_customers", Arguments: `{"query":"acme"}`}}}, resp.ToolCalls)
			require.Equal(t, &Usage{PromptTokens: 12, CompletionTokens: 7}, resp.Usage)
		})
	}
}

// OpenAI's failures land on the same error kinds as OpenRouter's, so the callers' retry rules hold: no credit and a
// refused key are not retried, a rate limit is.
func TestOpenAIErrors(t *testing.T) {
	for _, tt := range []struct {
		name    string
		status  int
		body    string
		matches func(error) bool
	}{
		{name: "refused key", status: http.StatusUnauthorized, body: `{"error":{"code":"invalid_api_key"}}`, matches: ierr.IsServiceUnavailable},
		{name: "no credit", status: http.StatusTooManyRequests, body: `{"error":{"type":"insufficient_quota","code":"insufficient_quota"}}`, matches: ierr.IsServiceUnavailable},
		{name: "rate limited", status: http.StatusTooManyRequests, body: `{"error":{"type":"requests","code":"rate_limit_exceeded"}}`, matches: ierr.IsTooManyRequests},
		{name: "unknown model", status: http.StatusNotFound, body: `{"error":{"code":"model_not_found"}}`, matches: ierr.IsInvalidOperation},
		{name: "server error", status: http.StatusInternalServerError, body: `{}`, matches: ierr.IsHTTPClient},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			t.Cleanup(srv.Close)
			_, err := NewClient(openAIConfig(srv.URL), logger.NewNoopLogger()).Complete(context.Background(), pdfRequest())
			require.Error(t, err)
			require.True(t, tt.matches(err), "unexpected error kind: %v", err)
		})
	}
}
