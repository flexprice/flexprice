package models

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
)

// StripeInvoiceSyncWorkflowInput contains the input for the Stripe invoice sync workflow
type StripeInvoiceSyncWorkflowInput struct {
	InvoiceID        string `json:"invoice_id"`
	CustomerID       string `json:"customer_id"`
	CollectionMethod string `json:"collection_method,omitempty"`
	TenantID         string `json:"tenant_id"`
	EnvironmentID    string `json:"environment_id"`
}

// Validate validates the workflow input
func (input *StripeInvoiceSyncWorkflowInput) Validate() error {
	return validateSyncWorkflowInput("invoice_id", "InvoiceID", input.InvoiceID, input.TenantID, input.EnvironmentID)
}

func validateSyncWorkflowInput(idField, idLabel, id, tenantID, environmentID string) error {
	if id == "" {
		return ierr.NewError(idField + " is required").
			WithHint(idLabel + " must not be empty").
			Mark(ierr.ErrValidation)
	}
	if tenantID == "" {
		return ierr.NewError("tenant_id is required").
			WithHint("TenantID must not be empty").
			Mark(ierr.ErrValidation)
	}
	if environmentID == "" {
		return ierr.NewError("environment_id is required").
			WithHint("EnvironmentID must not be empty").
			Mark(ierr.ErrValidation)
	}
	return nil
}
