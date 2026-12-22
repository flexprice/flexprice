package clickhouse

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/ext"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/flexprice/flexprice/internal/clickhouse"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/google/uuid"
)

// AnalyticsBackfillStore uses the same connection and insert layout as live ingestion.
type AnalyticsBackfillStore struct{ expandedUsageRepository }

func NewAnalyticsBackfillStore(store *clickhouse.ClickHouseStore) *AnalyticsBackfillStore {
	return &AnalyticsBackfillStore{expandedUsageRepository{store: store}}
}

func backfillQuery(ctx context.Context) context.Context {
	return ch.Context(ctx, ch.WithSettings(ch.Settings{
		"max_threads":                                 2,
		"max_execution_time":                          90,
		"max_memory_usage":                            int64(90_000_000_000),
		"max_bytes_before_external_group_by":          512 << 20,
		"max_bytes_before_external_sort":              512 << 20,
		"do_not_merge_across_partitions_select_final": 1,
	}))
}

// Only scan days present in canonical usage, including future-dated events.
func (r *AnalyticsBackfillStore) Days(ctx context.Context, before time.Time) ([]time.Time, error) {
	rows, err := r.store.GetConn().Query(backfillQuery(ctx), `SELECT DISTINCT toStartOfDay(timestamp,'UTC') AS day
 FROM meter_usage WHERE tenant_id=? AND environment_id=? AND ingested_at < ? ORDER BY day`, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), before)
	if err != nil {
		return nil, err
	}
	return scanAnalyticsDays(rows)
}

func scanAnalyticsDays(rows driver.Rows) ([]time.Time, error) {
	defer rows.Close()
	var days []time.Time
	for rows.Next() {
		var day time.Time
		if err := rows.Scan(&day); err != nil {
			return nil, err
		}
		days = append(days, day.UTC())
	}
	return days, rows.Err()
}

const backfillPageSize = 10000

// Page advances by the complete replacement key. A retry after an uncertain
// acknowledgement checks durable expanded rows before sending anything again.
func (r *AnalyticsBackfillStore) Page(ctx context.Context, day, cutover time.Time, cursor *models.AnalyticsCursor) ([]*events.MeterUsage, *models.AnalyticsCursor, error) {
	tenant, env := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	end := day.Add(24 * time.Hour)
	query := `SELECT external_customer_id,meter_id,timestamp,id,ingested_at,qty_total,properties
 FROM meter_usage FINAL WHERE tenant_id=? AND environment_id=? AND timestamp>=? AND timestamp<? AND ingested_at<?`
	args := []any{tenant, env, day, end, cutover}
	if cursor != nil {
		query += ` AND (external_customer_id,meter_id,timestamp,id) > (?,?,?,?)`
		args = append(args, cursor.Customer, cursor.Meter, cursor.Timestamp, cursor.ID)
	}
	query += ` ORDER BY external_customer_id,meter_id,timestamp,id LIMIT ?`
	rows, err := r.store.GetConn().Query(backfillQuery(ctx), query, append(args, backfillPageSize)...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var records []*events.MeterUsage
	for rows.Next() {
		m := &events.MeterUsage{Event: events.Event{TenantID: tenant, EnvironmentID: env}}
		var props string
		if err := rows.Scan(&m.ExternalCustomerID, &m.MeterID, &m.Timestamp, &m.ID, &m.IngestedAt, &m.QtyTotal, &props); err != nil {
			return nil, nil, err
		}
		if props != "" {
			if err := json.Unmarshal([]byte(props), &m.Properties); err != nil {
				return nil, nil, err
			}
		}
		records = append(records, m)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if len(records) == 0 {
		return nil, nil, nil
	}
	var next *models.AnalyticsCursor
	if len(records) == backfillPageSize {
		last := records[len(records)-1]
		next = &models.AnalyticsCursor{Customer: last.ExternalCustomerID, Meter: last.MeterID, Timestamp: last.Timestamp.UTC(), ID: last.ID}
	}
	missing, err := r.missingRows(ctx, day, records)
	return missing, next, err
}

// Send the replacement keys as native data. Inlining 10k event IDs can exceed max_query_size.
func (r *AnalyticsBackfillStore) missingRows(ctx context.Context, day time.Time, records []*events.MeterUsage) ([]*events.MeterUsage, error) {
	keys, err := ext.NewTable("backfill_keys", ext.Column("customer", "String"), ext.Column("stamp", "DateTime('UTC')"), ext.Column("meter", "String"), ext.Column("event_id", "String"))
	if err != nil {
		return nil, err
	}
	for _, m := range records {
		if err := keys.Append(m.ExternalCustomerID, m.Timestamp, m.MeterID, m.ID); err != nil {
			return nil, err
		}
	}
	queryCtx := ch.Context(backfillQuery(ctx), ch.WithExternalTable(keys))
	existing, err := r.store.GetConn().Query(queryCtx, `SELECT external_customer_id,meter_id,timestamp,id
 FROM meter_usage_expanded WHERE tenant_id=? AND environment_id=? AND timestamp>=? AND timestamp<?
 AND (external_customer_id,timestamp,meter_id,id) IN (SELECT customer,stamp,meter,event_id FROM backfill_keys)`, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), day, day.Add(24*time.Hour))
	if err != nil {
		return nil, err
	}
	defer existing.Close()
	seen := make(map[models.AnalyticsCursor]bool)
	for existing.Next() {
		var k models.AnalyticsCursor
		if err := existing.Scan(&k.Customer, &k.Meter, &k.Timestamp, &k.ID); err != nil {
			return nil, err
		}
		k.Timestamp = k.Timestamp.UTC()
		seen[k] = true
	}
	if err := existing.Err(); err != nil {
		return nil, err
	}
	missing := records[:0]
	for _, m := range records {
		if !seen[models.AnalyticsCursor{Customer: m.ExternalCustomerID, Meter: m.MeterID, Timestamp: m.Timestamp.UTC(), ID: m.ID}] {
			missing = append(missing, m)
		}
	}
	return missing, nil
}

// RollupDays finds affected partitions even when an earlier run completed expansion.
func (r *AnalyticsBackfillStore) RollupDays(ctx context.Context) ([]time.Time, error) {
	rows, err := r.store.GetConn().Query(backfillQuery(ctx), `SELECT DISTINCT toStartOfDay(local_day_start,'UTC') AS day
 FROM meter_usage_expanded WHERE tenant_id=? AND environment_id=? AND is_backfill=1 ORDER BY day`, types.GetTenantID(ctx), types.GetEnvironmentID(ctx))
	if err != nil {
		return nil, err
	}
	return scanAnalyticsDays(rows)
}

// RebuildPartition replaces all customers in one physical partition. Each attempt
// stages from scratch, including live rows that share the same bucket date.
func (r *AnalyticsBackfillStore) RebuildPartition(ctx context.Context, day time.Time) error {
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
	return r.VerifyBuckets(ctx, day)
}

// Check each canonical identity and version, including the live overlap up
// to a fixed watermark. FINAL alone cannot detect a missing MV contribution.
func (r *AnalyticsBackfillStore) VerifyDay(ctx context.Context, day, before time.Time) error {
	const query = `SELECT count() FROM (
 SELECT external_customer_id,meter_id,timestamp,id,ingested_at,qty_total FROM (
 SELECT external_customer_id,meter_id,timestamp,id,ingested_at,qty_total,1 AS sign FROM meter_usage FINAL
 WHERE tenant_id=? AND environment_id=? AND timestamp>=? AND timestamp<? AND ingested_at<?
 UNION ALL
 SELECT external_customer_id,meter_id,timestamp,id,ingested_at,qty_total,-1 AS sign FROM meter_usage_expanded FINAL
 WHERE tenant_id=? AND environment_id=? AND timestamp>=? AND timestamp<? AND ingested_at<?)
 GROUP BY external_customer_id,meter_id,timestamp,id,ingested_at,qty_total HAVING sum(sign)!=0 LIMIT 1)`
	args := []any{types.GetTenantID(ctx), types.GetEnvironmentID(ctx), day, day.Add(24 * time.Hour), before}
	return r.check(ctx, query, append(args, args...)...)
}

// VerifyBuckets checks the published table at the exact MV grain.
func (r *AnalyticsBackfillStore) VerifyBuckets(ctx context.Context, day time.Time) error {
	return r.verifyBuckets(ctx, day, "analytics_rollup_daily")
}

func (r *AnalyticsBackfillStore) verifyBuckets(ctx context.Context, day time.Time, table string) error {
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

func (r *AnalyticsBackfillStore) check(ctx context.Context, query string, args ...any) error {
	var unmatched uint64
	if err := r.store.GetConn().QueryRow(backfillQuery(ctx), query, args...).Scan(&unmatched); err != nil {
		return err
	}
	if unmatched != 0 {
		return errors.New("analytics reconciliation mismatch, keep canonical reads until repaired")
	}
	return nil
}
