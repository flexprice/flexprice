package models

import "time"

// AnalyticsBackfillConfig identifies the rollup config and its live ingestion boundary.
// Manual runs supply only TenantID and EnvironmentID. The worker resolves
// the remaining fields from the published config before processing any days.
type AnalyticsBackfillConfig struct {
	TenantID, EnvironmentID string
	ConfigID                string
	ConfigVersion           int64     `json:"Version"`
	LiveIngestionFrom       time.Time `json:"Cutover"`
}

// AnalyticsRollupRebuild can also be started independently with selected UTC bucket dates.
type AnalyticsRollupRebuild struct {
	BackfillConfig AnalyticsBackfillConfig `json:"Scope"`
	PartitionDates []time.Time             `json:"Days"`
}

// The last local midnight in this UTC partition can start just before
// the next UTC date. Allow a 25-hour DST day and one hour for late writes.
func AnalyticsPartitionReadyAt(partitionDate time.Time) time.Time {
	return partitionDate.Add(24*time.Hour + 25*time.Hour + time.Hour)
}
