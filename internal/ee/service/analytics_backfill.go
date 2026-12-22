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

type AnalyticsBackfillStore interface {
	Days(context.Context, time.Time) ([]time.Time, error)
	Page(context.Context, time.Time, time.Time, *usageanalytics.BackfillCursor) ([]*events.MeterUsage, *usageanalytics.BackfillCursor, error)
	BulkInsert(context.Context, []usageanalytics.ExpandedUsage) error
	RollupDays(context.Context) ([]time.Time, error)
	RebuildPartition(context.Context, time.Time) error
}

type AnalyticsBackfillActivities struct {
	Params ServiceParams
	Store  AnalyticsBackfillStore
}

func (a *AnalyticsBackfillActivities) lookup(ctx context.Context, in models.AnalyticsBackfill) (context.Context, *usageanalytics.RollupConfig, error) {
	ctx = types.SetEnvironmentID(types.SetTenantID(ctx, in.TenantID), in.EnvironmentID)
	if err := validateRollupScope(ctx); err != nil {
		return ctx, nil, temporal.NewNonRetryableApplicationError("missing tenant or environment", "InvalidBackfill", err)
	}
	cfg, err := a.Params.RollupConfigs.Lookup(ctx)
	if err != nil {
		return ctx, nil, err
	}
	if cfg == nil || cfg.Status != types.StatusPublished || cfg.LiveIngestionFrom == nil || cfg.LiveIngestionFrom.IsZero() {
		return ctx, nil, temporal.NewNonRetryableApplicationError("published rollup configuration with an ingestion cutover required", "InvalidBackfill", nil)
	}
	return ctx, cfg, validateRollupSlots(cfg.PropertySlots)
}

func (a *AnalyticsBackfillActivities) LoadAnalyticsBackfillScope(ctx context.Context, in models.AnalyticsBackfill) (models.AnalyticsBackfillScope, error) {
	_, cfg, err := a.lookup(ctx, in)
	if err != nil {
		return models.AnalyticsBackfillScope{}, err
	}
	return models.AnalyticsBackfillScope{AnalyticsBackfill: in, ConfigID: cfg.ID, Version: cfg.Version, Cutover: cfg.LiveIngestionFrom.UTC()}, nil
}

func (a *AnalyticsBackfillActivities) scope(ctx context.Context, in models.AnalyticsBackfillScope) (context.Context, *usageanalytics.RollupConfig, error) {
	ctx, cfg, err := a.lookup(ctx, in.AnalyticsBackfill)
	if err != nil {
		return ctx, nil, err
	}
	if cfg.ID != in.ConfigID || cfg.Version != in.Version || !cfg.LiveIngestionFrom.Equal(in.Cutover) {
		return ctx, nil, temporal.NewNonRetryableApplicationError("rollup configuration changed", "StaleBackfill", nil)
	}
	return ctx, cfg, nil
}

func (a *AnalyticsBackfillActivities) AnalyticsBackfillDays(ctx context.Context, in models.AnalyticsBackfillScope) ([]time.Time, error) {
	ctx, _, err := a.scope(ctx, in)
	if err != nil {
		return nil, err
	}
	return a.Store.Days(ctx, in.Cutover)
}

// Retrying a day starts at the first page. Page skips already expanded rows
// and advances even when every row on the page was previously written.
func (a *AnalyticsBackfillActivities) BackfillAnalyticsDay(ctx context.Context, in models.AnalyticsBackfillScope, day time.Time) error {
	ctx, cfg, err := a.scope(ctx, in)
	if err != nil {
		return err
	}
	var cursor *usageanalytics.BackfillCursor
	for {
		activity.RecordHeartbeat(ctx)
		records, next, err := a.Store.Page(ctx, day, in.Cutover, cursor)
		if err != nil {
			return err
		}
		if len(records) > 0 {
			if err := a.insertBackfillPage(ctx, in, cfg, records); err != nil {
				return err
			}
		}
		if next == nil {
			return nil
		}
		cursor = next
	}
}

func (a *AnalyticsBackfillActivities) insertBackfillPage(ctx context.Context, in models.AnalyticsBackfillScope, cfg *usageanalytics.RollupConfig, records []*events.MeterUsage) error {
	zones := expandedUsageTimezones(ctx, a.Params, records)
	rows := make([]usageanalytics.ExpandedUsage, 0, len(records))
	for _, m := range records {
		zone := zones[m.ExternalCustomerID]
		if zone == "" {
			return ierr.Validationf("cannot backfill usage without customer timezone")
		}
		row, err := expandUsage(m, cfg, zone)
		if err != nil {
			return err
		}
		row.IsBackfill = true
		rows = append(rows, row)
	}
	if _, _, err := a.scope(ctx, in); err != nil {
		return err
	}
	return a.Store.BulkInsert(ctx, rows)
}

func (a *AnalyticsBackfillActivities) AnalyticsRollupDays(ctx context.Context, in models.AnalyticsBackfillScope) ([]time.Time, error) {
	ctx, _, err := a.scope(ctx, in)
	if err != nil {
		return nil, err
	}
	return a.Store.RollupDays(ctx)
}

func (a *AnalyticsBackfillActivities) RebuildAnalyticsPartition(ctx context.Context, in models.AnalyticsBackfillScope, day time.Time) error {
	ctx, _, err := a.scope(ctx, in)
	if err != nil {
		return err
	}
	if day.IsZero() || !day.Equal(day.UTC().Truncate(24*time.Hour)) || clock.Now().Before(models.AnalyticsPartitionReadyAt(day)) {
		return temporal.NewNonRetryableApplicationError("rollup partition is open or misaligned", "InvalidPartition", nil)
	}
	return a.Store.RebuildPartition(ctx, day.UTC())
}

func (a *AnalyticsBackfillActivities) PublishAnalyticsBackfill(ctx context.Context, in models.AnalyticsBackfillScope) error {
	ctx, cfg, err := a.scope(ctx, in)
	if err != nil {
		return err
	}
	if cfg.BackfillComplete {
		return nil
	}
	return a.Params.RollupConfigs.MarkBackfilled(ctx, cfg.ID, cfg.Version)
}
