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
