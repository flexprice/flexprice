package models

// RevenueRecognitionInput is a run's scope: everything, a tenant, an environment, or one contract or customer in it.
type RevenueRecognitionInput struct {
	TenantID      string `json:"tenant_id,omitempty"`
	EnvironmentID string `json:"environment_id,omitempty"`
	ContractID    string `json:"contract_id,omitempty"`
	CustomerID    string `json:"customer_id,omitempty"`
}

// RevenueRecognitionRunPrefix starts every recognition run's workflow ID; the environment follows, so one run per scope
// runs at a time.
const RevenueRecognitionRunPrefix = "revenue-recognition-run-"

// RunWorkflowID is the run's workflow ID for its scope.
// e.g. revenue-recognition-run-env_1, or …-contract-contract_7 for one contract
func (in RevenueRecognitionInput) RunWorkflowID() string {
	id := RevenueRecognitionRunPrefix + in.EnvironmentID
	switch {
	case in.ContractID != "":
		id += "-contract-" + in.ContractID
	case in.CustomerID != "":
		id += "-customer-" + in.CustomerID
	}
	return id
}

// RevenueRecognitionBackfillInput names the one environment RevenueRecognitionBackfillWorkflow rebuilds.
type RevenueRecognitionBackfillInput struct {
	TenantID      string `json:"tenant_id"`
	EnvironmentID string `json:"environment_id"`
}

// WorkflowID is the same for every rebuild of an environment, so one runs at a time.
func (in RevenueRecognitionBackfillInput) WorkflowID() string {
	return "revenue-recognition-backfill-" + in.EnvironmentID
}

// BackfillRevenueActivityInput is the environment whose contracts and POBs to sync.
type BackfillRevenueActivityInput struct {
	TenantID      string `json:"tenant_id"`
	EnvironmentID string `json:"environment_id"`
}
