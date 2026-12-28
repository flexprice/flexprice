package models

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
)

// BankTransactionRematchWorkflowInput identifies the environment whose pending bank lines are rematched.
type BankTransactionRematchWorkflowInput struct {
	TenantID      string `json:"tenant_id"`
	EnvironmentID string `json:"environment_id"`
}

// WorkflowID is one run per environment, so bursts of invoice changes coalesce into it.
func (in BankTransactionRematchWorkflowInput) WorkflowID() string {
	return "bank-transaction-rematch-" + in.TenantID + "-" + in.EnvironmentID
}

func (in BankTransactionRematchWorkflowInput) Validate() error {
	if in.TenantID == "" || in.EnvironmentID == "" {
		return ierr.NewError("tenant_id and environment_id are required").
			WithHint("Name the tenant and environment to rematch").
			Mark(ierr.ErrValidation)
	}
	return nil
}
