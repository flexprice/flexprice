package chat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestToolChoice_JSON(t *testing.T) {
	tests := []struct {
		name   string
		choice ToolChoice
		want   string
	}{
		{name: "mode", choice: ToolChoice{Mode: ToolChoiceRequired}, want: `"required"`},
		{name: "forced function", choice: ToolChoice{Function: "submit"}, want: `{"function":{"name":"submit"},"type":"function"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, err := json.Marshal(tt.choice)
			require.NoError(t, err)
			require.JSONEq(t, tt.want, string(b))

			var back ToolChoice
			require.NoError(t, json.Unmarshal(b, &back))
			require.Equal(t, tt.choice, back)
		})
	}
}

func TestToolChoice_DecodingAModeClearsAForcedFunction(t *testing.T) {
	choice := ToolChoice{Function: "submit"}
	require.NoError(t, json.Unmarshal([]byte(`"none"`), &choice))
	require.Equal(t, ToolChoice{Mode: ToolChoiceNone}, choice)

	b, err := json.Marshal(choice)
	require.NoError(t, err)
	require.JSONEq(t, `"none"`, string(b))
}

func TestMessage_RoundTrip(t *testing.T) {
	messages := []Message{
		{Role: RoleSystem, Content: []ContentPart{{Type: ContentTypeText, Text: "match"}}},
		{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "call_1", Type: ToolTypeFunction, Function: ToolCallFunction{Name: "search", Arguments: `{"q":"acme"}`}}}},
		{Role: RoleTool, ToolCallID: "call_1", Content: []ContentPart{{Type: ContentTypeText, Text: `[{"id":"cust_1"}]`}}},
	}
	for _, m := range messages {
		b, err := json.Marshal(m)
		require.NoError(t, err)
		var back Message
		require.NoError(t, json.Unmarshal(b, &back))
		require.Equal(t, m, back)
	}
}
