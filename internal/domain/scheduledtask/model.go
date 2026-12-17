package scheduledtask

import (
	"strings"
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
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
	// nil means legacy row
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

// SetDestinations sets destinations, mirrors first.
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

// Orphan disables a task without destinations.
func (j *ScheduledTask) Orphan() {
	j.Destinations = []types.ExportDestination{}
	j.Enabled = false
}

// OrphanedMessage is shown for exports without a destination.
const OrphanedMessage = "This export has no destination. Add one to run it."

// NewOrphanedError builds the error for enabling or running an orphaned export.
func NewOrphanedError() *ierr.ErrorBuilder {
	return ierr.NewError(OrphanedMessage).
		WithHint("Add a destination, then turn the export on or run it.")
}

// IsOrphaned reports lost destinations.
func (j *ScheduledTask) IsOrphaned() bool {
	return j != nil && j.Destinations != nil && len(j.Destinations) == 0 && j.ConnectionID != ""
}

// ResolvedDestinations synthesises legacy destinations.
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
	return []types.ExportDestination{DestinationFromJobConfig(j.ConnectionID, j.JobConfig, provider)}
}

// DestinationFromJobConfig maps a legacy job config.
func DestinationFromJobConfig(connectionID string, cfg *types.S3JobConfig, provider types.SecretProvider) types.ExportDestination {
	dest := types.ExportDestination{ConnectionID: connectionID}
	if cfg != nil {
		dest.ExportStorage = cfg.ExportStorage
	}
	dest.Provider = provider
	return dest
}

// ValidateDestinations checks count, config and duplicates.
func ValidateDestinations(dests []types.ExportDestination) error {
	if len(dests) > types.MaxExportDestinations {
		return ierr.NewErrorf("an export can have at most %d destinations", types.MaxExportDestinations).
			Mark(ierr.ErrValidation)
	}

	seen := make(map[[3]string]struct{}, len(dests))
	for _, dest := range dests {
		if err := dest.JobConfig(nil).Validate(); err != nil {
			return err
		}

		key := [3]string{strings.TrimSpace(dest.EndpointURL), dest.Bucket, strings.Trim(dest.KeyPrefix, "/")}
		if _, duplicate := seen[key]; duplicate {
			return ierr.NewError("duplicate export destination").
				WithHint("two destinations write to the same bucket and key prefix").
				Mark(ierr.ErrValidation)
		}
		seen[key] = struct{}{}
	}
	return nil
}

// NewDestinationDelivery returns one destination's result.
func NewDestinationDelivery(d types.ExportDestination, objectKey, status, detail string, at time.Time) types.ExportDelivery {
	deliveryType := types.ExportDeliveryTypeS3
	if d.Provider == types.SecretProviderGCS {
		deliveryType = types.ExportDeliveryTypeGCS
	}
	return types.ExportDelivery{
		Type:         deliveryType,
		Target:       d.Bucket + "/" + d.KeyPrefix,
		Status:       status,
		Detail:       detail,
		At:           at,
		ConnectionID: d.ConnectionID,
		ObjectKey:    objectKey,
		Destination:  &d,
	}
}
