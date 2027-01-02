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

type analyticsRollupDailyRepository struct{ store *clickhouse.ClickHouseStore }

func NewAnalyticsRollupDailyRepository(store *clickhouse.ClickHouseStore) usageanalytics.AnalyticsRollupDailyRepository {
	return &analyticsRollupDailyRepository{store: store}
}

// RebuildDailyRollupPartition replaces all customers in one physical partition. Each attempt
// stages from scratch, including live rows that share the same bucket date.
func (r *analyticsRollupDailyRepository) RebuildDailyRollupPartition(ctx context.Context, day time.Time) error {
	conn := r.store.GetConn()
	tenant, env := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	end := day.Add(24 * time.Hour)
	stage := "analytics_rollup_stage_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = conn.Exec(cleanup, "DROP TABLE IF EXISTS "+stage)
	}()
	// Keep staging local even on replicated deployments. Overriding the engine
	// requires restating the destination keys for REPLACE PARTITION.
	if err := conn.Exec(ctx, "CREATE TABLE "+stage+` AS analytics_rollup_daily
 ENGINE = AggregatingMergeTree()
 PARTITION BY (tenant_id, environment_id, toYYYYMMDD(bucket_start))
 PRIMARY KEY (tenant_id, environment_id, external_customer_id, meter_id, bucket_start)
 ORDER BY (tenant_id, environment_id, external_customer_id, meter_id, bucket_start,
           property_1, property_2, property_3, property_4, property_5, property_6, property_7, property_8)
 SETTINGS index_granularity = 8192`); err != nil {
		return err
	}
	if err := conn.Exec(backfillQuery(ctx), `INSERT INTO `+stage+`
 SELECT tenant_id,environment_id,external_customer_id,local_day_start AS bucket_start,meter_id,
 property_1,property_2,property_3,property_4,property_5,property_6,property_7,property_8,sum(toDecimal128(qty_total,15)),toInt64(count()),max(qty_total)
 FROM meter_usage_expanded FINAL WHERE tenant_id=? AND environment_id=? AND timestamp>=? AND timestamp<?
 AND local_day_start>=? AND local_day_start<?
 GROUP BY tenant_id,environment_id,external_customer_id,local_day_start,meter_id,property_1,property_2,property_3,property_4,property_5,property_6,property_7,property_8`,
		tenant, env, day, day.Add(48*time.Hour), day, end); err != nil {
		return err
	}
	if err := conn.Exec(ctx, `ALTER TABLE analytics_rollup_daily REPLACE PARTITION (?,?,?) FROM `+stage, tenant, env, day.Year()*10000+int(day.Month())*100+day.Day()); err != nil {
		return err
	}
	return r.verifyBuckets(ctx, day)
}

func (r *analyticsRollupDailyRepository) verifyBuckets(ctx context.Context, day time.Time) error {
	const query = `SELECT count() FROM (
 SELECT external_customer_id,meter_id,bucket_start,property_1,property_2,property_3,property_4,property_5,property_6,property_7,property_8 FROM (
 SELECT external_customer_id,meter_id,local_day_start AS bucket_start,property_1,property_2,property_3,property_4,property_5,property_6,property_7,property_8,
 toDecimal128(qty_total,15) AS q,toInt64(1) AS n,qty_total AS peak,0 AS daily
 FROM meter_usage_expanded FINAL WHERE tenant_id=? AND environment_id=? AND timestamp>=? AND timestamp<?
 AND local_day_start>=? AND local_day_start<?
 UNION ALL
 SELECT external_customer_id,meter_id,bucket_start,property_1,property_2,property_3,property_4,property_5,property_6,property_7,property_8,
 -quantity AS q,-event_count AS n,max_qty AS peak,1 AS daily
 FROM analytics_rollup_daily WHERE tenant_id=? AND environment_id=? AND bucket_start>=? AND bucket_start<?)
 GROUP BY external_customer_id,meter_id,bucket_start,property_1,property_2,property_3,property_4,property_5,property_6,property_7,property_8
 HAVING sum(n)!=0 OR sum(q)!=0 OR maxIf(peak,daily=0)!=maxIf(peak,daily=1) LIMIT 1)`
	tenant, env := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	end := day.Add(24 * time.Hour)
	return r.check(ctx, query, tenant, env, day, day.Add(48*time.Hour), day, end, tenant, env, day, end)
}

func (r *analyticsRollupDailyRepository) check(ctx context.Context, query string, args ...any) error {
	var unmatched uint64
	if err := r.store.GetConn().QueryRow(backfillQuery(ctx), query, args...).Scan(&unmatched); err != nil {
		return err
	}
	if unmatched != 0 {
		return ierr.NewError("analytics reconciliation mismatch, keep canonical reads until repaired").Mark(ierr.ErrDatabase)
	}
	return nil
}
