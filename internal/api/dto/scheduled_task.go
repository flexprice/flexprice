package dto

import (
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/flexprice/flexprice/internal/domain/scheduledtask"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
)

// CreateScheduledTaskRequest represents a request to create a scheduled task
type CreateScheduledTaskRequest struct {
	ConnectionID string `json:"connection_id,omitempty"`
	// Storage targets; excludes connection_id.
	Destinations []types.ExportDestination     `json:"destinations,omitempty"`
	Name         string                        `json:"name,omitempty"`
	EntityType   types.ScheduledTaskEntityType `json:"entity_type" binding:"required" validate:"required"`
	Interval     types.ScheduledTaskInterval   `json:"interval" binding:"required" validate:"required" enums:"hourly,daily,weekly,monthly,manual"`
	Enabled      bool                          `json:"enabled"`
	JobConfig    *types.S3JobConfig            `json:"job_config,omitempty"`
	Schedule     *types.ExportSchedule         `json:"schedule,omitempty"`
	// Report and analytics_view sources; customer_filter for allowed entity types.
	SourceConfig *types.ExportSourceConfig `json:"source_config,omitempty"`
	// Run recipients; daily, weekly, monthly, manual only.
	EmailConfig *types.ExportEmailConfig `json:"email_config,omitempty"`
	// Defaults to console.
	Origin types.ExportOrigin `json:"origin,omitempty" enums:"console,customers_page"`
	// Manual exports only; starts a run right after creation.
	RunNow bool `json:"run_now,omitempty"`
	// Window for the run_now run.
	RunWindow *ExportRunWindow `json:"run_window,omitempty"`
}

// ExportRunWindow is a custom run window.
type ExportRunWindow struct {
	StartTime time.Time `json:"start_time" validate:"required"`
	EndTime   time.Time `json:"end_time" validate:"required"`
}

const maxScheduledTaskNameLength = 120

// Validate validates the create request
func (r *CreateScheduledTaskRequest) Validate() error {
	if err := types.ValidateExportCustomerFilter(r.SourceConfig.GetCustomerFilter()); err != nil {
		return err
	}
	if cf := r.SourceConfig.GetCustomerFilter(); cf != nil {
		sourceConfig := *r.SourceConfig
		sourceConfig.CustomerFilter = scheduledtask.SanitizeCustomerFilter(cf)
		r.SourceConfig = &sourceConfig
	}

	if err := validator.ValidateRequest(r); err != nil {
		return err
	}

	if err := r.EntityType.Validate(); err != nil {
		return err
	}

	if err := r.Interval.Validate(); err != nil {
		return err
	}

	if len(r.Name) > maxScheduledTaskNameLength {
		return ierr.NewError("name is too long").
			WithHint("Name must be at most 120 characters").
			Mark(ierr.ErrValidation)
	}

	if err := scheduledtask.ValidateExportSchedule(r.Interval, r.Schedule, clock.Now()); err != nil {
		return err
	}

	if err := scheduledtask.ValidateSourceConfig(r.EntityType, r.SourceConfig); err != nil {
		return err
	}

	if err := r.validateOriginAndRun(); err != nil {
		return err
	}

	if scheduledtask.IsReportSource(r.EntityType) {
		if err := r.validateReportSource(); err != nil {
			return err
		}
	}

	if r.ConnectionID != "" && len(r.Destinations) > 0 {
		return ierr.NewError("connection_id and destinations are mutually exclusive").
			WithHint("Send destinations, or connection_id with job_config").
			Mark(ierr.ErrValidation)
	}

	if r.ConnectionID != "" {
		if r.JobConfig == nil {
			return ierr.NewError("job_config is required").
				WithHint("Provide job_config when connection_id is set").
				Mark(ierr.ErrValidation)
		}
		return nil
	}

	if jc := r.JobConfig; jc != nil {
		if jc.Bucket != "" || jc.Region != "" || jc.KeyPrefix != "" || jc.EndpointURL != "" ||
			jc.UsePathStyle || jc.Encryption != "" || jc.Provider != "" {
			return ierr.NewError("job_config storage fields are set by Flexprice when no connection_id is given").
				WithHint("Only export_metadata_fields and compression may be set. When using destinations, put bucket, region and key_prefix inside each destination.").
				Mark(ierr.ErrValidation)
		}
		if err := jc.Compression.Validate(); err != nil {
			return err
		}
	}

	return nil
}

func (r *CreateScheduledTaskRequest) validateOriginAndRun() error {
	if err := r.Origin.Validate(); err != nil {
		return err
	}
	if r.EntityType == types.ScheduledTaskEntityTypeCustomers {
		switch r.Interval {
		case types.ScheduledTaskIntervalManual, types.ScheduledTaskIntervalDaily,
			types.ScheduledTaskIntervalWeekly, types.ScheduledTaskIntervalMonthly:
		default:
			return ierr.NewErrorf("customers exports can't run %s", r.Interval).
				WithHint("Customer list exports run daily, weekly, monthly or manually.").
				Mark(ierr.ErrValidation)
		}
	}
	if cf := r.SourceConfig.GetCustomerFilter(); cf != nil {
		if r.Origin != types.ExportOriginCustomersPage {
			return ierr.NewError("customer_filter not allowed").
				WithHint("customer_filter is only for exports created from the customers page").
				Mark(ierr.ErrValidation)
		}
		if err := cf.Validate(); err != nil {
			return err
		}
	} else if r.Origin == types.ExportOriginCustomersPage {
		return ierr.NewError("customer_filter required").
			WithHint("Exports created from the customers page need a customer_filter").
			Mark(ierr.ErrValidation)
	}
	if r.RunNow && r.Interval != types.ScheduledTaskIntervalManual {
		return ierr.NewError("run_now requires a manual export").
			WithHint("run_now is only for manual exports").
			Mark(ierr.ErrValidation)
	}
	if r.RunNow && !r.Enabled {
		return ierr.NewError("run_now requires an enabled export").
			WithHint("Turn the export on to run it now.").
			Mark(ierr.ErrValidation)
	}
	if r.RunWindow != nil {
		if !r.RunNow {
			return ierr.NewError("run_window requires run_now").
				WithHint("run_window is only used together with run_now").
				Mark(ierr.ErrValidation)
		}
		window := r.ForceRunRequest()
		return window.Validate()
	}
	return nil
}

// ForceRunRequest is the run_now window as a force run request.
func (r *CreateScheduledTaskRequest) ForceRunRequest() TriggerForceRunRequest {
	if r.RunWindow == nil {
		return TriggerForceRunRequest{}
	}
	return TriggerForceRunRequest{StartTime: &r.RunWindow.StartTime, EndTime: &r.RunWindow.EndTime}
}

func (r *CreateScheduledTaskRequest) validateReportSource() error {
	switch r.Interval {
	case types.ScheduledTaskIntervalDaily, types.ScheduledTaskIntervalWeekly, types.ScheduledTaskIntervalMonthly:
		if r.Schedule == nil {
			return ierr.NewError("schedule is required").
				WithHint("Scheduled report exports require a schedule").
				Mark(ierr.ErrValidation)
		}
	case types.ScheduledTaskIntervalManual:
	default:
		return ierr.NewError("invalid interval for report export").
			WithHint("Use daily, weekly, monthly or manual").
			Mark(ierr.ErrValidation)
	}
	if r.JobConfig != nil && len(r.JobConfig.ExportMetadataFields) > 0 {
		return ierr.NewError("export_metadata_fields not supported").
			WithHint("Report exports do not take metadata fields").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// UpdateScheduledTaskRequest represents a request to update a scheduled task
type UpdateScheduledTaskRequest struct {
	Enabled  *bool                 `json:"enabled,omitempty"`
	Name     *string               `json:"name,omitempty"`
	Schedule *types.ExportSchedule `json:"schedule,omitempty"`
	// Absent keeps; empty clears; daily/weekly/monthly/manual only.
	EmailConfig *types.ExportEmailConfig `json:"email_config,omitempty"`
	// Nil keeps; empty uses Flexprice storage.
	Destinations *[]types.ExportDestination `json:"destinations,omitempty"`
}

// Validate validates the update request
func (r *UpdateScheduledTaskRequest) Validate() error {
	if r.Enabled == nil && r.Name == nil && r.Schedule == nil && r.EmailConfig == nil && r.Destinations == nil {
		return ierr.NewError("no fields to update").
			WithHint("Provide enabled, name, schedule, email_config or destinations").
			Mark(ierr.ErrValidation)
	}
	if r.Name != nil && len(*r.Name) > maxScheduledTaskNameLength {
		return ierr.NewError("name is too long").
			WithHint("Name must be at most 120 characters").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// ExportEmailCapability describes email delivery support.
type ExportEmailCapability struct {
	Available     bool `json:"available"`
	MaxRecipients int  `json:"max_recipients"`
}

// ScheduledTaskCapabilitiesResponse lists export delivery capabilities.
type ScheduledTaskCapabilitiesResponse struct {
	Email ExportEmailCapability `json:"email"`
	// CustomerFilter is true when customer_filter exports are enabled.
	CustomerFilter bool `json:"customer_filter"`
	// MultiDestination enables several destinations.
	MultiDestination bool `json:"multi_destination"`
}

// ScheduledTaskResponse represents a scheduled task response
type ScheduledTaskResponse struct {
	ID            string                        `json:"id"`
	TenantID      string                        `json:"tenant_id"`
	EnvironmentID string                        `json:"environment_id"`
	ConnectionID  string                        `json:"connection_id"`
	Destinations  []types.ExportDestination     `json:"destinations"`
	EntityType    types.ScheduledTaskEntityType `json:"entity_type"`
	Interval      types.ScheduledTaskInterval   `json:"interval" enums:"hourly,daily,weekly,monthly,manual"`
	Enabled       bool                          `json:"enabled"`
	JobConfig     *types.S3JobConfig            `json:"job_config"`
	Name          string                        `json:"name,omitempty"`
	ManagedCopy   bool                          `json:"managed_copy,omitempty"`
	Schedule      *types.ExportSchedule         `json:"schedule,omitempty"`
	SourceConfig  *types.ExportSourceConfig     `json:"source_config,omitempty"`
	EmailConfig   *types.ExportEmailConfig      `json:"email_config,omitempty"`
	Origin        types.ExportOrigin            `json:"origin" enums:"console,customers_page"`
	Status        string                        `json:"status"`
	CreatedAt     time.Time                     `json:"created_at"`
	UpdatedAt     time.Time                     `json:"updated_at"`
	// Set on create when run_now started a run.
	Run *TriggerForceRunResponse `json:"run,omitempty"`
}

// ListScheduledTasksResponse represents a list of scheduled tasks
type ListScheduledTasksResponse = types.ListResponse[*ScheduledTaskResponse] // @name ListScheduledTasksResponse

// ToScheduledTaskResponse converts a domain scheduled task to a response
func ToScheduledTaskResponse(task *scheduledtask.ScheduledTask) *ScheduledTaskResponse {
	return &ScheduledTaskResponse{
		ID:            task.ID,
		TenantID:      task.TenantID,
		EnvironmentID: task.EnvironmentID,
		ConnectionID:  task.ConnectionID,
		Destinations:  append([]types.ExportDestination{}, task.ResolvedDestinations()...),
		EntityType:    task.EntityType,
		Interval:      task.Interval,
		Enabled:       task.Enabled,
		JobConfig:     responseJobConfig(task),
		Name:          task.Name,
		ManagedCopy:   task.IsManagedCopy(),
		Schedule:      task.Schedule,
		SourceConfig:  task.SourceConfig,
		EmailConfig:   task.EmailConfig,
		Origin:        task.Origin,
		Status:        string(task.Status),
		CreatedAt:     task.CreatedAt,
		UpdatedAt:     task.UpdatedAt,
	}
}

// responseJobConfig hides Flexprice storage from managed exports.
func responseJobConfig(task *scheduledtask.ScheduledTask) *types.S3JobConfig {
	if !task.IsManagedCopy() || task.JobConfig == nil {
		return task.JobConfig
	}
	return &types.S3JobConfig{
		Compression:          task.JobConfig.Compression,
		ExportMetadataFields: task.JobConfig.ExportMetadataFields,
	}
}

// ToScheduledTaskListResponse converts domain scheduled tasks to a list response
func ToScheduledTaskListResponse(tasks []*scheduledtask.ScheduledTask, pagination types.PaginationResponse) *ListScheduledTasksResponse {
	responses := make([]*ScheduledTaskResponse, 0, len(tasks))
	for _, task := range tasks {
		responses = append(responses, ToScheduledTaskResponse(task))
	}

	return &ListScheduledTasksResponse{
		Items:      responses,
		Pagination: pagination,
	}
}

// ToCreateScheduledTaskInput converts request to domain input
func (r *CreateScheduledTaskRequest) ToCreateInput() *types.CreateScheduledTaskInput {
	enabled := r.Enabled // default will be handled by service if needed
	return &types.CreateScheduledTaskInput{
		ConnectionID: r.ConnectionID,
		EntityType:   r.EntityType,
		Interval:     r.Interval,
		Enabled:      enabled,
		JobConfig:    r.JobConfig,
	}
}

// TriggerForceRunRequest represents the request to trigger a force run
type TriggerForceRunRequest struct {
	StartTime *time.Time `json:"start_time,omitempty" validate:"omitempty"`
	EndTime   *time.Time `json:"end_time,omitempty" validate:"omitempty"`
	// Limits a wallet_ledger export to these customers; empty means every customer.
	CustomerExternalIDs []string `json:"customer_external_ids,omitempty" validate:"omitempty,max=100,dive,required"`
}

// Validate validates the force run request
func (r *TriggerForceRunRequest) Validate() error {
	if err := validator.ValidateRequest(r); err != nil {
		return err
	}

	// If only one is provided, return error
	if (r.StartTime != nil && r.EndTime == nil) || (r.StartTime == nil && r.EndTime != nil) {
		return ierr.NewError("both start_time and end_time must be provided together").
			WithHint("Please provide both start_time and end_time, or neither for automatic calculation").
			Mark(ierr.ErrValidation)
	}

	// If both are provided, validate the time range
	if r.StartTime != nil && r.EndTime != nil {
		if r.EndTime.Before(*r.StartTime) || r.EndTime.Equal(*r.StartTime) {
			return ierr.NewError("end_time must be after start_time").
				WithHint("End time must be after start time").
				WithReportableDetails(map[string]interface{}{
					"start_time": r.StartTime.Format(time.RFC3339),
					"end_time":   r.EndTime.Format(time.RFC3339),
				}).
				Mark(ierr.ErrValidation)
		}

		// Validate that end time is not in the future
		now := clock.Now()
		if r.EndTime.After(now) {
			return ierr.NewError("end_time cannot be in the future").
				WithHint("End time must be in the past or present").
				WithReportableDetails(map[string]interface{}{
					"end_time": r.EndTime.Format(time.RFC3339),
					"now":      now.Format(time.RFC3339),
				}).
				Mark(ierr.ErrValidation)
		}

		// Optional: Add maximum time range validation (e.g., max 1 year)
		duration := r.EndTime.Sub(*r.StartTime)
		maxDuration := 365 * 24 * time.Hour // 1 year
		if duration > maxDuration {
			return ierr.NewError("time range cannot exceed 1 year").
				WithHint("Maximum allowed time range is 1 year").
				WithReportableDetails(map[string]interface{}{
					"duration":     duration.String(),
					"max_duration": maxDuration.String(),
				}).
				Mark(ierr.ErrValidation)
		}
	}

	return nil
}

// TriggerForceRunResponse represents the response from force run trigger
type TriggerForceRunResponse struct {
	WorkflowID string `json:"workflow_id"`
	Message    string `json:"message"`
	// Omitted when the run computes its own window.
	StartTime *time.Time `json:"start_time,omitempty"`
	EndTime   *time.Time `json:"end_time,omitempty"`
	Mode      string     `json:"mode"` // "custom" or "automatic"
}

// ExportRequest represents an export request
type ExportRequest struct {
	EntityType   types.ScheduledTaskEntityType `json:"entity_type"`
	ConnectionID string                        `json:"connection_id"` // Connection ID for S3 credentials
	TenantID     string                        `json:"tenant_id"`
	EnvID        string                        `json:"env_id"`
	StartTime    time.Time                     `json:"start_time"`
	EndTime      time.Time                     `json:"end_time"`
	JobConfig    *types.S3JobConfig            `json:"job_config"` // S3 job configuration from scheduled_tasks
	// Only exports that support it read this; empty means every customer.
	CustomerExternalIDs []string `json:"customer_external_ids,omitempty"`
	// Writes to the Flexprice bucket.
	ManagedCopy bool `json:"managed_copy,omitempty"`
	// Run identifier; makes each run write a distinct object.
	TaskID       string                    `json:"task_id,omitempty"`
	SourceConfig *types.ExportSourceConfig `json:"source_config,omitempty"`
}

// ExportResponse represents the result of an export operation
type ExportResponse struct {
	EntityType    types.ScheduledTaskEntityType `json:"entity_type"`
	RecordCount   int                           `json:"record_count"`
	FileURL       string                        `json:"file_url"`
	FileSizeBytes int64                         `json:"file_size_bytes"`
	ExportedAt    time.Time                     `json:"exported_at"`
	Metadata      map[string]string             `json:"metadata,omitempty"`
}
