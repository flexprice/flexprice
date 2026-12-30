package connection

import (
	"testing"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

func TestConvertMapToConnectionMetadataNylas(t *testing.T) {
	got := convertMapToConnectionMetadata(map[string]interface{}{"grant_id": "enc-grant"}, types.SecretProviderNylas)
	require.NotNil(t, got.Nylas, "a nylas connection must keep its grant, not fall back to generic data")
	require.Equal(t, "enc-grant", got.Nylas.GrantID)
	require.Nil(t, got.Generic)
}
