package clickhouse

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/clickhouse"
	"github.com/flexprice/flexprice/internal/domain/usageanalytics"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/google/uuid"
)

type meterUsageExpandedRepository struct{ store *clickhouse.ClickHouseStore }

func NewMeterUsageExpandedRepository(store *clickhouse.ClickHouseStore) usageanalytics.MeterUsageExpandedRepository {
	return &meterUsageExpandedRepository{store: store}
}

func (r *meterUsageExpandedRepository) BulkInsert(ctx context.Context, rows []usageanalytics.ExpandedUsage) error {
	if len(rows) == 0 {
		return nil
	}
	span := StartRepositorySpan(ctx, "meter_usage_expanded", "bulk_insert", map[string]any{"record_count": len(rows)})
	defer FinishSpan(span)
	tenant, env := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	batch, err := r.store.GetConn().PrepareBatch(ctx, `INSERT INTO meter_usage_expanded
 (tenant_id,environment_id,external_customer_id,timestamp,meter_id,id,ingested_at,
 local_day_start,qty_total,is_backfill,f1,f2,f3,f4,f5,f6,f7,f8)`)
	if err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).WithHint("Failed to prepare expanded usage").Mark(ierr.ErrDatabase)
	}
	defer func() {
		if !batch.IsSent() {
			_ = batch.Abort()
		}
	}()
	for _, row := range rows {
		m := row.Record
		if tenant == "" || env == "" || tenant != m.TenantID || env != m.EnvironmentID {
			err = ierr.Validationf("expanded usage scope mismatch")
			SetSpanError(span, err)
			return err
		}
		var backfill uint8
		if row.IsBackfill {
			backfill = 1
		}
		f := row.Slots
		err = batch.Append(tenant, env, m.ExternalCustomerID, m.Timestamp, m.MeterID, m.ID, m.IngestedAt,
			row.LocalDayStart, m.QtyTotal, backfill, f[0], f[1], f[2], f[3], f[4], f[5], f[6], f[7])
		if err != nil {
			SetSpanError(span, err)
			return ierr.WithError(err).WithHint("Failed to append expanded usage").Mark(ierr.ErrDatabase)
		}
	}
	if err = batch.Send(); err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).WithHint("Failed to insert expanded usage").Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	return nil
}

// ListDailyRollupPartitionsToRebuild finds affected partitions even when an earlier run completed expansion.
func (r *meterUsageExpandedRepository) ListDailyRollupPartitionsToRebuild(ctx context.Context) ([]time.Time, error) {
	const query = `SELECT arraySort(groupUniqArray(toStartOfDay(local_day_start, 'UTC')))
 FROM meter_usage_expanded WHERE tenant_id=? AND environment_id=? AND is_backfill=1`
	var partitionDates []time.Time
	err := r.store.GetConn().QueryRow(backfillQuery(ctx), query, types.GetTenantID(ctx), types.GetEnvironmentID(ctx)).Scan(&partitionDates)
	return partitionDates, err
}

// RebuildDailyRollupPartition replaces all customers in one physical partition. Each attempt
// stages from scratch, including live rows that share the same bucket date.
func (r *meterUsageExpandedRepository) RebuildDailyRollupPartition(ctx context.Context, day time.Time) error {
	conn := r.store.GetConn()
	tenant, env := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	end := day.Add(24 * time.Hour)
	stage := "analytics_rollup_stage_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = conn.Exec(cleanup, "DROP TABLE IF EXISTS "+stage)
	}()
	if err := conn.Exec(ctx, "CREATE TABLE "+stage+" AS analytics_rollup_daily"); err != nil {
		return err
	}
	if err := conn.Exec(backfillQuery(ctx), `INSERT INTO `+stage+`
 SELECT tenant_id,environment_id,external_customer_id,local_day_start AS bucket_start,meter_id,
 f1,f2,f3,f4,f5,f6,f7,f8,sum(toDecimal128(qty_total,15)),toInt64(count()),max(qty_total)
 FROM meter_usage_expanded FINAL WHERE tenant_id=? AND environment_id=? AND timestamp>=? AND timestamp<?
 AND local_day_start>=? AND local_day_start<?
 GROUP BY tenant_id,environment_id,external_customer_id,local_day_start,meter_id,f1,f2,f3,f4,f5,f6,f7,f8`,
		tenant, env, day, end.Add(48*time.Hour), day, end); err != nil {
		return err
	}
	if err := r.verifyBuckets(ctx, day, stage); err != nil {
		return err
	}
	if err := conn.Exec(ctx, `ALTER TABLE analytics_rollup_daily REPLACE PARTITION (?,?,?) FROM `+stage, tenant, env, day.Year()*10000+int(day.Month())*100+day.Day()); err != nil {
		return err
	}
	return r.verifyBuckets(ctx, day, "analytics_rollup_daily")
}

func (r *meterUsageExpandedRepository) verifyBuckets(ctx context.Context, day time.Time, table string) error {
	query := `SELECT count() FROM (
 SELECT external_customer_id,meter_id,bucket_start,f1,f2,f3,f4,f5,f6,f7,f8 FROM (
 SELECT external_customer_id,meter_id,local_day_start AS bucket_start,f1,f2,f3,f4,f5,f6,f7,f8,
 toDecimal128(qty_total,15) AS q,toInt64(1) AS n,qty_total AS peak,0 AS daily
 FROM meter_usage_expanded FINAL WHERE tenant_id=? AND environment_id=? AND timestamp>=? AND timestamp<?
 AND local_day_start>=? AND local_day_start<?
 UNION ALL
 SELECT external_customer_id,meter_id,bucket_start,f1,f2,f3,f4,f5,f6,f7,f8,
 -quantity AS q,-event_count AS n,max_qty AS peak,1 AS daily
 FROM ` + table + ` WHERE tenant_id=? AND environment_id=? AND bucket_start>=? AND bucket_start<?)
 GROUP BY external_customer_id,meter_id,bucket_start,f1,f2,f3,f4,f5,f6,f7,f8
 HAVING sum(n)!=0 OR sum(q)!=0 OR maxIf(peak,daily=0)!=maxIf(peak,daily=1) LIMIT 1)`
	tenant, env := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	end := day.Add(24 * time.Hour)
	return r.check(ctx, query, tenant, env, day, end.Add(48*time.Hour), day, end, tenant, env, day, end)
}

func (r *meterUsageExpandedRepository) check(ctx context.Context, query string, args ...any) error {
	var unmatched uint64
	if err := r.store.GetConn().QueryRow(backfillQuery(ctx), query, args...).Scan(&unmatched); err != nil {
		return err
	}
	if unmatched != 0 {
		return errors.New("analytics reconciliation mismatch, keep canonical reads until repaired")
	}
	return nil
}
