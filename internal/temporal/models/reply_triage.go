package models

import ierr "github.com/flexprice/flexprice/internal/errors"

// ReplyTriageWorkflowInput names the customer reply Ferry reads.
type ReplyTriageWorkflowInput struct {
	EmailLogID    string `json:"email_log_id"`
	TenantID      string `json:"tenant_id"`
	EnvironmentID string `json:"environment_id"`
}

func (input *ReplyTriageWorkflowInput) Validate() error {
	if input.EmailLogID == "" || input.TenantID == "" || input.EnvironmentID == "" {
		return ierr.NewError("email_log_id, tenant_id and environment_id are required").
			WithHint("Name the reply and its tenant and environment").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// WorkflowID is one per reply, so a redelivered message starts no second read.
func (input *ReplyTriageWorkflowInput) WorkflowID() string {
	return "reply-triage:" + input.EmailLogID
}
