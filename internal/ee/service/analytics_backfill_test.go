package service

import (
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

func TestAnalyticsBackfillRebuildUsesDailyRepository(t *testing.T) {
	ctx := usageRollupCtx()
	configs := &testutil.InMemoryRollupConfigStore{}
	_, err := NewAnalyticsRollupConfigService(configs).Create(ctx, []types.PropertyMapping{
		{Column: "property_1", EventProperty: "project"},
	})
	require.NoError(t, err)
	daily := &testutil.InMemoryAnalyticsRollupDailyStore{}
	activities := AnalyticsBackfillActivities{Params: ServiceParams{RollupConfigs: configs, AnalyticsRollupDailyRepo: daily}}
	config, err := activities.LoadAnalyticsBackfillConfig(ctx, models.AnalyticsBackfillConfig{
		TenantID: types.GetTenantID(ctx), EnvironmentID: types.GetEnvironmentID(ctx),
	})
	require.NoError(t, err)
	day := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, activities.RebuildDailyRollupPartition(ctx, config, day))
	require.Equal(t, []time.Time{day}, daily.PartitionDates)
}
