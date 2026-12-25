package ent

import (
	"testing"

	"github.com/stretchr/testify/require"
)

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
