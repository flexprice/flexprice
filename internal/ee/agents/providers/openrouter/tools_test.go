package openrouter

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/ee/agents/providers/chat"
	"github.com/stretchr/testify/require"
)

func toolRequest() *chat.Request {
	return &chat.Request{
		Model: "test/model",
		Messages: []chat.Message{
			{Role: chat.RoleSystem, Content: []chat.ContentPart{{Type: chat.ContentTypeText, Text: "match"}}},
			{Role: chat.RoleAssistant, ToolCalls: []chat.ToolCall{{ID: "call_1", Type: chat.ToolTypeFunction, Function: chat.ToolCallFunction{Name: "search", Arguments: `{"q":"acme"}`}}}},
			{Role: chat.RoleTool, ToolCallID: "call_1", Content: []chat.ContentPart{{Type: chat.ContentTypeText, Text: `[{"id":"cust_1"}]`}}},
		},
		Tools: []chat.Tool{{Type: chat.ToolTypeFunction, Function: chat.ToolFunction{
			Name: "search", Description: "Search", Parameters: json.RawMessage(`{"type":"object"}`),
		}}},
		ToolChoice: &chat.ToolChoice{Mode: chat.ToolChoiceAuto},
	}
}

func TestComplete_SendsToolsAndParsesToolCalls(t *testing.T) {
	var raw map[string]any
	c := newTestClient(t, config.OpenRouterConfig{APIKey: "sk-test"}, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		require.NoError(t, json.Unmarshal(body, &raw))
		_, _ = w.Write([]byte(`{"id":"gen-2","model":"test/model","choices":[{"finish_reason":"tool_calls","message":{"content":null,"tool_calls":[{"id":"call_2","type":"function","function":{"name":"get","arguments":"{\"id\":\"cust_1\"}"}}]}}]}`))
	})

	resp, err := c.Complete(context.Background(), toolRequest())
	require.NoError(t, err)
	require.Equal(t, chat.FinishReasonToolCalls, resp.FinishReason)
	require.Equal(t, []chat.ToolCall{{ID: "call_2", Type: chat.ToolTypeFunction, Function: chat.ToolCallFunction{Name: "get", Arguments: `{"id":"cust_1"}`}}}, resp.ToolCalls)

	require.Equal(t, "auto", raw["tool_choice"])
	tools := raw["tools"].([]any)
	require.Len(t, tools, 1)
	require.Equal(t, "search", tools[0].(map[string]any)["function"].(map[string]any)["name"])

	msgs := raw["messages"].([]any)
	system := msgs[0].(map[string]any)
	require.IsType(t, []any{}, system["content"])
	assistant := msgs[1].(map[string]any)
	require.Nil(t, assistant["content"])
	require.Len(t, assistant["tool_calls"].([]any), 1)
	tool := msgs[2].(map[string]any)
	require.Equal(t, `[{"id":"cust_1"}]`, tool["content"])
	require.Equal(t, "call_1", tool["tool_call_id"])
}
