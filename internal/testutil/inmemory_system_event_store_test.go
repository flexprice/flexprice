package testutil

import (
	"context"
	"testing"
	"time"

	flexent "github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

func TestInMemorySystemEventStore_ListByWindow(t *testing.T) {
	store := NewInMemorySystemEventStore()
	base := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)

	store.Seed(
		&flexent.SystemEvent{ID: "ev_01", TenantID: "t1", EnvironmentID: "e1", EventName: types.WebhookEventSubscriptionCreated, CreatedAt: base.Add(-time.Second)},
		&flexent.SystemEvent{ID: "ev_02", TenantID: "t1", EnvironmentID: "e1", EventName: types.WebhookEventSubscriptionCreated, CreatedAt: base},
		&flexent.SystemEvent{ID: "ev_03", TenantID: "t1", EnvironmentID: "e1", EventName: types.WebhookEventEventRejected, CreatedAt: base.Add(time.Minute)},
		&flexent.SystemEvent{ID: "ev_04", TenantID: "t1", EnvironmentID: "e1", EventName: types.WebhookEventPriceSyncCompleted, CreatedAt: base.Add(2 * time.Minute)},
		&flexent.SystemEvent{ID: "ev_05", TenantID: "t1", EnvironmentID: "e1", EventName: types.WebhookEventCommitmentUpdated, CreatedAt: base.Add(59 * time.Minute)},
		&flexent.SystemEvent{ID: "ev_06", TenantID: "t1", EnvironmentID: "e1", EventName: types.WebhookEventSubscriptionUpdated, CreatedAt: base.Add(time.Hour)},
		&flexent.SystemEvent{ID: "ev_07", TenantID: "t1", EnvironmentID: "e2", EventName: types.WebhookEventSubscriptionUpdated, CreatedAt: base.Add(time.Minute)},
		&flexent.SystemEvent{ID: "ev_08", TenantID: "t2", EnvironmentID: "e1", EventName: types.WebhookEventSubscriptionUpdated, CreatedAt: base.Add(time.Minute)},
	)

	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "t1"), "e1")
	to := base.Add(time.Hour)

	tests := []struct {
		name    string
		ctx     context.Context
		from    time.Time
		to      time.Time
		events  []types.WebhookEventName
		afterID string
		limit   int
		wantIDs []string
	}{
		{
			name:    "half-open window filters out before-from, at-to, wrong event, and other tenant/env",
			ctx:     ctx,
			from:    base,
			to:      to,
			events:  types.ARRTriggerWebhookEvents,
			limit:   10,
			wantIDs: []string{"ev_02", "ev_04", "ev_05"},
		},
		{
			name:    "keyset pagination page 1",
			ctx:     ctx,
			from:    base,
			to:      to,
			events:  types.ARRTriggerWebhookEvents,
			limit:   2,
			wantIDs: []string{"ev_02", "ev_04"},
		},
		{
			name:    "keyset pagination page 2",
			ctx:     ctx,
			from:    base,
			to:      to,
			events:  types.ARRTriggerWebhookEvents,
			afterID: "ev_04",
			limit:   2,
			wantIDs: []string{"ev_05"},
		},
		{
			name:    "empty window returns nil",
			ctx:     ctx,
			from:    base,
			to:      base,
			events:  types.ARRTriggerWebhookEvents,
			limit:   10,
			wantIDs: nil,
		},
		{
			name:    "empty event list returns nil",
			ctx:     ctx,
			from:    base,
			to:      to,
			events:  nil,
			limit:   10,
			wantIDs: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := store.ListByWindow(tc.ctx, tc.from, tc.to, tc.events, tc.afterID, tc.limit)
			require.NoError(t, err)
			var got []string
			for _, row := range rows {
				got = append(got, row.ID)
			}
			require.Equal(t, tc.wantIDs, got)
		})
	}
}
