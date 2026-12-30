package models

// PaddleInvoicePullSyncWorkflowInput contains the input for the Paddle invoice pull sync workflow.
type PaddleInvoicePullSyncWorkflowInput struct {
	InvoiceID     string `json:"invoice_id"`
	TenantID      string `json:"tenant_id"`
	EnvironmentID string `json:"environment_id"`
}

// Validate validates the workflow input.
func (input *PaddleInvoicePullSyncWorkflowInput) Validate() error {
	return validateSyncWorkflowInput("invoice_id", "InvoiceID", input.InvoiceID, input.TenantID, input.EnvironmentID)
}
