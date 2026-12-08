package testutil

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

var _ events.DeletedEventsLogRepository = (*InMemoryDeletedEventsLogStore)(nil)

func TestInMemoryDeletedEventsLogStore_ManifestLifecycle(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)

	store := NewInMemoryDeletedEventsLogStore()
	store.SeedUsage(
		SeededUsage{EventID: "e1", MeterID: "m1", ExternalCustomerID: "c1", Timestamp: at, QtyTotal: decimal.NewFromInt(1)},
		SeededUsage{EventID: "e2", MeterID: "m1", ExternalCustomerID: "c1", Timestamp: at, QtyTotal: decimal.NewFromInt(1)},
		SeededUsage{EventID: "other", MeterID: "m1", ExternalCustomerID: "c2", Timestamp: at, QtyTotal: decimal.NewFromInt(1)},
	)
	store.SeedEvents(SeededEvent{EventID: "e3", ExternalCustomerID: "c1", Timestamp: at})
	store.SeedLogs(DeletedEventLog{EventID: "e3", MeterID: "m1", ExternalCustomerID: "c1", RequestID: "evdrun_old"})

	scope := &events.MeterUsageQueryParams{
		ExternalCustomerIDs: []string{"c1"},
		MeterIDs:            []string{"m1"},
		StartTime:           at.Add(-time.Hour),
		EndTime:             at.Add(time.Hour),
	}
	ref := events.ManifestRef{RequestID: "evdrun_new"}
	stamp := events.DeletionStamp{RequestID: "evdrun_new", DeletedAt: at}

	added, err := store.RecordManifest(ctx, scope, stamp)
	require.NoError(t, err)
	require.EqualValues(t, 3, added)

	again, err := store.RecordManifest(ctx, scope, stamp)
	require.NoError(t, err)
	require.EqualValues(t, 0, again)

	counts, err := store.CountTargets(ctx, scope, ref)
	require.NoError(t, err)
	require.EqualValues(t, 3, counts.Events)
	require.EqualValues(t, 2, counts.MeterUsageRows)

	status, err := store.GetMutationStatus(ctx, events.DeletionTableMeterUsage, "evdrun_new:meter_usage:0")
	require.NoError(t, err)
	require.Equal(t, events.MutationAbsent, status.State)

	require.NoError(t, store.SubmitDelete(ctx, events.DeletionTableMeterUsage, scope, ref, "evdrun_new:meter_usage:0"))
	require.NoError(t, store.SubmitDelete(ctx, events.DeletionTableEvents, scope, ref, "evdrun_new:events:0"))
	require.Equal(t, []string{"evdrun_new:meter_usage:0", "evdrun_new:events:0"}, store.Submitted())

	status, err = store.GetMutationStatus(ctx, events.DeletionTableMeterUsage, "evdrun_new:meter_usage:0")
	require.NoError(t, err)
	require.Equal(t, events.MutationDone, status.State)

	survivors, err := store.CountSurvivors(ctx, scope, ref, nil)
	require.NoError(t, err)
	require.Equal(t, events.Survivors{}, *survivors)
	require.Len(t, store.RemainingUsage(), 1)

	store.QueueMutationStatus("evdrun_new:events:0", events.MutationStatus{State: events.MutationRunning})
	status, err = store.GetMutationStatus(ctx, events.DeletionTableEvents, "evdrun_new:events:0")
	require.NoError(t, err)
	require.Equal(t, events.MutationRunning, status.State)

	require.NoError(t, store.KillMutation(ctx, events.DeletionTableEvents, "evdrun_new:events:0"))
	require.Equal(t, []string{"evdrun_new:events:0"}, store.Killed())
	status, err = store.GetMutationStatus(ctx, events.DeletionTableEvents, "evdrun_new:events:0")
	require.NoError(t, err)
	require.Equal(t, events.MutationAbsent, status.State)
}
