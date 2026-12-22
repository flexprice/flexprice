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
	ID              string               `json:"id"`
	EnvironmentID   string               `json:"environment_id"`
	Enabled         bool                 `json:"enabled"`
	Version         int64                `json:"version"`
	PropertySlots   map[string]string    `json:"property_slots"`
	SlotActivatedAt map[string]time.Time `json:"slot_activated_at"`
}

func RollupConfigFromEnt(c *ent.AnalyticsRollupConfig) *RollupConfig {
	return &RollupConfig{ID: c.ID, EnvironmentID: c.EnvironmentID, Enabled: c.Enabled, Version: c.Version,
		PropertySlots: c.PropertySlots, SlotActivatedAt: c.SlotActivatedAt,
		BaseModel: types.BaseModel{TenantID: c.TenantID, Status: types.Status(c.Status), CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt, CreatedBy: c.CreatedBy, UpdatedBy: c.UpdatedBy}}
}

type RollupConfigRepository interface {
	// Lookup includes the archived mapping so reactivation preserves historical dimensions.
	Lookup(ctx context.Context) (*RollupConfig, error)
	Create(ctx context.Context, c *RollupConfig) (*RollupConfig, error)
	SetLifecycle(ctx context.Context, c *RollupConfig) (*RollupConfig, error)
}

type ExpandedUsage struct {
	Record        *events.MeterUsage
	Timezone      string
	LocalDayStart time.Time
	Slots         [8]string
}

type ExpandedUsageRepository interface {
	BulkInsert(ctx context.Context, rows []ExpandedUsage) error
}
