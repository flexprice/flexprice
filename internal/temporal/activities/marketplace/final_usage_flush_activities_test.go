package marketplace

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/entityintegrationmapping"
	"github.com/flexprice/flexprice/internal/domain/usagerecord"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type storedWindow struct {
	id         string
	start, end string
	synced     bool
}

func TestFinalUsageWindow(t *testing.T) {
	const subscriptionID = "sub_flush_window"
	day := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	at := func(clock string) time.Time {
		parsed, err := time.Parse("15:04", clock)
		require.NoError(t, err)
		return day.Add(time.Duration(parsed.Hour())*time.Hour + time.Duration(parsed.Minute())*time.Minute)
	}
	mappingCreatedAt := day.Add(-48 * time.Hour)

	tests := []struct {
		name     string
		stored   []storedWindow
		cancelAt string
		// wantStart is where usage has already been computed up to.
		wantStart time.Time
		// wantComputed means a new final record must be computed from wantStart; the rows below it
		// assert which stored record, if any, the flush reports as final instead.
		wantComputed bool
		wantFinalID  string
	}{
		{
			name:         "cancellation after the last snapshot computes from its end",
			stored:       []storedWindow{{id: "snap_1", start: "00:00", end: "06:00", synced: true}},
			cancelAt:     "09:00",
			wantStart:    at("06:00"),
			wantComputed: true,
		},
		{
			name:         "no usage record yet computes from the mapping's creation",
			cancelAt:     "09:00",
			wantStart:    mappingCreatedAt,
			wantComputed: true,
		},
		{
			name: "backdated cancellation inside a synced snapshot reports nothing new",
			stored: []storedWindow{
				{id: "snap_1", start: "00:00", end: "06:00", synced: true},
				{id: "snap_2", start: "06:00", end: "12:00", synced: true},
			},
			cancelAt:  "10:00",
			wantStart: at("12:00"),
		},
		{
			name: "retry reuses the final record",
			stored: []storedWindow{
				{id: "snap_1", start: "00:00", end: "06:00", synced: true},
				{id: "final", start: "06:00", end: "09:00"},
			},
			cancelAt:    "09:00",
			wantStart:   at("09:00"),
			wantFinalID: "final",
		},
		{
			name: "retry reuses the final record after a snapshot landed between attempts",
			stored: []storedWindow{
				{id: "snap_1", start: "00:00", end: "02:00", synced: true},
				{id: "final", start: "02:00", end: "12:01"},
				{id: "snap_late", start: "02:00", end: "08:00"},
			},
			cancelAt:    "12:01",
			wantStart:   at("12:01"),
			wantFinalID: "final",
		},
		{
			name: "cancellation on a snapshot boundary reports that snapshot as final",
			stored: []storedWindow{
				{id: "snap_1", start: "00:00", end: "06:00", synced: true},
				{id: "snap_2", start: "06:00", end: "12:00", synced: true},
			},
			cancelAt:    "12:00",
			wantStart:   at("12:00"),
			wantFinalID: "snap_2",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_flush_window"), "env_flush_window")
			store := testutil.NewInMemoryUsageRecordStore()
			for _, w := range tt.stored {
				require.NoError(t, store.Create(ctx, &usagerecord.UsageRecord{
					ID:             w.id,
					SubscriptionID: subscriptionID,
					PeriodStart:    at(w.start),
					PeriodEnd:      at(w.end),
					Synced:         w.synced,
					EnvironmentID:  types.GetEnvironmentID(ctx),
					BaseModel:      types.GetDefaultBaseModel(ctx),
				}))
			}
			activities := &FlushActivities{usageRecordRepo: store, logger: logger.NewNoopLogger()}
			subMappings := []*entityintegrationmapping.EntityIntegrationMapping{{
				BaseModel: types.BaseModel{CreatedAt: mappingCreatedAt},
			}}
			cancelAt := at(tt.cancelAt)

			start, err := activities.lastComputedPeriodEnd(ctx, subscriptionID, subMappings)
			require.NoError(t, err)
			require.True(t, tt.wantStart.Equal(start), "window start: want %s, got %s", tt.wantStart, start)

			if tt.wantComputed {
				return
			}
			final, err := activities.finalUsageRecord(ctx, subscriptionID, start, cancelAt, types.GetEnvironmentID(ctx))
			require.NoError(t, err)
			if tt.wantFinalID == "" {
				assert.Nil(t, final)
				return
			}
			require.NotNil(t, final)
			assert.Equal(t, tt.wantFinalID, final.ID)
		})
	}
}
