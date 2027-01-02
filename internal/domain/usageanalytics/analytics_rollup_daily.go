package usageanalytics

import (
	"context"
	"time"
)

type AnalyticsRollupDailyRepository interface {
	RebuildDailyRollupPartition(ctx context.Context, partitionDate time.Time) error
}
