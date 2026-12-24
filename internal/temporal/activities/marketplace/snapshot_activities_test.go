package marketplace

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/entityintegrationmapping"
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
			run := &snapshotRun{result: &temporalModels.MarketplaceUsageSnapshotWorkflowResult{}}
			target := &snapshotTarget{
				policy: types.MarketplaceUsagePolicyStandard,
				connections: []*snapshotConnection{{
					conn:      &connection.Connection{BaseModel: types.GetDefaultBaseModel(ctx), EnvironmentID: types.GetEnvironmentID(ctx)},
					customers: map[string]bool{customerID: true},
				}},
			}
			activities.snapshotSubscription(ctx, subscriptionID, target, input, run)

			if !tt.wantProcessed {
				assert.Zero(t, run.result.Total)
				return
			}
			assert.Equal(t, 1, run.result.Total)
			assert.Equal(t, 1, run.result.Succeeded)
		})
	}
}

func TestSnapshotTargetAcrossConnections(t *testing.T) {
	for _, tc := range []struct {
		name, firstCustomer string
		conflict            bool
	}{
		{"same policy counted once", "cust_1", false},
		{"second connection maps customer", "other", false},
		{"mixed policies fail once", "cust_1", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWebhookFixture(t, types.SecretProviderAWSMarketplace, nil, nil, nil)
			f.conn.EnvironmentID = types.GetEnvironmentID(f.ctx)
			other := &connection.Connection{
				ID: "other", ProviderType: types.SecretProviderGCPMarketplace,
				EnvironmentID: f.conn.EnvironmentID, BaseModel: types.GetDefaultBaseModel(f.ctx),
			}
			if tc.conflict {
				f.conn.Metadata = map[string]any{"marketplace_config": map[string]any{"policy": types.MarketplaceUsagePolicyDaily}}
			}
			for kind, id := range map[types.IntegrationEntityType]string{
				types.IntegrationEntityTypeSubscription: "subs_1",
				types.IntegrationEntityTypeCustomer:     tc.firstCustomer,
			} {
				require.NoError(t, f.mappingStore.Create(f.ctx, &entityintegrationmapping.EntityIntegrationMapping{
					ID: "other_" + id, EntityID: id, EntityType: kind,
					ConnectionID: &other.ID, ProviderType: string(other.ProviderType), ProviderEntityID: "external_" + id,
					EnvironmentID: other.EnvironmentID, BaseModel: types.GetDefaultBaseModel(f.ctx),
				}))
			}
			store := testutil.NewInMemoryUsageRecordStore()
			end := time.Date(2026, 12, 15, 6, 0, 0, 0, time.UTC)
			input := temporalModels.MarketplaceUsageSnapshotActivityInput{PeriodStart: end.Add(-6 * time.Hour), PeriodEnd: end}
			require.NoError(t, store.Create(f.ctx, &usagerecord.UsageRecord{
				ID: "existing", SubscriptionID: "subs_1", BaseModel: types.GetDefaultBaseModel(f.ctx),
				PeriodStart: input.PeriodStart, PeriodEnd: end,
			}))
			a := &SnapshotActivities{
				subscriptionRepo: f.subStore, entityIntegrationMappingRepo: f.mappingStore,
				usageRecordRepo: store, logger: logger.NewNoopLogger(),
			}
			run := &snapshotRun{targets: make(map[string]*snapshotTarget), result: &temporalModels.MarketplaceUsageSnapshotWorkflowResult{}}
			a.collectTargets(f.ctx, other, run)
			a.collectTargets(f.ctx, f.conn, run)
			require.Len(t, run.targets, 1)
			target := run.targets["subs_1"]
			require.Len(t, target.connections, 2)
			require.Equal(t, tc.conflict, target.conflict)
			a.snapshotSubscription(f.ctx, "subs_1", target, input, run)
			require.EqualValues(t, 1, run.result.Total)
			if tc.conflict {
				require.EqualValues(t, 1, run.result.Failed)
				require.Zero(t, run.result.Succeeded)
			} else {
				require.Zero(t, run.result.Failed)
				require.EqualValues(t, 1, run.result.Succeeded)
			}
		})
	}
}
