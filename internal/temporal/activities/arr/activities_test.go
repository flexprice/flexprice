package arr

import (
	"context"
	"errors"
	"testing"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/logger"
	pubsubRouter "github.com/flexprice/flexprice/internal/pubsub/router"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/testsuite"
)

type stubARRService struct {
	called []string
	failOn map[string]error
}

func (s *stubARRService) ComputeSubscription(_ context.Context, subscriptionID string) error {
	s.called = append(s.called, subscriptionID)
	if err, ok := s.failOn[subscriptionID]; ok {
		return err
	}
	return nil
}

func (s *stubARRService) CalcVersion(_ context.Context) int { return 1 }
func (s *stubARRService) StartBackfill(_ context.Context, _ bool) (string, bool, error) {
	return "", false, nil
}
func (s *stubARRService) RegisterHandler(_ *pubsubRouter.Router, _ *config.Configuration) {}

func newTestLogger(t *testing.T) *logger.Logger {
	t.Helper()
	l, err := logger.NewLogger(config.GetDefaultConfig())
	require.NoError(t, err)
	return l
}

func seedSub(t *testing.T, store *testutil.InMemorySubscriptionStore, tenantID, envID, id, custID, planID string, status types.SubscriptionStatus, addonID string) {
	t.Helper()
	ctx := context.WithValue(context.Background(), types.CtxTenantID, tenantID)
	ctx = context.WithValue(ctx, types.CtxEnvironmentID, envID)

	sub := &subscription.Subscription{
		ID:                 id,
		CustomerID:         custID,
		PlanID:             planID,
		SubscriptionStatus: status,
		EnvironmentID:      envID,
		BaseModel: types.BaseModel{
			TenantID: tenantID,
			Status:   types.StatusPublished,
		},
	}

	var items []*subscription.SubscriptionLineItem
	if addonID != "" {
		items = []*subscription.SubscriptionLineItem{
			{
				ID:             "sli_" + id,
				SubscriptionID: id,
				EntityType:     types.SubscriptionLineItemEntityTypeAddon,
				EntityID:       addonID,
				EnvironmentID:  envID,
				BaseModel: types.BaseModel{
					TenantID: tenantID,
					Status:   types.StatusPublished,
				},
			},
		}
	}
	require.NoError(t, store.CreateWithLineItems(ctx, sub, items))
}

func TestListARRSubscriptions_ScopesAndPagination(t *testing.T) {
	store := testutil.NewInMemorySubscriptionStore()
	seedSub(t, store, "t1", "e1", "sub_1", "cust_1", "plan_1", types.SubscriptionStatusActive, "addon_1")
	seedSub(t, store, "t1", "e1", "sub_2", "cust_1", "plan_1", types.SubscriptionStatusCancelled, "addon_1")
	seedSub(t, store, "t1", "e1", "sub_3", "cust_1", "plan_1", types.SubscriptionStatusDraft, "addon_1")
	seedSub(t, store, "t1", "e1", "sub_4", "cust_2", "plan_2", types.SubscriptionStatusPaused, "")
	seedSub(t, store, "t1", "e2", "sub_5", "cust_1", "plan_1", types.SubscriptionStatusActive, "addon_1")
	seedSub(t, store, "t2", "e1", "sub_6", "cust_1", "plan_1", types.SubscriptionStatusActive, "addon_1")

	acts := NewARRActivities(store, &stubARRService{}, newTestLogger(t))

	tests := []struct {
		name    string
		scope   types.ARRComputeScope
		scopeID string
		wantIDs []string
	}{
		{name: "customer excludes draft, keeps cancelled", scope: types.ARRComputeScopeCustomer, scopeID: "cust_1", wantIDs: []string{"sub_1", "sub_2"}},
		{name: "plan excludes draft and cancelled", scope: types.ARRComputeScopePlan, scopeID: "plan_1", wantIDs: []string{"sub_1"}},
		{name: "addon excludes draft and cancelled", scope: types.ARRComputeScopeAddon, scopeID: "addon_1", wantIDs: []string{"sub_1"}},
		{name: "environment excludes draft, keeps cancelled and paused, isolates tenant+env", scope: types.ARRComputeScopeEnvironment, wantIDs: []string{"sub_1", "sub_2", "sub_4"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res, err := acts.ListARRSubscriptions(context.Background(), models.ListARRSubscriptionsInput{
				TenantID:      "t1",
				EnvironmentID: "e1",
				Scope:         tc.scope,
				ScopeID:       tc.scopeID,
				Limit:         10,
			})
			require.NoError(t, err)
			require.Equal(t, tc.wantIDs, res.SubscriptionIDs)
			require.False(t, res.HasMore)
		})
	}

	t.Run("keyset pagination across two pages", func(t *testing.T) {
		p1, err := acts.ListARRSubscriptions(context.Background(), models.ListARRSubscriptionsInput{
			TenantID:      "t1",
			EnvironmentID: "e1",
			Scope:         types.ARRComputeScopeEnvironment,
			Limit:         2,
		})
		require.NoError(t, err)
		require.Equal(t, []string{"sub_1", "sub_2"}, p1.SubscriptionIDs)
		require.True(t, p1.HasMore)
		require.Equal(t, "sub_2", p1.NextCursor)

		p2, err := acts.ListARRSubscriptions(context.Background(), models.ListARRSubscriptionsInput{
			TenantID:      "t1",
			EnvironmentID: "e1",
			Scope:         types.ARRComputeScopeEnvironment,
			Cursor:        p1.NextCursor,
			Limit:         2,
		})
		require.NoError(t, err)
		require.Equal(t, []string{"sub_4"}, p2.SubscriptionIDs)
		require.False(t, p2.HasMore)
		require.Equal(t, "sub_4", p2.NextCursor)
	})
}

func TestComputeARRBatch_PartialFailureAndHeartbeatResume(t *testing.T) {
	t.Run("records per-sub error without failing batch", func(t *testing.T) {
		svc := &stubARRService{failOn: map[string]error{"sub_2": errors.New("boom")}}
		acts := NewARRActivities(testutil.NewInMemorySubscriptionStore(), svc, newTestLogger(t))

		var ts testsuite.WorkflowTestSuite
		env := ts.NewTestActivityEnvironment()
		env.RegisterActivity(acts.ComputeARRBatch)

		var heartbeats []string
		env.SetOnActivityHeartbeatListener(func(_ *activity.Info, details converter.EncodedValues) {
			var id string
			if err := details.Get(&id); err == nil {
				heartbeats = append(heartbeats, id)
			}
		})

		val, err := env.ExecuteActivity(acts.ComputeARRBatch, models.ComputeARRBatchInput{
			TenantID:        "t1",
			EnvironmentID:   "e1",
			SubscriptionIDs: []string{"sub_1", "sub_2", "sub_3"},
		})
		require.NoError(t, err)

		var res models.ComputeARRBatchResult
		require.NoError(t, val.Get(&res))
		require.Equal(t, 3, res.ProcessedCount)
		require.Equal(t, []string{"sub_2"}, res.FailedIDs)
		require.Equal(t, []string{"sub_1", "sub_2", "sub_3"}, svc.called)
		require.NotEmpty(t, heartbeats)
	})

	t.Run("resumes after last heartbeated ID on retry", func(t *testing.T) {
		svc := &stubARRService{}
		acts := NewARRActivities(testutil.NewInMemorySubscriptionStore(), svc, newTestLogger(t))

		var ts testsuite.WorkflowTestSuite
		env := ts.NewTestActivityEnvironment()
		env.RegisterActivity(acts.ComputeARRBatch)
		env.SetHeartbeatDetails("sub_2")

		val, err := env.ExecuteActivity(acts.ComputeARRBatch, models.ComputeARRBatchInput{
			TenantID:        "t1",
			EnvironmentID:   "e1",
			SubscriptionIDs: []string{"sub_1", "sub_2", "sub_3", "sub_4"},
		})
		require.NoError(t, err)

		var res models.ComputeARRBatchResult
		require.NoError(t, val.Get(&res))
		require.Equal(t, 4, res.ProcessedCount)
		require.Empty(t, res.FailedIDs)
		require.Equal(t, []string{"sub_3", "sub_4"}, svc.called)
	})
}
