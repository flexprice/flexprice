package nylas

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"

	ierr "github.com/flexprice/flexprice/internal/errors"
)

type WebhookType string

const (
	WebhookMessageCreated          WebhookType = "message.created"
	WebhookMessageCreatedTruncated WebhookType = "message.created.truncated"
	// A message the mailbox sends can sit in Outbox first; its move to Sent arrives as an update.
	WebhookMessageUpdated          WebhookType = "message.updated"
	WebhookMessageUpdatedTruncated WebhookType = "message.updated.truncated"
	WebhookGrantExpired            WebhookType = "grant.expired"
	WebhookGrantDeleted            WebhookType = "grant.deleted"
)

func (t WebhookType) IsMessage() bool {
	switch t {
	case WebhookMessageCreated, WebhookMessageCreatedTruncated, WebhookMessageUpdated, WebhookMessageUpdatedTruncated:
		return true
	}

	return false
}

func (t WebhookType) IsGrant() bool {
	return t == WebhookGrantExpired || t == WebhookGrantDeleted
}

func (t WebhookType) Updated() bool {
	return t == WebhookMessageUpdated || t == WebhookMessageUpdatedTruncated
}

// Truncated notifications leave the body out; it is read with GetMessage.
func (t WebhookType) Truncated() bool {
	return t == WebhookMessageCreatedTruncated || t == WebhookMessageUpdatedTruncated
}

func ReadWebhook(body []byte, header http.Header, secret string) (WebhookEvent, error) {
	var event WebhookEvent

	if !VerifyWebhookSignature(body, header.Get("X-Nylas-Signature"), secret) {
		return event, ierr.NewError("invalid Nylas webhook signature").
			WithHint("The webhook signature does not match the configured secret").
			Mark(ierr.ErrPermissionDenied)
	}

	if err := json.Unmarshal(body, &event); err != nil {
		return event, ierr.WithError(err).WithHint("Invalid Nylas webhook payload").Mark(ierr.ErrValidation)
	}

	return event, nil
}

func DecodeWebhook[T MessageWebhook | GrantWebhook](body []byte) (T, error) {
	var event T
	if err := json.Unmarshal(body, &event); err != nil {
		return event, ierr.WithError(err).WithHint("Invalid Nylas webhook payload").Mark(ierr.ErrValidation)
	}

	return event, nil
}

// VerifyWebhookSignature checks the hex HMAC-SHA256 Nylas puts in X-Nylas-Signature over the raw body.
func VerifyWebhookSignature(body []byte, signature, secret string) bool {
	if secret == "" || signature == "" {
		return false
	}

	got, err := hex.DecodeString(strings.TrimSpace(signature))
	if err != nil {
		return false
	}

	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)

	return hmac.Equal(got, mac.Sum(nil))
}
