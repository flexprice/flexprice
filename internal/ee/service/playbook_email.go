package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/email/render"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

// Metadata keys on a Playbook message's email log.
const (
	emailMetaPlaybookBody   = "playbook_body"
	emailMetaPlaybookResult = "playbook_step_result_id"
)

// PlaybookEmail is a message a Playbook step sends, with its text rendered when it was queued.
type PlaybookEmail struct {
	EntityType types.SystemEntityType
	EntityID   string
	CustomerID string
	Recipients []string
	Subject    string
	Body       string
	// Key makes queueing idempotent: the same key returns the email already queued.
	Key      string
	ResultID string
}

func (s *emailNotificationService) QueuePlaybookEmail(ctx context.Context, m PlaybookEmail) (*emaillog.EmailLog, error) {
	existing, err := s.EmailLogRepo.GetByIdempotencyKey(ctx, m.Key)
	if err == nil {
		return existing, nil
	}
	if !ierr.IsNotFound(err) {
		return nil, err
	}
	key := m.Key
	return s.queue(ctx, outgoingEmail{
		entityType:     m.EntityType,
		entityID:       m.EntityID,
		customerID:     m.CustomerID,
		templateKey:    types.EmailTemplatePlaybookMessage,
		trigger:        types.EmailTriggerManual,
		subject:        m.Subject,
		to:             m.Recipients,
		idempotencyKey: &key,
		metadata:       types.Metadata{emailMetaPlaybookBody: m.Body, emailMetaPlaybookResult: m.ResultID},
	})
}

// composePlaybookEmail lays the queued text into the shared layout; it never rewrites the text.
func (s *emailNotificationService) composePlaybookEmail(ctx context.Context, e *emaillog.EmailLog) (*composedEmail, error) {
	body := e.Metadata[emailMetaPlaybookBody]
	if body == "" {
		return nil, ierr.NewError("playbook email has no text").
			WithHint("The message text is missing from this email").
			Mark(ierr.ErrValidation)
	}
	t, err := s.TenantRepo.GetByID(ctx, types.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	content, err := render.PaymentReminder(e.Subject, render.Reminder{
		Merchant:     t.Name,
		ContactEmail: e.ReplyTo,
		Body:         body,
	})
	if err != nil {
		return nil, err
	}
	return &composedEmail{content: content, metadata: map[string]string{}}, nil
}
