package usageanalytics

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/domain/events"
)

type ExpandedUsage struct {
	Record        *events.MeterUsage
	LocalDayStart time.Time
	IsBackfill    bool
	Slots         [8]string
}

type MeterUsageExpandedRepository interface {
	BulkInsert(ctx context.Context, rows []ExpandedUsage) error
	ListDailyRollupPartitionsToRebuild(ctx context.Context) ([]time.Time, error)
}
