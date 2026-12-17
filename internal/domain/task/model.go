package task

import (
	"encoding/json"
	"time"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/types"
)

// MetadataKeyDeliveries holds an export run's per-destination results.
const MetadataKeyDeliveries = "deliveries"

type Task struct {
	ID                string                 `json:"id"`
	TaskType          types.TaskType         `json:"task_type"`
	EntityType        types.EntityType       `json:"entity_type"`
	ScheduledTaskID   string                 `json:"scheduled_task_id,omitempty"`
	WorkflowID        *string                `json:"workflow_id,omitempty"`
	FileURL           string                 `json:"file_url"`
	FileName          *string                `json:"file_name,omitempty"`
	FileType          types.FileType         `json:"file_type"`
	TaskStatus        types.TaskStatus       `json:"task_status"`
	TotalRecords      *int                   `json:"total_records"`
	ProcessedRecords  int                    `json:"processed_records"`
	SuccessfulRecords int                    `json:"successful_records"`
	FailedRecords     int                    `json:"failed_records"`
	ErrorSummary      *string                `json:"error_summary"`
	Metadata          map[string]interface{} `json:"metadata"`
	StartedAt         *time.Time             `json:"started_at"`
	CompletedAt       *time.Time             `json:"completed_at"`
	FailedAt          *time.Time             `json:"failed_at"`
	EnvironmentID     string                 `json:"environment_id"`
	types.BaseModel
}

// Deliveries returns the recorded export deliveries, nil when absent or unreadable.
func (t *Task) Deliveries() []types.ExportDelivery {
	raw := t.Metadata[MetadataKeyDeliveries]
	if raw == nil {
		return nil
	}

	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil
	}

	var deliveries []types.ExportDelivery
	if err := json.Unmarshal(encoded, &deliveries); err != nil {
		return nil
	}
	return deliveries
}

// FromEnt converts ent.Task to domain Task
func FromEnt(e *ent.Task) *Task {
	if e == nil {
		return nil
	}

	return &Task{
		ID:                e.ID,
		TaskType:          types.TaskType(e.TaskType),
		EntityType:        types.EntityType(e.EntityType),
		ScheduledTaskID:   e.ScheduledTaskID,
		WorkflowID:        e.WorkflowID,
		FileURL:           e.FileURL,
		FileName:          e.FileName,
		FileType:          types.FileType(e.FileType),
		TaskStatus:        types.TaskStatus(e.TaskStatus),
		TotalRecords:      e.TotalRecords,
		ProcessedRecords:  e.ProcessedRecords,
		SuccessfulRecords: e.SuccessfulRecords,
		FailedRecords:     e.FailedRecords,
		ErrorSummary:      e.ErrorSummary,
		Metadata:          e.Metadata,
		StartedAt:         e.StartedAt,
		CompletedAt:       e.CompletedAt,
		FailedAt:          e.FailedAt,
		EnvironmentID:     e.EnvironmentID,
		BaseModel: types.BaseModel{
			TenantID:  e.TenantID,
			Status:    types.Status(e.Status),
			CreatedBy: e.CreatedBy,
			UpdatedBy: e.UpdatedBy,
			CreatedAt: e.CreatedAt,
			UpdatedAt: e.UpdatedAt,
		},
	}
}

// FromEntList converts a list of ent.Task to domain Tasks
func FromEntList(list []*ent.Task) []*Task {
	if list == nil {
		return nil
	}
	tasks := make([]*Task, len(list))
	for i, item := range list {
		tasks[i] = FromEnt(item)
	}
	return tasks
}

// Validate validates the task
func (t *Task) Validate() error {
	return nil
}
