package models

import "time"

// AnalyticsBackfill is the durable checkpoint. No usage rows or properties enter workflow history.
type AnalyticsBackfill struct {
	TenantID, EnvironmentID, ConfigID string
	Version                           int64
	Cutover                           time.Time
	Day                               time.Time
	Cursor                            *AnalyticsCursor
	Verifying                         bool
	Watermark                         time.Time
}

type AnalyticsCursor struct {
	Customer, Meter, ID string
	Timestamp           time.Time
}

// AnalyticsRollupRebuild can also be started independently with selected UTC bucket dates.
type AnalyticsRollupRebuild struct {
	Scope AnalyticsBackfill
	Days  []time.Time
}

// The last local midnight in this UTC partition can start just before
// the next UTC date. Allow a 25-hour DST day and one hour for late writes.
func AnalyticsPartitionReadyAt(day time.Time) time.Time {
	return day.Add(24*time.Hour + 25*time.Hour + time.Hour)
}
