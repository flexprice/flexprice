package service

import (
	"context"
	"encoding/json"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/automation"
	"github.com/flexprice/flexprice/internal/domain/collections"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"strings"
)

type automationEmailHandler struct{ p ServiceParams }

func postgresAutomationLock(ctx context.Context) postgres.LockRequest {
	return postgres.LockRequest{Key: "automations:" + types.GetTenantID(ctx) + ":" + types.GetEnvironmentID(ctx)}
}
func (h *automationEmailHandler) Validate(a automation.Action) error {
	if a.Email == nil || a.Email.RecipientStrategy != "resource_billing_contact" || strings.TrimSpace(a.Email.Subject) == "" || strings.TrimSpace(a.Email.Body) == "" {
		return automationInvalid("email requires billing recipient, subject and body")
	}
	switch a.Email.ReviewPolicy {
	case "inherit", "require_review", "automatic_if_allowed":
	default:
		return automationInvalid("unsupported email review policy")
	}
	return nil
}
func (h *automationEmailHandler) Execute(ctx context.Context, d *automation.Definition, e *automation.Execution, step *automation.ActionExecution, res automation.Resource, a automation.Action) (string, json.RawMessage, error) {
	if err := h.Validate(a); err != nil {
		return "", nil, err
	}
	email, err := h.p.EmailLogRepo.GetByIdempotencyKey(ctx, playbookReminderEmailKey(step.ID))
	if err == nil {
		ref, _ := json.Marshal(map[string]string{"type": "email", "id": email.ID})
		switch email.DeliveryStatus {
		case types.EmailDeliveryStatusSent, types.EmailDeliveryStatusDelivered:
			return "succeeded", ref, nil
		case types.EmailDeliveryStatusFailed, types.EmailDeliveryStatusBounced, types.EmailDeliveryStatusSuppressed, types.EmailDeliveryStatusComplained:
			return "failed", ref, nil
		case types.EmailDeliveryStatusSkipped:
			return "skipped", ref, nil
		default:
			return "queued", ref, nil
		}
	}
	if !ierr.IsNotFound(err) {
		return "", nil, err
	}
	svc := &playbookService{ServiceParams: h.p}
	ctx, err = automationPolicyContext(ctx, svc.ServiceParams)
	if err != nil {
		return "", nil, err
	}
	cfg := types.PlaybooksConfigFromContext(ctx)
	now := clock.Now()
	if now.Before(cfg.DueAt(now, 0)) {
		return "pending", nil, nil
	}
	_, allowed, err := svc.emailGuardrail(ctx, &collections.Playbook{MinGapDays: 3, SkipWeekends: true}, &collections.PlaybookRun{CustomerID: res.CustomerID}, now)
	if err != nil {
		return "", nil, err
	}
	if !allowed {
		return "pending", nil, nil
	}
	inv, err := h.p.InvoiceRepo.Get(ctx, res.ID)
	if err != nil {
		return "", nil, err
	}
	c, err := h.p.CustomerRepo.Get(ctx, res.CustomerID)
	if err != nil {
		return "", nil, err
	}
	if len(c.EmailRecipients(types.EmailTypeInvoicePaymentReminder)) == 0 {
		return "failed", json.RawMessage(`{"reason":"missing_recipient"}`), nil
	}
	vars := svc.playbookVariables(ctx, inv, c, now)
	mail := reminderMail{tone: types.ReminderToneFriendly, subject: singleLine(fillPlaybookText(a.Email.Subject, vars)), body: fillPlaybookText(a.Email.Body, vars)}
	auto := a.Email.ReviewPolicy == "automatic_if_allowed" && cfg.AutoSend(true)
	if a.Email.ReviewPolicy == "inherit" {
		auto = cfg.ReviewPolicy == "automatic"
	}
	if !types.IsOverdue(inv.DueDate, now) {
		return "pending", nil, nil
	}
	reminder, held, err := (&reminderService{ServiceParams: h.p}).applyPlaybookStep(ctx, inv.ID, c, mail, d.ID, a.Key, auto, step.ID, e.ID)
	if err != nil {
		return "", nil, err
	}
	if held {
		return "pending", nil, nil
	}
	ref, _ := json.Marshal(map[string]string{"type": "reminder", "id": reminder.ID})
	if reminder.ReminderStatus == types.ReminderStatusPending {
		return "waiting_for_approval", ref, nil
	}
	return "queued", ref, nil
}
func (s *emailNotificationService) automationEmailAllowed(ctx context.Context, id, eid string) (bool, bool, error) {
	if s.AutomationRepo == nil {
		return false, false, automationInvalid("automation repository is unavailable")
	}
	d, err := s.AutomationRepo.Get(ctx, id, "")
	if err != nil {
		return false, false, err
	}
	if d.State == "archived" {
		return false, true, nil
	}
	if d.State != "active" {
		return false, false, nil
	}
	e, err := s.AutomationRepo.GetExecution(ctx, id, eid)
	if err != nil {
		return false, false, err
	}
	if e.State == "stopped" || e.State == "failed" {
		return false, true, nil
	}
	svc := &playbookService{ServiceParams: s.ServiceParams}
	scoped, err := automationPolicyContext(ctx, svc.ServiceParams)
	if err != nil {
		return false, false, err
	}
	cfg := types.PlaybooksConfigFromContext(scoped)
	now := clock.Now()
	if now.Before(cfg.DueAt(now, 0)) {
		return false, false, nil
	}
	resource, ok, err := s.AutomationInvoiceRepo.Load(scoped, e.ResourceID)
	if err != nil {
		return false, false, err
	}
	if !ok {
		return false, true, nil
	}
	_, allowed, err := svc.emailGuardrail(scoped, &collections.Playbook{MinGapDays: 3, SkipWeekends: true}, &collections.PlaybookRun{CustomerID: resource.CustomerID}, now)
	return allowed, false, err
}
