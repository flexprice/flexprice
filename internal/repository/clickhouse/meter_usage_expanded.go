package clickhouse

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/clickhouse"
	"github.com/flexprice/flexprice/internal/domain/usageanalytics"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

type meterUsageExpandedRepository struct {
	store *clickhouse.ClickHouseStore
}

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

		propertyValues := row.Slots
		err = batch.Append(tenant, env, m.ExternalCustomerID, m.Timestamp, m.MeterID, m.ID, m.IngestedAt,
			row.LocalDayStart, m.QtyTotal, backfill,
			propertyValues[0], propertyValues[1], propertyValues[2], propertyValues[3],
			propertyValues[4], propertyValues[5], propertyValues[6], propertyValues[7])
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
	tenant, env := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	const query = `SELECT arraySort(groupUniqArray(toStartOfDay(local_day_start, 'UTC')))
 FROM meter_usage_expanded WHERE tenant_id=? AND environment_id=? AND is_backfill=1`
	var partitionDates []time.Time
	err := r.store.GetConn().QueryRow(backfillQuery(ctx), query, tenant, env).Scan(&partitionDates)
	return partitionDates, err
}
