package models

// MoyasarInvoiceSyncWorkflowInput contains the input for the Moyasar invoice sync workflow
type MoyasarInvoiceSyncWorkflowInput struct {
	InvoiceID     string `json:"invoice_id"`
	CustomerID    string `json:"customer_id"`
	TenantID      string `json:"tenant_id"`
	EnvironmentID string `json:"environment_id"`
}

// Validate validates the workflow input
func (input *MoyasarInvoiceSyncWorkflowInput) Validate() error {
	return validateSyncWorkflowInput("invoice_id", "InvoiceID", input.InvoiceID, input.TenantID, input.EnvironmentID)
}
