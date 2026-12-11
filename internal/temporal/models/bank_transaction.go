package models

import (
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
)

// BankStatementClassificationPrefix starts the workflow ID of a statement file's classification.
const BankStatementClassificationPrefix = "bank-statement-classification-"

// Memo keys a statement file's classification run carries, read back by its progress.
const (
	BankStatementMemoStartedAt = "started_at"
	BankStatementMemoLines     = "lines"
)

// BankStatementClassificationWorkflowInput classifies one statement file's PENDING lines: those not yet classified, and
// those this run classified since StartedAt. Lines is how many the run classifies, for the progress ETA.
type BankStatementClassificationWorkflowInput struct {
	TenantID      string    `json:"tenant_id"`
	EnvironmentID string    `json:"environment_id"`
	UserID        string    `json:"user_id"`
	FileSHA256    string    `json:"file_sha256"`
	StartedAt     time.Time `json:"started_at"`
	Lines         int       `json:"lines"`
}

// WorkflowID is one run per file: a second start while it runs joins it.
// e.g. bank-statement-classification-tenant_1-env_1-9f86d0…
func (in BankStatementClassificationWorkflowInput) WorkflowID() string {
	return BankStatementClassificationWorkflowID(in.TenantID, in.EnvironmentID, in.FileSHA256)
}

// BankStatementClassificationWorkflowID is the workflow ID of a file's classification in a tenant and environment.
func BankStatementClassificationWorkflowID(tenantID, environmentID, fileSHA256 string) string {
	return BankStatementClassificationPrefix + tenantID + "-" + environmentID + "-" + fileSHA256
}

func (in BankStatementClassificationWorkflowInput) Validate() error {
	if in.TenantID == "" || in.EnvironmentID == "" {
		return ierr.NewError("tenant_id and environment_id are required").Mark(ierr.ErrValidation)
	}
	if in.FileSHA256 == "" {
		return ierr.NewError("file_sha256 is required").Mark(ierr.ErrValidation)
	}
	if in.StartedAt.IsZero() {
		return ierr.NewError("started_at is required").Mark(ierr.ErrValidation)
	}
	return nil
}

// IdentifyBankStatementCustomersResult is how many lines one batch asked the AI about; zero when none are left.
type IdentifyBankStatementCustomersResult struct {
	Identified int `json:"identified"`
}
