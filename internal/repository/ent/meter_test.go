package ent

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/types"
)

func TestMeterCacheInvalidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		finish func(context.Context)
		cached bool
	}{
		{"commit clears both lookups", types.RunPostCommitHooks, false},
		{"rollback preserves both lookups", types.DiscardPostCommitHooks, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := types.WithPostCommitHooks(entitlementCacheTestContext())
			shared := newFakeRedisCache()
			repo := meterRepository{cache: shared}
			keys := []string{cache.GenerateKey(ctx, cache.PrefixMeter, "meter1"), cache.GenerateKey(ctx, cache.PrefixMeter, "event_name", "request")}
			for _, key := range keys {
				shared.Set(ctx, key, "old", 0)
			}
			other := cache.GenerateKey(types.SetEnvironmentID(ctx, "other"), cache.PrefixMeter, "event_name", "request")
			shared.Set(ctx, other, "other", 0)
			repo.invalidateCache(ctx, "meter1", "request")
			require.Len(t, shared.store, 3)
			tc.finish(ctx)
			for _, key := range keys {
				_, found := shared.Get(ctx, key)
				require.Equal(t, tc.cached, found)
			}
			require.Contains(t, shared.store, other)
		})
	}
}
