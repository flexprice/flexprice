package scheduledtask

import (
	"time"

	"github.com/flexprice/flexprice/internal/types"
)

// ScheduledTask represents a scheduled export task
type ScheduledTask struct {
	ID                 string
	TenantID           string
	EnvironmentID      string
	ConnectionID       string
	EntityType         types.ScheduledTaskEntityType
	Interval           types.ScheduledTaskInterval
	Enabled            bool
	JobConfig          *types.S3JobConfig
	TemporalScheduleID string // Temporal schedule ID
	Name               string
	Schedule           *types.ExportSchedule
	SourceConfig       *types.ExportSourceConfig
	EmailConfig        *types.ExportEmailConfig
	// Destinations nil means a legacy row; see ResolvedDestinations.
	Destinations []types.ExportDestination
	Origin       types.ExportOrigin
	Status       types.Status
	CreatedAt    time.Time
	UpdatedAt    time.Time
	CreatedBy    string
	UpdatedBy    string
}

// IsManagedCopy reports whether the export writes to the Flexprice-managed bucket.
func (j *ScheduledTask) IsManagedCopy() bool {
	return j != nil && j.ConnectionID == ""
}

// UsesTemporal reports whether runs come from a Temporal schedule; manual exports have none.
func (j *ScheduledTask) UsesTemporal() bool {
	return j.Interval != types.ScheduledTaskIntervalManual
}

// IsEnabled returns whether the task is enabled
func (j *ScheduledTask) IsEnabled() bool {
	return j.Enabled && j.Status == types.StatusPublished
}

// GetS3JobConfig returns the S3 job configuration
func (j *ScheduledTask) GetS3JobConfig() (*types.S3JobConfig, error) {
	if j.JobConfig == nil {
		return nil, nil
	}

	// Set defaults if needed
	j.JobConfig.SetDefaults()

	return j.JobConfig, j.JobConfig.Validate()
}

// SetDestinations stores dests and mirrors the first into ConnectionID and JobConfig.
func (j *ScheduledTask) SetDestinations(dests []types.ExportDestination, flexprice *types.S3JobConfig) {
	if dests == nil {
		dests = []types.ExportDestination{}
	}
	j.Destinations = dests

	if len(dests) == 0 {
		j.ConnectionID = ""
		j.JobConfig = flexprice
		return
	}

	j.ConnectionID = dests[0].ConnectionID
	j.JobConfig = dests[0].JobConfig(j.JobConfig)
}

// Orphan disables the task after its last destination was removed.
func (j *ScheduledTask) Orphan() {
	j.Destinations = []types.ExportDestination{}
	j.Enabled = false
}

// IsOrphaned reports a task that lost every destination.
func (j *ScheduledTask) IsOrphaned() bool {
	return j != nil && j.Destinations != nil && len(j.Destinations) == 0 && j.ConnectionID != ""
}

// ResolvedDestinations returns the destinations, synthesising one for legacy rows.
func (j *ScheduledTask) ResolvedDestinations() []types.ExportDestination {
	if j.Destinations != nil {
		return j.Destinations
	}
	if j.ConnectionID == "" {
		return nil
	}

	var provider types.SecretProvider
	if j.JobConfig != nil {
		provider = j.JobConfig.Provider
	}
	return []types.ExportDestination{types.DestinationFromJobConfig(j.ConnectionID, j.JobConfig, provider)}
}
