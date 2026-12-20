package dto

type EmailSender struct {
	ID           string `json:"id"`
	Provider     string `json:"provider"`
	EmailAddress string `json:"email_address"`
	DisplayName  string `json:"display_name,omitempty"`
	Purpose      string `json:"purpose"`
	Status       string `json:"status"`
	IsDefault    bool   `json:"is_default"`
}

type ListEmailSendersResponse struct {
	Senders []EmailSender `json:"senders"`
}

type StartEmailSenderOAuthRequest struct {
	Provider string `json:"provider" binding:"required,oneof=google microsoft"`
	ReturnTo string `json:"return_to" binding:"required,oneof=settings integrations"`
}

type StartEmailSenderOAuthResponse struct {
	AuthorizationURL string `json:"authorization_url"`
}

type UpdateEmailSenderRequest struct {
	Purpose   string `json:"purpose,omitempty"`
	IsDefault *bool  `json:"is_default,omitempty"`
}

type SendEmailThreadReplyRequest struct {
	BodyText string `json:"body_text" binding:"required,max=50000"`
	// IdempotencyKey is stable across retries of one reply; the Idempotency-Key header may carry it instead.
	IdempotencyKey string `json:"idempotency_key,omitempty" binding:"omitempty,max=128"`
}

// CompleteEmailSenderOAuthRequest carries the code and state Nylas returned to the console.
type CompleteEmailSenderOAuthRequest struct {
	Code  string `json:"code" binding:"required,max=2048"`
	State string `json:"state" binding:"required,max=4096"`
}

// CompleteEmailSenderOAuthResponse says whether the mailbox was newly connected or already was.
type CompleteEmailSenderOAuthResponse struct {
	Result string `json:"result"`
}
