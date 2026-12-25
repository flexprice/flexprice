package testutil

import (
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

// A skip resolves the marketplace so it is not retried, but it is not a delivery: nothing was sent,
// so it must not be counted as synced and must carry no SyncedAt.
func TestUsageRecordSyncEntryIsSynced(t *testing.T) {
	now := time.Now().UTC()
	cases := []struct {
		name  string
		entry types.UsageRecordSyncEntry
		want  bool
	}{
		{"accepted", types.UsageRecordSyncEntry{AgreementID: "a", ReportingID: "r", SyncedAt: now}, true},
		{"skipped", types.UsageRecordSyncEntry{AgreementID: "a", Skipped: true, SkipReason: types.SkipReasonZeroAmountNotSupported}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, tc.entry.IsSynced())
		})
	}
}
