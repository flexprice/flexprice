package models

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
)

// BankTransactionRematchSignal carries the id of a finalized or voided invoice to its environment's rematch run.
const BankTransactionRematchSignal = "invoice_changed"

// BankTransactionRematchWorkflowInput rematches the pending bank lines of the customers whose invoices changed. The
// signal-with-start that opens a run leaves InvoiceIDs empty; a run that continues as new carries the ids not yet run.
type BankTransactionRematchWorkflowInput struct {
	TenantID      string   `json:"tenant_id"`
	EnvironmentID string   `json:"environment_id"`
	InvoiceIDs    []string `json:"invoice_ids,omitempty"`
}

// WorkflowID is one run per environment, so a burst of invoice changes gathers into it.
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
