package clickhouse

import (
	"context"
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
 local_day_start,qty_total,is_backfill,property_1,property_2,property_3,property_4,property_5,property_6,property_7,property_8)`)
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

// VerifyExpandedDay compares the newest version of every settled canonical
// event with expanded usage. A newer expanded version supersedes an older one.
// Grouping by the replacement key tolerates retries without FINAL on meter_usage.
func (r *meterUsageExpandedRepository) VerifyExpandedDay(ctx context.Context, day, before time.Time) error {
	const query = `SELECT count() FROM (
 SELECT external_customer_id,meter_id,timestamp,id
 FROM (
  SELECT external_customer_id,meter_id,timestamp,id,ingested_at,qty_total,0 AS expanded
  FROM meter_usage WHERE tenant_id=? AND environment_id=? AND timestamp>=? AND timestamp<? AND ingested_at<?
  UNION ALL
  SELECT external_customer_id,meter_id,timestamp,id,ingested_at,qty_total,1 AS expanded
  FROM meter_usage_expanded WHERE tenant_id=? AND environment_id=? AND timestamp>=? AND timestamp<?
 )
 GROUP BY external_customer_id,meter_id,timestamp,id
 HAVING countIf(expanded=0)>0 AND (
   countIf(expanded=1)=0 OR maxIf(ingested_at,expanded=0)>maxIf(ingested_at,expanded=1)
   OR (maxIf(ingested_at,expanded=0)=maxIf(ingested_at,expanded=1)
       AND argMaxIf(qty_total,ingested_at,expanded=0)!=argMaxIf(qty_total,ingested_at,expanded=1)))
 LIMIT 1)`
	tenant, env := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	end := day.Add(24 * time.Hour)
	var missing uint64
	if err := r.store.GetConn().QueryRow(backfillQuery(ctx), query, tenant, env, day, end, before, tenant, env, day, end).Scan(&missing); err != nil {
		return err
	}
	if missing != 0 {
		return ierr.NewError("expanded usage is missing a canonical event version or has a different quantity").Mark(ierr.ErrDatabase)
	}
	return nil
}

// ListDailyRollupPartitionsToRebuild finds affected partitions even when an earlier run completed expansion.
func (r *meterUsageExpandedRepository) ListDailyRollupPartitionsToRebuild(ctx context.Context, previousBefore time.Time) ([]time.Time, error) {
	tenant, env := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	query := `SELECT arraySort(groupUniqArray(toStartOfDay(local_day_start, 'UTC'))) FROM (
 SELECT local_day_start FROM meter_usage_expanded WHERE tenant_id=? AND environment_id=? AND is_backfill=1`
	args := []any{tenant, env}
	if !previousBefore.IsZero() {
		query += ` UNION ALL SELECT bucket_start FROM analytics_rollup_daily
 WHERE tenant_id=? AND environment_id=? AND bucket_start<?`
		args = append(args, tenant, env, previousBefore)
	}
	var partitionDates []time.Time
	err := r.store.GetConn().QueryRow(backfillQuery(ctx), query+")", args...).Scan(&partitionDates)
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
	if err := conn.Exec(ctx, "CREATE TABLE "+stage+" AS analytics_rollup_daily ENGINE = AggregatingMergeTree()"); err != nil {
		return err
	}
	if err := conn.Exec(backfillQuery(ctx), `INSERT INTO `+stage+`
 SELECT tenant_id,environment_id,external_customer_id,local_day_start AS bucket_start,meter_id,
 property_1,property_2,property_3,property_4,property_5,property_6,property_7,property_8,sum(toDecimal128(qty_total,15)),toInt64(count()),max(qty_total)
 FROM meter_usage_expanded FINAL WHERE tenant_id=? AND environment_id=? AND timestamp>=? AND timestamp<?
 AND local_day_start>=? AND local_day_start<?
 GROUP BY tenant_id,environment_id,external_customer_id,local_day_start,meter_id,property_1,property_2,property_3,property_4,property_5,property_6,property_7,property_8`,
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
 SELECT external_customer_id,meter_id,bucket_start,property_1,property_2,property_3,property_4,property_5,property_6,property_7,property_8 FROM (
 SELECT external_customer_id,meter_id,local_day_start AS bucket_start,property_1,property_2,property_3,property_4,property_5,property_6,property_7,property_8,
 toDecimal128(qty_total,15) AS q,toInt64(1) AS n,qty_total AS peak,0 AS daily
 FROM meter_usage_expanded FINAL WHERE tenant_id=? AND environment_id=? AND timestamp>=? AND timestamp<?
 AND local_day_start>=? AND local_day_start<?
 UNION ALL
 SELECT external_customer_id,meter_id,bucket_start,property_1,property_2,property_3,property_4,property_5,property_6,property_7,property_8,
 -quantity AS q,-event_count AS n,max_qty AS peak,1 AS daily
 FROM ` + table + ` WHERE tenant_id=? AND environment_id=? AND bucket_start>=? AND bucket_start<?)
 GROUP BY external_customer_id,meter_id,bucket_start,property_1,property_2,property_3,property_4,property_5,property_6,property_7,property_8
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
		return ierr.NewError("analytics reconciliation mismatch, keep canonical reads until repaired").Mark(ierr.ErrDatabase)
	}
	return nil
}
