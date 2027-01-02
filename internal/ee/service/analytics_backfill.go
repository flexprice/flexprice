package service

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/usageanalytics"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
)

type AnalyticsBackfillActivities struct {
	Params ServiceParams
}

func (a *AnalyticsBackfillActivities) loadPublishedRollupConfig(ctx context.Context, input models.AnalyticsBackfillConfig) (context.Context, *usageanalytics.RollupConfig, error) {
	ctx = types.SetEnvironmentID(types.SetTenantID(ctx, input.TenantID), input.EnvironmentID)
	if err := validateRollupScope(ctx); err != nil {
		return ctx, nil, temporal.NewNonRetryableApplicationError("missing tenant or environment", "InvalidBackfill", err)
	}

	rollupConfig, err := a.Params.RollupConfigs.Lookup(ctx)
	if err != nil {
		return ctx, nil, err
	}
	if rollupConfig == nil || rollupConfig.Status != types.StatusPublished ||
		rollupConfig.LiveIngestionFrom == nil || rollupConfig.LiveIngestionFrom.IsZero() {
		return ctx, nil, temporal.NewNonRetryableApplicationError("published rollup configuration with an ingestion cutover required", "InvalidBackfill", nil)
	}
	return ctx, rollupConfig, nil
}

func (a *AnalyticsBackfillActivities) LoadAnalyticsBackfillConfig(ctx context.Context, input models.AnalyticsBackfillConfig) (models.AnalyticsBackfillConfig, error) {
	_, rollupConfig, err := a.loadPublishedRollupConfig(types.WithForceWriter(ctx), input)
	if err != nil {
		return models.AnalyticsBackfillConfig{}, err
	}
	return models.AnalyticsBackfillConfig{
		TenantID:          input.TenantID,
		EnvironmentID:     input.EnvironmentID,
		ConfigID:          rollupConfig.ID,
		ConfigVersion:     rollupConfig.Version,
		BackfillComplete:  rollupConfig.BackfillComplete,
		LiveIngestionFrom: rollupConfig.LiveIngestionFrom.UTC(),
	}, nil
}

func (a *AnalyticsBackfillActivities) validateBackfillConfig(ctx context.Context, backfillConfig models.AnalyticsBackfillConfig) (context.Context, *usageanalytics.RollupConfig, error) {
	ctx, rollupConfig, err := a.loadPublishedRollupConfig(ctx, backfillConfig)
	if err != nil {
		return ctx, nil, err
	}
	if rollupConfig.ID != backfillConfig.ConfigID ||
		rollupConfig.Version != backfillConfig.ConfigVersion ||
		!rollupConfig.LiveIngestionFrom.Equal(backfillConfig.LiveIngestionFrom) {
		return ctx, nil, temporal.NewNonRetryableApplicationError("rollup configuration changed", "StaleBackfill", nil)
	}
	return ctx, rollupConfig, nil
}

// ListMeterUsageDaysToBackfill lists UTC event dates in meter_usage with pre-cutover inserts.
func (a *AnalyticsBackfillActivities) ListMeterUsageDaysToBackfill(ctx context.Context, backfillConfig models.AnalyticsBackfillConfig) ([]time.Time, error) {
	ctx, _, err := a.validateBackfillConfig(ctx, backfillConfig)
	if err != nil {
		return nil, err
	}
	return a.Params.MeterUsageRepo.ListMeterUsageDaysToBackfill(ctx, backfillConfig.LiveIngestionFrom)
}

// BackfillExpandedMeterUsageForDay writes flattened rows with is_backfill=true
// so the incremental MV skips them. Retries replay the day with the original
// ingested_at versions. The rebuild reads meter_usage_expanded FINAL.
func (a *AnalyticsBackfillActivities) BackfillExpandedMeterUsageForDay(ctx context.Context, backfillConfig models.AnalyticsBackfillConfig, eventDay time.Time) error {
	ctx, rollupConfig, err := a.validateBackfillConfig(ctx, backfillConfig)
	if err != nil {
		return err
	}

	var cursor *events.BackfillCursor
	for {
		activity.RecordHeartbeat(ctx)
		records, nextCursor, err := a.Params.MeterUsageRepo.ReadMeterUsagePage(ctx, eventDay, backfillConfig.LiveIngestionFrom, cursor)
		if err != nil {
			return err
		}

		if len(records) > 0 {
			if err := a.insertExpandedUsagePage(ctx, backfillConfig, rollupConfig, records); err != nil {
				a.Params.Logger.Error(ctx, "expanded usage backfill page failed",
					"config_id", backfillConfig.ConfigID, "config_version", backfillConfig.ConfigVersion,
					"event_day", eventDay.UTC().Format(time.DateOnly), "record_count", len(records),
					"first_event_id", records[0].ID, "attempt", activity.GetInfo(ctx).Attempt, "error", err)
				return err
			}
		}

		if nextCursor == nil {
			return nil
		}
		cursor = nextCursor
	}
}

func (a *AnalyticsBackfillActivities) insertExpandedUsagePage(ctx context.Context, backfillConfig models.AnalyticsBackfillConfig, rollupConfig *usageanalytics.RollupConfig, records []*events.MeterUsage) error {
	customerTimezones := expandedUsageTimezones(ctx, a.Params, records)
	rows := make([]usageanalytics.ExpandedUsage, 0, len(records))
	for _, m := range records {
		zone := customerTimezones[m.ExternalCustomerID]
		if zone == "" {
			return ierr.Validationf("cannot backfill usage without customer timezone")
		}
		row, err := expandUsage(m, rollupConfig, zone)
		if err != nil {
			return err
		}
		row.IsBackfill = true
		rows = append(rows, row)
	}
	if _, _, err := a.validateBackfillConfig(ctx, backfillConfig); err != nil {
		return err
	}
	return a.Params.MeterUsageExpandedRepo.BulkInsert(ctx, rows)
}

// ListDailyRollupPartitionsToRebuild includes partitions from earlier backfill attempts.
func (a *AnalyticsBackfillActivities) ListDailyRollupPartitionsToRebuild(ctx context.Context, backfillConfig models.AnalyticsBackfillConfig) ([]time.Time, error) {
	ctx, _, err := a.validateBackfillConfig(ctx, backfillConfig)
	if err != nil {
		return nil, err
	}
	return a.Params.MeterUsageExpandedRepo.ListDailyRollupPartitionsToRebuild(ctx)
}

func (a *AnalyticsBackfillActivities) RebuildDailyRollupPartition(ctx context.Context, backfillConfig models.AnalyticsBackfillConfig, partitionDate time.Time) error {
	ctx, _, err := a.validateBackfillConfig(ctx, backfillConfig)
	if err != nil {
		return err
	}
	if partitionDate.IsZero() || !partitionDate.Equal(partitionDate.UTC().Truncate(24*time.Hour)) || clock.Now().Before(models.AnalyticsPartitionReadyAt(partitionDate)) {
		return temporal.NewNonRetryableApplicationError("rollup partition is open or misaligned", "InvalidPartition", nil)
	}
	if err := a.Params.AnalyticsRollupDailyRepo.RebuildDailyRollupPartition(ctx, partitionDate.UTC()); err != nil {
		a.Params.Logger.Error(ctx, "daily rollup partition rebuild failed",
			"config_id", backfillConfig.ConfigID, "config_version", backfillConfig.ConfigVersion,
			"partition_date", partitionDate.UTC().Format(time.DateOnly), "attempt", activity.GetInfo(ctx).Attempt, "error", err)
		return err
	}
	return nil
}

func (a *AnalyticsBackfillActivities) MarkAnalyticsBackfillComplete(ctx context.Context, backfillConfig models.AnalyticsBackfillConfig) error {
	ctx, rollupConfig, err := a.validateBackfillConfig(ctx, backfillConfig)
	if err != nil {
		return err
	}
	if rollupConfig.BackfillComplete {
		return nil
	}
	return a.Params.RollupConfigs.MarkBackfilled(ctx, rollupConfig.ID, rollupConfig.Version)
}
