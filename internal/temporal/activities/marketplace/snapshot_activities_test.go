package marketplace

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/usagerecord"
	"github.com/flexprice/flexprice/internal/logger"
	temporalModels "github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSnapshotSubscription_SkipsCancelled(t *testing.T) {
	const customerID = "cust_snapshot"
	periodStart := time.Date(2026, 12, 15, 6, 0, 0, 0, time.UTC)
	input := temporalModels.MarketplaceUsageSnapshotActivityInput{PeriodStart: periodStart, PeriodEnd: periodStart.Add(6 * time.Hour)}

	tests := []struct {
		name          string
		status        types.SubscriptionStatus
		wantProcessed bool
	}{
		// The active row has its window already written, so it is counted without computing usage.
		{name: "active subscription is snapshotted", status: types.SubscriptionStatusActive, wantProcessed: true},
		{name: "cancelled subscription is skipped", status: types.SubscriptionStatusCancelled, wantProcessed: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_snapshot"), "env_snapshot")
			subscriptionID := "sub_snapshot_" + string(tt.status)
			subscriptionStore := testutil.NewInMemorySubscriptionStore()
			require.NoError(t, subscriptionStore.Create(ctx, &subscription.Subscription{
				ID:                 subscriptionID,
				CustomerID:         customerID,
				SubscriptionStatus: tt.status,
				EnvironmentID:      types.GetEnvironmentID(ctx),
				BaseModel:          types.GetDefaultBaseModel(ctx),
			}))
			usageRecordStore := testutil.NewInMemoryUsageRecordStore()
			require.NoError(t, usageRecordStore.Create(ctx, &usagerecord.UsageRecord{
				ID:             "rec_" + subscriptionID,
				SubscriptionID: subscriptionID,
				PeriodStart:    input.PeriodStart,
				PeriodEnd:      input.PeriodEnd,
				EnvironmentID:  types.GetEnvironmentID(ctx),
				BaseModel:      types.GetDefaultBaseModel(ctx),
			}))
			activities := &SnapshotActivities{
				subscriptionRepo: subscriptionStore,
				usageRecordRepo:  usageRecordStore,
				logger:           logger.NewNoopLogger(),
			}
			run := &snapshotRun{result: &temporalModels.MarketplaceUsageSnapshotWorkflowResult{}, seen: map[string]bool{}}

			activities.snapshotSubscription(ctx, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), subscriptionID,
				map[string]bool{customerID: true}, input, run)

			if !tt.wantProcessed {
				assert.Zero(t, run.result.Total)
				return
			}
			assert.Equal(t, 1, run.result.Total)
			assert.Equal(t, 1, run.result.Succeeded)
		})
	}
}
