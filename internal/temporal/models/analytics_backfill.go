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
