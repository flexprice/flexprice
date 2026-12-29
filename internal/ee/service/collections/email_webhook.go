package collections

import (
	"context"
	"net/http"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/nylas"
)

// HandleNylasWebhook records a message the mailbox sent or received, or marks the mailboxes of an expired or deleted
// grant for reconnection.
func (s *reminderService) HandleNylasWebhook(ctx context.Context, body []byte, header http.Header) error {
	event, err := nylas.ReadWebhook(body, header, s.Config.Email.Nylas.WebhookSecret)
	if err != nil {
		return err
	}

	switch {
	case event.Type.IsMessage():
		msg, err := nylas.DecodeWebhook[nylas.MessageWebhook](body)
		if err != nil {
			return err
		}

		return s.recordNylasMessage(ctx, &msg.Data.Object, event.Type.Truncated(), event.Type.Updated())
	case event.Type.IsGrant():
		grant, err := nylas.DecodeWebhook[nylas.GrantWebhook](body)
		if err != nil {
			return err
		}

		expiredAt := clock.Now()
		if grant.Time > 0 {
			expiredAt = time.Unix(grant.Time, 0).UTC()
		}

		return s.Mailboxes.MarkGrantDisconnected(ctx, grant.Data.Object.GrantID, expiredAt)
	}

	return nil
}
