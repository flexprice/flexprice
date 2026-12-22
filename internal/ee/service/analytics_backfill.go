package service

import (
	"context"
	"fmt"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/usageanalytics"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/sdk/temporal"
)

type AnalyticsBackfillStore interface {
	Days(context.Context, time.Time) ([]time.Time, error)
	Page(context.Context, time.Time, time.Time, *models.AnalyticsCursor) ([]*events.MeterUsage, *models.AnalyticsCursor, error)
	BulkInsert(context.Context, []usageanalytics.ExpandedUsage) error
	VerifyDay(context.Context, time.Time, time.Time) error
	VerifyBuckets(context.Context, time.Time) error
	RollupDays(context.Context) ([]time.Time, error)
	RebuildPartition(context.Context, time.Time) error
}

type AnalyticsBackfillActivities struct {
	Params ServiceParams
	Store  AnalyticsBackfillStore
}

func (a *AnalyticsBackfillActivities) scope(ctx context.Context, in models.AnalyticsBackfill) (context.Context, *usageanalytics.RollupConfig, error) {
	ctx = types.SetEnvironmentID(types.SetTenantID(ctx, in.TenantID), in.EnvironmentID)
	if err := validateRollupScope(ctx); err != nil {
		return ctx, nil, err
	}
	cfg, err := a.Params.RollupConfigs.Lookup(ctx)
	if err != nil {
		return ctx, nil, err
	}
	if cfg == nil || cfg.ID != in.ConfigID || cfg.Version != in.Version || cfg.Status != types.StatusPublished || cfg.LiveIngestionFrom == nil || !cfg.LiveIngestionFrom.Equal(in.Cutover) {
		return ctx, nil, temporal.NewNonRetryableApplicationError("rollup configuration changed", "StaleBackfill", nil)
	}
	return ctx, cfg, validateRollupSlots(cfg.PropertySlots)
}

func (a *AnalyticsBackfillActivities) AnalyticsBackfillDays(ctx context.Context, in models.AnalyticsBackfill) ([]time.Time, error) {
	ctx, _, err := a.scope(ctx, in)
	if err != nil {
		return nil, err
	}
	return a.Store.Days(ctx, in.Watermark)
}

func (a *AnalyticsBackfillActivities) BackfillAnalyticsPage(ctx context.Context, in models.AnalyticsBackfill) (*models.AnalyticsCursor, error) {
	ctx, cfg, err := a.scope(ctx, in)
	if err != nil {
		return nil, err
	}
	records, next, err := a.Store.Page(ctx, in.Day, in.Cutover, in.Cursor)
	if err != nil || len(records) == 0 {
		return next, err
	}
	zones := expandedUsageTimezones(ctx, a.Params, records)
	rows := make([]usageanalytics.ExpandedUsage, 0, len(records))
	for _, m := range records {
		zone := zones[m.ExternalCustomerID]
		if zone == "" {
			return nil, ierr.Validationf("cannot backfill usage without customer timezone")
		}
		row, err := expandUsage(m, cfg, zone)
		if err != nil {
			return nil, err
		}
		row.IsBackfill = true
		rows = append(rows, row)
	}
	if _, _, err := a.scope(ctx, in); err != nil {
		return nil, err
	}
	if err := a.Store.BulkInsert(ctx, rows); err != nil {
		return nil, err
	}
	return next, nil
}

func (a *AnalyticsBackfillActivities) VerifyAnalyticsDay(ctx context.Context, in models.AnalyticsBackfill) error {
	ctx, _, err := a.scope(ctx, in)
	if err != nil {
		return err
	}
	if err := a.Store.VerifyDay(ctx, in.Day, in.Watermark); err != nil {
		return ierr.WithError(err).WithHint(fmt.Sprintf("Failed to verify expanded usage for %s", in.Day.Format(time.DateOnly))).Mark(ierr.ErrDatabase)
	}
	for _, day := range []time.Time{in.Day.Add(-24 * time.Hour), in.Day} {
		if err := a.Store.VerifyBuckets(ctx, day); err != nil {
			return ierr.WithError(err).WithHint(fmt.Sprintf("Failed to verify daily rollup for %s", day.Format(time.DateOnly))).Mark(ierr.ErrDatabase)
		}
	}
	return nil
}

func (a *AnalyticsBackfillActivities) AnalyticsRollupDays(ctx context.Context, in models.AnalyticsBackfill) ([]time.Time, error) {
	ctx, _, err := a.scope(ctx, in)
	if err != nil {
		return nil, err
	}
	return a.Store.RollupDays(ctx)
}

func (a *AnalyticsBackfillActivities) RebuildAnalyticsPartition(ctx context.Context, in models.AnalyticsBackfill) error {
	ctx, _, err := a.scope(ctx, in)
	if err != nil {
		return err
	}
	if in.Day.IsZero() || !in.Day.Equal(in.Day.UTC().Truncate(24*time.Hour)) || clock.Now().Before(models.AnalyticsPartitionReadyAt(in.Day)) {
		return temporal.NewNonRetryableApplicationError("rollup partition is open or misaligned", "InvalidPartition", nil)
	}
	return a.Store.RebuildPartition(ctx, in.Day.UTC())
}

func (a *AnalyticsBackfillActivities) PublishAnalyticsBackfill(ctx context.Context, in models.AnalyticsBackfill) error {
	ctx, cfg, err := a.scope(ctx, in)
	if err != nil {
		return err
	}
	if !in.Verifying || in.Watermark.Before(in.Cutover) {
		return temporal.NewNonRetryableApplicationError("unverified backfill", "InvalidBackfill", nil)
	}
	if cfg.BackfillComplete {
		return nil
	}
	return a.Params.RollupConfigs.MarkBackfilled(ctx, cfg.ID, cfg.Version)
}
