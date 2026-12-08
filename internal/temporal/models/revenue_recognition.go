package models

import "time"

// RevenueRecognitionInput is the input for RevenueRecognitionWorkflow. Since overrides the billing window's start
// derived from the scheduled time, for manual reruns. TenantID and EnvironmentID, when set, limit the run to them;
// ContractID or CustomerID limit it further within the environment. Recalculate replaces non-finalized recognition
// entries of the one environment as of AsOf instead of running recognition.
type RevenueRecognitionInput struct {
	Since         *time.Time `json:"since,omitempty"`
	AsOf          *time.Time `json:"as_of,omitempty"`
	Recalculate   bool       `json:"recalculate,omitempty"`
	TenantID      string     `json:"tenant_id,omitempty"`
	EnvironmentID string     `json:"environment_id,omitempty"`
	ContractID    string     `json:"contract_id,omitempty"`
	CustomerID    string     `json:"customer_id,omitempty"`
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

// RecognizeRevenueActivityInput is one run: billing changed since Since, revenue recognized as of AsOf.
type RecognizeRevenueActivityInput struct {
	Since         time.Time `json:"since"`
	AsOf          time.Time `json:"as_of"`
	Recalculate   bool      `json:"recalculate,omitempty"`
	TenantID      string    `json:"tenant_id,omitempty"`
	EnvironmentID string    `json:"environment_id,omitempty"`
	ContractID    string    `json:"contract_id,omitempty"`
	CustomerID    string    `json:"customer_id,omitempty"`
}

// RevenueRecognitionBackfillInput names the one environment RevenueRecognitionBackfillWorkflow rebuilds.
type RevenueRecognitionBackfillInput struct {
	TenantID      string `json:"tenant_id"`
	EnvironmentID string `json:"environment_id"`
}

// BackfillRevenueActivityInput is the environment to rebuild, recognized as of AsOf.
type BackfillRevenueActivityInput struct {
	TenantID      string    `json:"tenant_id"`
	EnvironmentID string    `json:"environment_id"`
	AsOf          time.Time `json:"as_of"`
}
