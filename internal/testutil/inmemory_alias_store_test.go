package testutil

import (
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/alias"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

// The fake lists like the SQL: the requested status and sort, newest first by default; a repeat confirmation
// refreshes the audit fields.
func TestInMemoryAliasStore_ListAndKeep(t *testing.T) {
	ctx := SetupContext()
	s := NewInMemoryAliasStore()
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	create := func(id, customerID, value string, created time.Time) {
		a := &alias.Alias{ID: id, EntityID: customerID, EntityType: types.AliasEntityTypeCustomer, ValueNormalized: value,
			BaseModel: types.GetDefaultBaseModel(ctx)}
		a.CreatedAt, a.UpdatedAt, a.UpdatedBy = created, created, "user_"+id
		require.NoError(t, s.Create(ctx, a))
	}
	create("alias_old", "cust_a", "OLD", at)
	create("alias_new", "cust_b", "NEW", at.Add(time.Hour))
	ids := func(filter *types.AliasFilter) []string {
		rows, _, err := s.List(ctx, filter)
		require.NoError(t, err)
		out := []string{}
		for _, r := range rows {
			out = append(out, r.ID)
		}
		return out
	}
	require.Equal(t, []string{"alias_new", "alias_old"}, ids(nil))
	asc := types.NewDefaultAliasFilter()
	asc.QueryFilter.Order, asc.QueryFilter.Sort, asc.QueryFilter.Limit = lo.ToPtr("asc"), lo.ToPtr("created_at"), lo.ToPtr(1)
	require.Equal(t, []string{"alias_old"}, ids(asc))

	create("alias_again", "cust_a", "OLD", at.Add(2*time.Hour))
	kept, err := s.Get(ctx, "alias_old")
	require.NoError(t, err)
	require.Equal(t, at.Add(2*time.Hour), kept.UpdatedAt)
	require.Equal(t, "user_alias_again", kept.UpdatedBy)

	require.NoError(t, s.Delete(ctx, "alias_new"))
	deleted := types.NewDefaultAliasFilter()
	deleted.QueryFilter.Status = lo.ToPtr(types.StatusDeleted)
	require.Equal(t, []string{"alias_new"}, ids(deleted))
}
