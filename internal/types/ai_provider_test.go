package types

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAIProviderValidate(t *testing.T) {
	tests := []struct {
		provider AIProvider
		wantErr  bool
	}{
		{provider: AIProviderOpenRouter},
		{provider: AIProviderOpenAI},
		{provider: "opneai", wantErr: true},
		{provider: "OpenAI", wantErr: true},
		{provider: "", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(string(tt.provider), func(t *testing.T) {
			require.Equal(t, tt.wantErr, tt.provider.Validate() != nil)
		})
	}
}
