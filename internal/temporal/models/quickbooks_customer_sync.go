package models

type QuickBooksCustomerSyncWorkflowInput struct {
	CustomerID    string `json:"customer_id"`
	TenantID      string `json:"tenant_id"`
	EnvironmentID string `json:"environment_id"`
}

func (input *QuickBooksCustomerSyncWorkflowInput) Validate() error {
	return validateSyncWorkflowInput("customer_id", "CustomerID", input.CustomerID, input.TenantID, input.EnvironmentID)
}
