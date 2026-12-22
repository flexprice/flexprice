package models

import "time"

// AnalyticsBackfill is the manual workflow input.
type AnalyticsBackfill struct {
	TenantID, EnvironmentID string
}

// AnalyticsBackfillScope pins the configuration resolved at the start of the run.
type AnalyticsBackfillScope struct {
	AnalyticsBackfill
	ConfigID string
	Version  int64
	Cutover  time.Time
}

// AnalyticsRollupRebuild can also be started independently with selected UTC bucket dates.
type AnalyticsRollupRebuild struct {
	Scope AnalyticsBackfillScope
	Days  []time.Time
}

// The last local midnight in this UTC partition can start just before
// the next UTC date. Allow a 25-hour DST day and one hour for late writes.
func AnalyticsPartitionReadyAt(day time.Time) time.Time {
	return day.Add(24*time.Hour + 25*time.Hour + time.Hour)
}
