package service

import (
	"context"
	"encoding/json"

	"github.com/flexprice/flexprice/internal/domain/automation"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/rbac"
	"github.com/flexprice/flexprice/internal/types"
)

type customerAutomationProvider struct{ repo automation.ResourceRepository }

func (p *customerAutomationProvider) Candidates(ctx context.Context, after string, limit int) ([]automation.Resource, error) {
	return p.repo.Candidates(ctx, after, limit)
}
func (p *customerAutomationProvider) Load(ctx context.Context, id string) (automation.Resource, bool, error) {
	return p.repo.Load(ctx, id)
}
func (p *customerAutomationProvider) ValidateTiming(t automation.Timing) error {
	if t.Anchor != "customer_created_at" || t.OffsetDays < 0 || t.OffsetDays > 365 {
		return automationInvalid("customer timing must use customer_created_at with offset 0 to 365")
	}
	return nil
}
func (p *customerAutomationProvider) Validate(c automation.Condition) error {
	if c.Operator != "eq" || (c.Field != "status" && c.Field != "customer.segment" && c.Field != "external_id") {
		return automationInvalid("unsupported customer condition")
	}
	var value string
	if json.Unmarshal(c.Value, &value) != nil {
		return automationInvalid("customer condition requires a string")
	}
	return nil
}
func (p *customerAutomationProvider) Match(c automation.Condition, r automation.Resource) (bool, error) {
	if err := p.Validate(c); err != nil {
		return false, err
	}
	return matchAutomationCondition(c, r)
}

type automationBusinessHandler struct {
	p       ServiceParams
	actions AutomationActions
}

func (h *automationBusinessHandler) Validate(a automation.Action) error {
	if a.Email != nil {
		return automationInvalid("business action cannot contain email configuration")
	}
	return h.actions.Validate(a.Type, a.Config)
}

func businessActionEntity(kind string) (types.Entity, error) {
	switch kind {
	case "create_customer":
		return types.EntityCustomer, nil
	case "create_wallet":
		return types.EntityWallet, nil
	case "create_subscription":
		return types.EntitySubscription, nil
	default:
		return "", automationInvalid("unsupported business action")
	}
}

func authorizeAutomationAction(ctx context.Context, p ServiceParams, actor, kind string) error {
	entity, err := businessActionEntity(kind)
	if err != nil {
		return err
	}
	if actor == "" || p.UserRepo == nil || p.Config == nil {
		return ierr.NewError("business automation requires an authorized publisher").Mark(ierr.ErrPermissionDenied)
	}
	u, err := p.UserRepo.GetByID(ctx, actor)
	if err != nil {
		return err
	}
	if u.TenantID != types.GetTenantID(ctx) || u.Status != types.StatusPublished {
		return ierr.NewError("automation publisher is unavailable").Mark(ierr.ErrPermissionDenied)
	}
	permissions, err := rbac.NewRBACService(p.Config)
	if err != nil {
		return err
	}
	if !permissions.HasPermission(u.Roles, string(entity), string(types.ActionWrite)) || !permissions.HasPermission(u.Roles, string(types.EntityCustomer), string(types.ActionRead)) {
		return ierr.NewError("automation publisher lacks business action permission").Mark(ierr.ErrPermissionDenied)
	}
	if p.TenantRepo != nil {
		tenant, err := p.TenantRepo.GetByID(ctx, types.GetTenantID(ctx))
		if err != nil {
			return err
		}
		if tenant.InternalStatus == types.TenantInternalStatusSuspended {
			return ierr.NewError("tenant is suspended").Mark(ierr.ErrPermissionDenied)
		}
	}
	return nil
}

func (h *automationBusinessHandler) Execute(ctx context.Context, d *automation.Definition, e *automation.Execution, step *automation.ActionExecution, r automation.Resource, a automation.Action) (string, json.RawMessage, error) {
	if d.Configuration.ResourceType != "customer" {
		return "", nil, automationInvalid("business action requires customer facts")
	}
	if err := authorizeAutomationAction(ctx, h.p, d.AuthorizedBy, a.Type); err != nil {
		return "", nil, err
	}
	ctx = types.SetUserID(ctx, d.AuthorizedBy)
	result, err := h.actions.Execute(ctx, automation.ActionCommand{Type: a.Type, Key: "playbook:" + step.ID, Config: a.Config, CustomerID: r.CustomerID, EventTimestamp: &r.Anchor})
	if err != nil {
		return "", nil, err
	}
	ref, err := json.Marshal(map[string]string{"type": result.ResourceType, "id": result.ResourceID})
	return "succeeded", ref, err
}

func (s *automationService) authorizeConfiguration(ctx context.Context, c automation.Configuration) error {
	for _, a := range c.Actions {
		if a.Type == "send_email" {
			continue
		}
		if err := authorizeAutomationAction(ctx, s.ServiceParams, types.GetUserID(ctx), a.Type); err != nil {
			return err
		}
	}
	return nil
}
