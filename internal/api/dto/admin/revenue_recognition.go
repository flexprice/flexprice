package admin

import (
	"strings"

	ierr "github.com/flexprice/flexprice/internal/errors"
)

// StartRevenueRecognitionBackfillRequest names the environment to rebuild from history, or every enabled one when empty.
type StartRevenueRecognitionBackfillRequest struct {
	TenantID      string `json:"tenant_id,omitempty"`
	EnvironmentID string `json:"environment_id,omitempty"`
}

func (r *StartRevenueRecognitionBackfillRequest) Validate() error {
	if r == nil {
		return ierr.NewError("request is required").Mark(ierr.ErrValidation)
	}
	r.TenantID, r.EnvironmentID = strings.TrimSpace(r.TenantID), strings.TrimSpace(r.EnvironmentID)
	if (r.TenantID == "") != (r.EnvironmentID == "") {
		return ierr.NewError("tenant_id and environment_id must be provided together").
			WithHint("Provide both, or neither to rebuild every enabled environment").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// StartRevenueRecognitionRunRequest starts a recognition run: every enabled environment, one tenant's, or one environment.
type StartRevenueRecognitionRunRequest struct {
	TenantID      string `json:"tenant_id"`
	EnvironmentID string `json:"environment_id"`
}

func (r *StartRevenueRecognitionRunRequest) Validate() error {
	if r == nil {
		return ierr.NewError("request is required").Mark(ierr.ErrValidation)
	}
	r.TenantID, r.EnvironmentID = strings.TrimSpace(r.TenantID), strings.TrimSpace(r.EnvironmentID)
	if r.EnvironmentID != "" && r.TenantID == "" {
		return ierr.NewError("tenant_id is required with environment_id").
			WithHint("Provide the tenant the environment belongs to").
			Mark(ierr.ErrValidation)
	}
	return nil
}
