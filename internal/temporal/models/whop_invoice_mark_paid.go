package models

// WhopInvoiceMarkPaidWorkflowInput contains the input for the Whop mark-paid workflow
type WhopInvoiceMarkPaidWorkflowInput struct {
	InvoiceID     string `json:"invoice_id"`
	TenantID      string `json:"tenant_id"`
	EnvironmentID string `json:"environment_id"`
}

func (input *WhopInvoiceMarkPaidWorkflowInput) Validate() error {
	return validateSyncWorkflowInput("invoice_id", "InvoiceID", input.InvoiceID, input.TenantID, input.EnvironmentID)
}
