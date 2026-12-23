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

// The owner index refuses a duplicate under its old name too, until the migration that drops it runs.
func TestIsOwnerProviderConflict(t *testing.T) {
	tests := []struct {
		constraint string
		want       bool
	}{
		{constraint: "idx_connections_owner_provider", want: true},
		{constraint: "idx_connections_owner_provider_old", want: true},
		{constraint: connectionPrimaryKey},
	}
	for _, tt := range tests {
		require.Equal(t, tt.want, isOwnerProviderConflict(tt.constraint), tt.constraint)
	}
}
