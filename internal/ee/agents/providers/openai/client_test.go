package openai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/ee/agents/providers/chat"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/httpclient"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/stretchr/testify/require"
)

func newTestClient(t *testing.T, cfg config.OpenAIConfig, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	cfg.BaseURL = srv.URL
	return newClient(cfg, httpclient.NewClientWithConfig(httpclient.ClientConfig{Timeout: 5 * time.Second}), logger.NewNoopLogger())
}

func toolRequest(model string) *chat.Request {
	return &chat.Request{
		Model:      model,
		Messages:   []chat.Message{{Role: chat.RoleUser, Content: []chat.ContentPart{{Type: chat.ContentTypeText, Text: "who paid?"}}}},
		Tools:      []chat.Tool{{Type: chat.ToolTypeFunction, Function: chat.ToolFunction{Name: "search_customers", Parameters: json.RawMessage(`{"type":"object"}`)}}},
		ToolChoice: &chat.ToolChoice{Mode: chat.ToolChoiceAuto},
	}
}

// A chat completion with tools goes to OpenAI under its own key, with the model named as OpenAI names it.
func TestCompleteWithToolCalls(t *testing.T) {
	for _, tt := range []struct{ model, wantModel string }{
		{model: "openai/gpt-4.1-mini", wantModel: "gpt-4.1-mini"},
		{model: "gpt-4.1-mini", wantModel: "gpt-4.1-mini"},
	} {
		t.Run(tt.model, func(t *testing.T) {
			var body map[string]any
			c := newTestClient(t, config.OpenAIConfig{APIKey: "sk-openai"}, func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "/chat/completions", r.URL.Path)
				require.Equal(t, "Bearer sk-openai", r.Header.Get("Authorization"))
				raw, _ := io.ReadAll(r.Body)
				require.NoError(t, json.Unmarshal(raw, &body))
				_, _ = w.Write([]byte(`{"id":"chatcmpl-1","model":"gpt-4.1-mini-2025-04-14","choices":[{"finish_reason":"tool_calls","message":{"content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"search_customers","arguments":"{\"query\":\"acme\"}"}}]}}],"usage":{"prompt_tokens":12,"completion_tokens":7}}`))
			})

			req := toolRequest(tt.model)
			resp, err := c.Complete(context.Background(), req)
			require.NoError(t, err)
			require.Equal(t, tt.model, req.Model, "the caller's request is left as it was")
			require.Equal(t, tt.wantModel, body["model"])
			require.NotContains(t, body, "provider")
			require.Len(t, body["tools"], 1)
			require.Equal(t, chat.ToolChoiceAuto, body["tool_choice"])
			require.Equal(t, chat.FinishReasonToolCalls, resp.FinishReason)
			require.Equal(t, []chat.ToolCall{{ID: "call_1", Type: chat.ToolTypeFunction, Function: chat.ToolCallFunction{Name: "search_customers", Arguments: `{"query":"acme"}`}}}, resp.ToolCalls)
			require.Equal(t, &chat.Usage{PromptTokens: 12, CompletionTokens: 7}, resp.Usage)
		})
	}
}

// OpenAI's failures land on the error kinds the callers' retry rules read: no credit and a refused key are not
// retried, a rate limit is.
func TestCompleteErrors(t *testing.T) {
	for _, tt := range []struct {
		name    string
		cfg     config.OpenAIConfig
		status  int
		body    string
		req     *chat.Request
		matches func(error) bool
	}{
		{name: "missing api key", req: toolRequest("gpt-4.1-mini"), matches: ierr.IsServiceUnavailable},
		{name: "missing model", cfg: config.OpenAIConfig{APIKey: "k"}, req: &chat.Request{}, matches: ierr.IsValidation},
		{name: "refused key", cfg: config.OpenAIConfig{APIKey: "k"}, status: http.StatusUnauthorized, body: `{"error":{"code":"invalid_api_key"}}`, req: toolRequest("gpt-4.1-mini"), matches: ierr.IsServiceUnavailable},
		{name: "no credit", cfg: config.OpenAIConfig{APIKey: "k"}, status: http.StatusTooManyRequests, body: `{"error":{"type":"insufficient_quota","code":"insufficient_quota"}}`, req: toolRequest("gpt-4.1-mini"), matches: ierr.IsServiceUnavailable},
		{name: "rate limited", cfg: config.OpenAIConfig{APIKey: "k"}, status: http.StatusTooManyRequests, body: `{"error":{"type":"requests","code":"rate_limit_exceeded"}}`, req: toolRequest("gpt-4.1-mini"), matches: ierr.IsTooManyRequests},
		{name: "unknown model", cfg: config.OpenAIConfig{APIKey: "k"}, status: http.StatusNotFound, body: `{"error":{"code":"model_not_found"}}`, req: toolRequest("gpt-4.1-mini"), matches: ierr.IsInvalidOperation},
		{name: "bad request", cfg: config.OpenAIConfig{APIKey: "k"}, status: http.StatusBadRequest, body: `{}`, req: toolRequest("gpt-4.1-mini"), matches: ierr.IsInvalidOperation},
		{name: "server error", cfg: config.OpenAIConfig{APIKey: "k"}, status: http.StatusInternalServerError, body: `{}`, req: toolRequest("gpt-4.1-mini"), matches: ierr.IsHTTPClient},
		{name: "refusal", cfg: config.OpenAIConfig{APIKey: "k"}, status: http.StatusOK, body: `{"choices":[{"message":{"refusal":"no"}}]}`, req: toolRequest("gpt-4.1-mini"), matches: ierr.IsInvalidOperation},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newTestClient(t, tt.cfg, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			})
			_, err := c.Complete(context.Background(), tt.req)
			require.Error(t, err)
			require.True(t, tt.matches(err), "unexpected error kind: %v", err)
		})
	}
}
