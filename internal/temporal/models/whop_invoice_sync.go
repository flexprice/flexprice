package models

// WhopInvoiceSyncWorkflowInput contains the input for the Whop invoice sync workflow
type WhopInvoiceSyncWorkflowInput struct {
	InvoiceID     string `json:"invoice_id"`
	TenantID      string `json:"tenant_id"`
	EnvironmentID string `json:"environment_id"`
}

// Validate validates the workflow input
func (input *WhopInvoiceSyncWorkflowInput) Validate() error {
	return validateSyncWorkflowInput("invoice_id", "InvoiceID", input.InvoiceID, input.TenantID, input.EnvironmentID)
}
