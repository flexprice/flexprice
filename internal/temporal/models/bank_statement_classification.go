package models

import ierr "github.com/flexprice/flexprice/internal/errors"

// BankStatementClassificationWorkflowInput names the statement file whose new lines get suggestions.
type BankStatementClassificationWorkflowInput struct {
	FileSHA256    string `json:"file_sha256"`
	TenantID      string `json:"tenant_id"`
	EnvironmentID string `json:"environment_id"`
	UserID        string `json:"user_id"`
}

func (input *BankStatementClassificationWorkflowInput) Validate() error {
	if input.FileSHA256 == "" || input.TenantID == "" || input.EnvironmentID == "" {
		return ierr.NewError("file_sha256, tenant_id and environment_id are required").
			WithHint("Name the statement file and its tenant and environment").
			Mark(ierr.ErrValidation)
	}
	return nil
}
