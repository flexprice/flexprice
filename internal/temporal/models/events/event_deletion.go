package models

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
)

type EventDeletionWorkflowInput struct {
	TenantID      string `json:"tenant_id"`
	EnvironmentID string `json:"environment_id"`
	UserID        string `json:"user_id"`
	RequestID     string `json:"request_id"`
}

func (i *EventDeletionWorkflowInput) Validate() error {
	if i.TenantID == "" {
		return ierr.NewError("tenant_id is required").
			WithHint("Tenant ID is required").
			Mark(ierr.ErrValidation)
	}

	if i.EnvironmentID == "" {
		return ierr.NewError("environment_id is required").
			WithHint("Environment ID is required").
			Mark(ierr.ErrValidation)
	}

	if i.RequestID == "" {
		return ierr.NewError("request_id is required").
			WithHint("Request ID is required").
			Mark(ierr.ErrValidation)
	}

	return nil
}

type EventDeletionSchedulerWorkflowInput struct{}

type EventDeletionPending struct {
	Deletions []EventDeletionWorkflowInput `json:"deletions"`
	Rechecks  []EventDeletionWorkflowInput `json:"rechecks"`
}
