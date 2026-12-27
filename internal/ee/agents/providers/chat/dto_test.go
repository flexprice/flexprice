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
