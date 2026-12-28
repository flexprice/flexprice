package dto

import "github.com/flexprice/flexprice/internal/types"

type StartEmailSenderOAuthRequest struct {
	Provider types.MailboxProvider `json:"provider" binding:"required,oneof=google microsoft"`
}

type StartEmailSenderOAuthResponse struct {
	AuthorizationURL string `json:"authorization_url"`
}

// CompleteEmailSenderOAuthRequest carries the code and state Nylas returned to the console.
type CompleteEmailSenderOAuthRequest struct {
	Code  string `json:"code" binding:"required,max=2048"`
	State string `json:"state" binding:"required,max=4096"`
}

// CompleteEmailSenderOAuthResponse says whether the mailbox was newly connected or already was.
type CompleteEmailSenderOAuthResponse struct {
	Result types.MailboxConnectResult `json:"result"`
}
