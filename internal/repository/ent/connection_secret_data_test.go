package ent

import (
	"testing"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

func TestConvertConnectionMetadataToMapNylas(t *testing.T) {
	got := convertConnectionMetadataToMap(types.ConnectionMetadata{Nylas: &types.NylasConnectionMetadata{GrantID: "enc-grant"}}, types.SecretProviderNylas)
	require.Equal(t, map[string]interface{}{"grant_id": "enc-grant"}, got)
}
