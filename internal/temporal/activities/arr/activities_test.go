package arr

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	flexent "github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/api/dto"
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
	called    []string
	failOn    map[string]error
	resolveFn func(ctx context.Context, eventName types.WebhookEventName, payload json.RawMessage) (string, types.ARRComputeScope, string, error)
}

func (s *stubARRService) ComputeSubscription(_ context.Context, subscriptionID string) error {
	s.called = append(s.called, subscriptionID)
	if err, ok := s.failOn[subscriptionID]; ok {
		return err
	}
	return nil
}

func (s *stubARRService) CalcVersion(_ context.Context) (int, error) { return 1, nil }
func (s *stubARRService) StartBackfill(_ context.Context, _ bool) (string, bool, error) {
	return "", false, nil
}
func (s *stubARRService) StartReplay(_ context.Context, _ time.Time) (string, bool, error) {
	return "", false, nil
}
func (s *stubARRService) StartProductCompute(context.Context, string, string) error { return nil }

func (s *stubARRService) ListEnabledEnvironments(_ context.Context) ([]types.TenantEnvironment, error) {
	return nil, nil
}
func (s *stubARRService) RegisterHandler(_ *pubsubRouter.Router, _ *config.Configuration) {}
func (s *stubARRService) GetARRWaterfall(_ context.Context, _ *dto.ArrWaterfallRequest) (*dto.ArrWaterfallResponse, error) {
	return nil, nil
}
func (s *stubARRService) ResolveEventTarget(ctx context.Context, eventName types.WebhookEventName, payload json.RawMessage) (string, types.ARRComputeScope, string, error) {
	if s.resolveFn != nil {
		return s.resolveFn(ctx, eventName, payload)
	}
	return "", "", "", nil
}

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

	acts := NewARRActivities(store, testutil.NewInMemorySystemEventStore(), &stubARRService{}, newTestLogger(t))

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
		acts := NewARRActivities(testutil.NewInMemorySubscriptionStore(), testutil.NewInMemorySystemEventStore(), svc, newTestLogger(t))

		var ts testsuite.WorkflowTestSuite
		env := ts.NewTestActivityEnvironment()
		env.RegisterActivity(acts.ComputeARRBatch)

		var heartbeats []arrBatchHeartbeat
		env.SetOnActivityHeartbeatListener(func(_ *activity.Info, details converter.EncodedValues) {
			var hb arrBatchHeartbeat
			if err := details.Get(&hb); err == nil {
				heartbeats = append(heartbeats, hb)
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
		acts := NewARRActivities(testutil.NewInMemorySubscriptionStore(), testutil.NewInMemorySystemEventStore(), svc, newTestLogger(t))

		var ts testsuite.WorkflowTestSuite
		env := ts.NewTestActivityEnvironment()
		env.RegisterActivity(acts.ComputeARRBatch)
		env.SetHeartbeatDetails(arrBatchHeartbeat{LastID: "sub_2", FailedIDs: []string{"sub_1"}})

		val, err := env.ExecuteActivity(acts.ComputeARRBatch, models.ComputeARRBatchInput{
			TenantID:        "t1",
			EnvironmentID:   "e1",
			SubscriptionIDs: []string{"sub_1", "sub_2", "sub_3", "sub_4"},
		})
		require.NoError(t, err)

		var res models.ComputeARRBatchResult
		require.NoError(t, val.Get(&res))
		require.Equal(t, 4, res.ProcessedCount)
		require.Equal(t, []string{"sub_1"}, res.FailedIDs)
		require.Equal(t, []string{"sub_3", "sub_4"}, svc.called)
	})
}

func TestResolveARRReplayTargets(t *testing.T) {
	evStore := testutil.NewInMemorySystemEventStore()
	base := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)

	evStore.Seed(
		&flexent.SystemEvent{ID: "ev_1", TenantID: "t1", EnvironmentID: "e1", EventName: types.WebhookEventSubscriptionUpdated, CreatedAt: base, Payload: map[string]interface{}{"subscription_id": "sub_1"}},
		&flexent.SystemEvent{ID: "ev_2", TenantID: "t1", EnvironmentID: "e1", EventName: types.WebhookEventSubscriptionUpdated, CreatedAt: base.Add(time.Minute), Payload: map[string]interface{}{"subscription_id": "sub_1"}},
		&flexent.SystemEvent{ID: "ev_3", TenantID: "t1", EnvironmentID: "e1", EventName: types.WebhookEventPriceSyncCompleted, CreatedAt: base.Add(2 * time.Minute), Payload: map[string]interface{}{"entity_type": "plan", "entity_id": "plan_1"}},
		&flexent.SystemEvent{ID: "ev_4", TenantID: "t1", EnvironmentID: "e1", EventName: types.WebhookEventPriceSyncCompleted, CreatedAt: base.Add(3 * time.Minute), Payload: nil},
		&flexent.SystemEvent{ID: "ev_5", TenantID: "t1", EnvironmentID: "e1", EventName: types.WebhookEventPriceSyncCompleted, CreatedAt: base.Add(4 * time.Minute), Payload: map[string]interface{}{"entity_type": "plan", "entity_id": "plan_1"}},
		&flexent.SystemEvent{ID: "ev_6", TenantID: "t1", EnvironmentID: "e1", EventName: types.WebhookEventPriceProductChanged, CreatedAt: base.Add(5 * time.Minute), Payload: map[string]interface{}{"entity_type": "ADDON", "entity_id": "addon_1"}},
	)

	svc := &stubARRService{
		resolveFn: func(_ context.Context, eventName types.WebhookEventName, payload json.RawMessage) (string, types.ARRComputeScope, string, error) {
			var m map[string]string
			require.NoError(t, json.Unmarshal(payload, &m))
			if id := m["subscription_id"]; id != "" {
				return id, "", "", nil
			}
			switch m["entity_type"] {
			case "plan":
				return "", types.ARRComputeScopePlan, m["entity_id"], nil
			case "ADDON":
				return "", types.ARRComputeScopeAddon, m["entity_id"], nil
			}
			return "", "", "", nil
		},
	}

	acts := NewARRActivities(testutil.NewInMemorySubscriptionStore(), evStore, svc, newTestLogger(t))

	p1, err := acts.ResolveARRReplayTargets(context.Background(), models.ResolveARRReplayTargetsInput{
		TenantID:      "t1",
		EnvironmentID: "e1",
		WindowStart:   base,
		WindowEnd:     base.Add(time.Hour),
		Limit:         4,
	})
	require.NoError(t, err)
	require.Equal(t, []string{"sub_1"}, p1.SubscriptionIDs)
	require.Equal(t, []models.ARRReplayBulkTarget{{Scope: types.ARRComputeScopePlan, ScopeID: "plan_1"}}, p1.BulkTargets)
	require.True(t, p1.HasMore)
	require.Equal(t, "ev_4", p1.NextCursor)

	p2, err := acts.ResolveARRReplayTargets(context.Background(), models.ResolveARRReplayTargetsInput{
		TenantID:      "t1",
		EnvironmentID: "e1",
		WindowStart:   base,
		WindowEnd:     base.Add(time.Hour),
		AfterID:       p1.NextCursor,
		Limit:         4,
	})
	require.NoError(t, err)
	require.Empty(t, p2.SubscriptionIDs)
	require.Equal(t, []models.ARRReplayBulkTarget{
		{Scope: types.ARRComputeScopePlan, ScopeID: "plan_1"},
		{Scope: types.ARRComputeScopeAddon, ScopeID: "addon_1"},
	}, p2.BulkTargets)
	require.False(t, p2.HasMore)
	require.Equal(t, "ev_6", p2.NextCursor)
}
