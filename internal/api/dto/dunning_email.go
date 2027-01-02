package dto

import "github.com/flexprice/flexprice/internal/types"

// StartMailboxOAuthRequest names the provider whose sign-in connects the mailbox.
type StartMailboxOAuthRequest struct {
	Provider types.MailboxProvider `json:"provider" binding:"required,oneof=google microsoft"`
}

// StartMailboxOAuthResponse is the provider sign-in URL the console opens.
type StartMailboxOAuthResponse struct {
	AuthorizationURL string `json:"authorization_url"`
}

type SendEmailThreadReplyRequest struct {
	BodyText string `json:"body_text" binding:"required,max=50000"`
	// IdempotencyKey is stable across retries of one reply; the Idempotency-Key header may carry it instead.
	IdempotencyKey string `json:"idempotency_key,omitempty" binding:"omitempty,max=128"`
}

// CompleteMailboxOAuthRequest carries the code and state Nylas returned to the console.
type CompleteMailboxOAuthRequest struct {
	Code  string `json:"code" binding:"required,max=2048"`
	State string `json:"state" binding:"required,max=4096"`
}

// CompleteMailboxOAuthResponse says whether the mailbox was newly connected or already was.
type CompleteMailboxOAuthResponse struct {
	Result types.MailboxConnectResult `json:"result"`
}
