package service

import (
	"context"
	"github.com/flexprice/flexprice/internal/domain/automation"
	"github.com/flexprice/flexprice/internal/domain/tenant"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

type previewTenantRepo struct{ tenant.Repository }

func (*previewTenantRepo) GetByID(context.Context, string) (*tenant.Tenant, error) {
	return &tenant.Tenant{Name: "Tenant Billing", BillingDetails: tenant.TenantBillingDetails{HelpEmail: "help@tenant.test"}}, nil
}
func TestAutomationEmailPreviewIsScopedAndDoesNotWrite(t *testing.T) {
	ctx := reminderCtxFor("tenant_preview", "env_preview")
	f := newPlaybookFixture(t, ctx)
	p := f.params(f.reminders)
	p.AutomationRepo = &automationReviewRepo{drafts: []*automation.Definition{{ID: "mine", Configuration: automation.Configuration{}}}}
	p.TenantRepo = &previewTenantRepo{}
	s := NewAutomationService(p, nil)
	got, err := s.EmailPreview(ctx, "mine", "Invoice {{invoice}}", "Hi {{customer}},\n\nPay {{amount}}")
	require.NoError(t, err)
	require.Contains(t, got.HTML, "Tenant Billing")
	require.Contains(t, got.HTML, "help@tenant.test")
	require.Contains(t, got.HTML, "Acme Analytics")
	_, err = s.EmailPreview(context.Background(), "mine", "Subject", "Body")
	require.Error(t, err)
	_, err = s.EmailPreview(ctx, "not-mine", "Subject", "Body")
	require.Error(t, err)
	_, err = s.EmailPreview(ctx, "mine", "Subject", strings.Repeat("x", 100001))
	require.Error(t, err)
	_, err = s.EmailPreview(ctx, "mine", "", "Body")
	require.Error(t, err)
}
