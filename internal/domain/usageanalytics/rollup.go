package usageanalytics

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/types"
)

// RollupConfig is the one stable mapping for a tenant and environment.
type RollupConfig struct {
	types.BaseModel
	ID                string            `json:"id"`
	EnvironmentID     string            `json:"environment_id"`
	Version           int64             `json:"version"`
	LiveIngestionFrom *time.Time        `json:"live_ingestion_from,omitempty"`
	BackfillComplete  bool              `json:"backfill_complete"`
	PropertySlots     map[string]string `json:"property_slots"`
}

func RollupConfigFromEnt(c *ent.AnalyticsRollupConfig) *RollupConfig {
	return &RollupConfig{ID: c.ID, EnvironmentID: c.EnvironmentID, Version: c.Version,
		PropertySlots: c.PropertySlots, LiveIngestionFrom: c.LiveIngestionFrom, BackfillComplete: c.BackfillComplete,
		BaseModel: types.BaseModel{TenantID: c.TenantID, Status: types.Status(c.Status), CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt, CreatedBy: c.CreatedBy, UpdatedBy: c.UpdatedBy}}
}

type RollupConfigRepository interface {
	// LookupForIngestion returns a read-only cached mapping, or (nil, nil) if absent.
	LookupForIngestion(ctx context.Context) (*RollupConfig, error)
	// Lookup bypasses the cache and includes archived mappings. Absence returns (nil, nil).
	Lookup(ctx context.Context) (*RollupConfig, error)
	Create(ctx context.Context, c *RollupConfig) (*RollupConfig, error)
	MarkBackfilled(ctx context.Context, id string, version int64) error
	SetLifecycle(ctx context.Context, c *RollupConfig) (*RollupConfig, error)
}

type ExpandedUsage struct {
	Record        *events.MeterUsage
	LocalDayStart time.Time
	IsBackfill    bool
	Slots         [8]string
}

type MeterUsageExpandedRepository interface {
	BulkInsert(ctx context.Context, rows []ExpandedUsage) error
	VerifyExpandedDay(ctx context.Context, day, before time.Time) error
	ListDailyRollupPartitionsToRebuild(ctx context.Context, previousBefore time.Time) ([]time.Time, error)
	RebuildDailyRollupPartition(ctx context.Context, partitionDate time.Time) error
}
