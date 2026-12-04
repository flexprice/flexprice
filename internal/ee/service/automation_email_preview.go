package service

import (
	"context"
	"github.com/flexprice/flexprice/internal/email/render"
	"github.com/flexprice/flexprice/internal/types"
	"strings"
	"unicode/utf8"
)

// EmailPreview renders unsaved copy without saving a revision, queuing mail or contacting a provider.
func (s *automationService) EmailPreview(ctx context.Context, id, subject, body string) (render.Content, error) {
	if _, err := s.Get(ctx, id); err != nil {
		return render.Content{}, err
	}
	if utf8.RuneCountInString(subject) > 255 || len(body) > 100000 {
		return render.Content{}, automationInvalid("email preview exceeds size limits")
	}
	if strings.TrimSpace(subject) == "" || strings.TrimSpace(body) == "" {
		return render.Content{}, automationInvalid("subject and body are required")
	}
	merchant, err := s.TenantRepo.GetByID(ctx, types.GetTenantID(ctx))
	if err != nil {
		return render.Content{}, err
	}
	return render.SamplePaymentReminder(subject, body, merchant.Name, merchant.BillingDetails.ReplyToEmail())
}
