//go:build pgintegration

package ent_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/flexprice/flexprice/internal/domain/usagerecord"
	"github.com/flexprice/flexprice/internal/logger"
	entrepo "github.com/flexprice/flexprice/internal/repository/ent"
	"github.com/flexprice/flexprice/internal/types"
)

func TestUsageRecordReportingDuringRollout(t *testing.T) {
	f := pinnedFixture(t)
	repo := entrepo.NewUsageRecordRepository(f.client, logger.NewNoopLogger())
	tenant, env := types.GetTenantID(f.ctx), types.GetEnvironmentID(f.ctx)
	db := f.client.Writer(f.ctx)
	t.Cleanup(func() {
		_, err := db.ExecContext(f.ctx, "DELETE FROM usage_records WHERE tenant_id=$1 AND environment_id=$2", tenant, env)
		require.NoError(t, err)
	})

	recent, stale := f.at(-time.Hour), f.at(-48*time.Hour)
	insert := func(id, subscription string, end, report *time.Time, want int64) {
		t.Helper()
		res, err := db.ExecContext(f.ctx, `INSERT INTO usage_records
			(id, tenant_id, environment_id, created_at, updated_at, customer_id, subscription_id,
			 plan_id, quantity, amount, currency, period_start, period_end, reporting_timestamp)
			VALUES ($1,$2,$3,now(),now(),'customer',$7,'plan',1,1,'USD',$4,$5,$6)
			ON CONFLICT DO NOTHING`,
			id+f.run, tenant, env, end.Add(-time.Hour), end, report, subscription)
		require.NoError(t, err)
		count, err := res.RowsAffected()
		require.NoError(t, err)
		require.Equal(t, want, count, id)
	}
	insert("legacy", "legacy", recent, nil, 1)
	insert("standard", "standard", recent, recent, 1)
	insert("standard-retry", "standard", recent, recent, 0)
	insert("expired", "daily", stale, nil, 1)
	insert("daily", "daily", stale, recent, 1)
	insert("daily-retry", "daily", stale, recent, 0)
	insert("expired-explicit", "explicit", recent, stale, 1)

	unsynced, err := repo.ListUnsynced(f.ctx, tenant, env)
	require.NoError(t, err)
	filter := types.NewNoLimitUsageRecordFilter()
	filter.ReportingSince = f.at(-24 * time.Hour)
	listed, err := repo.List(f.ctx, filter)
	require.NoError(t, err)
	for _, rows := range [][]*usagerecord.UsageRecord{unsynced, listed} {
		var ids []string
		for _, row := range rows {
			require.True(t, row.ReportingTimestamp.Equal(*recent))
			ids = append(ids, row.ID)
		}
		require.ElementsMatch(t, []string{"legacy" + f.run, "standard" + f.run, "daily" + f.run}, ids)
	}
}
