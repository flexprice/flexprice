package scheduledtask

import (
	"context"

	"github.com/flexprice/flexprice/internal/types"
)

// Repository defines the interface for scheduled task persistence operations
type Repository interface {
	// Create creates a new scheduled task
	Create(ctx context.Context, task *ScheduledTask) error

	// Get retrieves a scheduled task by ID
	Get(ctx context.Context, id string) (*ScheduledTask, error)

	// Update writes system state, last write wins.
	Update(ctx context.Context, task *ScheduledTask) error

	// SetTemporalScheduleID records the schedule id only.
	SetTemporalScheduleID(ctx context.Context, id, scheduleID string) error

	// UpdateSettings compare-and-sets user-editable fields.
	UpdateSettings(ctx context.Context, task *ScheduledTask) error

	// Delete deletes a scheduled task
	Delete(ctx context.Context, id string) error

	// List retrieves all scheduled tasks with optional filters
	List(ctx context.Context, filters *ListFilters) ([]*ScheduledTask, error)

	// GetByConnection retrieves all scheduled tasks for a specific connection
	GetByConnection(ctx context.Context, connectionID string) ([]*ScheduledTask, error)
}

// ListFilters defines filters for listing scheduled tasks
type ListFilters struct {
	TenantID      string
	EnvironmentID string
	ConnectionID  string
	EntityType    types.ScheduledTaskEntityType
	Interval      types.ScheduledTaskInterval
	Enabled       *bool
	Origin        types.ExportOrigin
	ExcludeOrigin types.ExportOrigin
	Limit         int
	Offset        int
	// KeysetByID orders by id ascending and returns rows after AfterID.
	KeysetByID bool
	AfterID    string
}
