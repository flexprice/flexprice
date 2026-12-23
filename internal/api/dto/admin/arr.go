package admin

import (
	"strings"
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
)

// StartARRBackfillRequest targets a single environment when tenant_id and environment_id are set,
// or all ARR-enabled environments when omitted.
type StartARRBackfillRequest struct {
	TenantID      string `json:"tenant_id,omitempty"`
	EnvironmentID string `json:"environment_id,omitempty"`
	Force         bool   `json:"force,omitempty"`
}

func (r *StartARRBackfillRequest) Validate() error {
	if r == nil {
		return nil
	}
	r.TenantID = strings.TrimSpace(r.TenantID)
	r.EnvironmentID = strings.TrimSpace(r.EnvironmentID)
	if (r.TenantID == "") != (r.EnvironmentID == "") {
		return ierr.NewError("tenant_id and environment_id must be provided together").
			WithHint("Provide both tenant_id and environment_id, or omit both to backfill all enabled environments").
			Mark(ierr.ErrValidation)
	}
	if r.TenantID == "" && r.Force {
		return ierr.NewError("force is only allowed for a single environment").
			WithHint("Specify tenant_id and environment_id when setting force=true").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// ARRBackfillEnvironmentResult reports the outcome for one environment in an admin backfill call.
type ARRBackfillEnvironmentResult struct {
	TenantID      string `json:"tenant_id"`
	EnvironmentID string `json:"environment_id"`
	WorkflowID    string `json:"workflow_id,omitempty"`
	Status        string `json:"status"`
	Error         string `json:"error,omitempty"`
}

// StartARRBackfillResponse summarizes an admin ARR backfill trigger.
type StartARRBackfillResponse struct {
	WorkflowID string                         `json:"workflow_id,omitempty"`
	Started    int                            `json:"started"`
	Skipped    int                            `json:"skipped"`
	Failed     int                            `json:"failed"`
	Items      []ARRBackfillEnvironmentResult `json:"items"`
}

// WorkflowRun reports the state of a background admin job running on Temporal.
type WorkflowRun struct {
	WorkflowID string       `json:"workflow_id"`
	RunID      string       `json:"run_id"`
	Status     ReplayStatus `json:"status"`
	Attempt    int32        `json:"attempt,omitempty"`
	LastError  string       `json:"last_error,omitempty"`
	StartedAt  *time.Time   `json:"started_at,omitempty"`
	ClosedAt   *time.Time   `json:"closed_at,omitempty"`
}
