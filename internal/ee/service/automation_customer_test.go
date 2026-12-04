package service

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/automation"
	"github.com/flexprice/flexprice/internal/domain/user"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

type automationCustomerFactsRepo struct{ automation.ResourceRepository }
type automationRecordingActions struct {
	AutomationActions
	commands []automation.ActionCommand
}

func (a *automationRecordingActions) Execute(_ context.Context, c automation.ActionCommand) (*automation.ActionResult, error) {
	a.commands = append(a.commands, c)
	return &automation.ActionResult{ResourceID: "wallet", ResourceType: "wallet"}, nil
}

func TestAutomationCustomerCapabilities(t *testing.T) {
	ctx := reminderCtxFor("customer-tenant", "customer-env")
	f := newPlaybookFixture(t, ctx)
	p := f.params(f.reminders)
	p.AutomationResources = automation.ResourceRepositories{"customer": &automationCustomerFactsRepo{}}
	s := NewAutomationService(p, nil).(*automationService)
	c := automation.Configuration{Name: "Customer setup", Kind: "customer_playbook", ResourceType: "customer", Trigger: automation.Trigger{Type: "schedule", Schedule: automation.Schedule{Frequency: "daily", LocalTime: "09:00", Timezone: "UTC"}}, Conditions: []automation.Condition{{Field: "customer.segment", Operator: "eq", Value: json.RawMessage(`"enterprise"`)}}, Actions: []automation.Action{{Key: "wallet", Type: "create_wallet", Position: 1, Timing: automation.Timing{Anchor: "customer_created_at"}, Config: json.RawMessage(`{"currency":"usd","wallet_type":"PRE_PAID"}`)}}}
	require.NoError(t, s.validate(c, true))
	require.True(t, s.readiness(c).CanActivate)
	matched, err := s.providers["customer"].Match(c.Conditions[0], automation.Resource{Facts: map[string]json.RawMessage{"customer.segment": json.RawMessage(`"Enterprise"`)}})
	require.NoError(t, err)
	require.True(t, matched)
	c.Actions[0].Timing.Anchor = "invoice_due_date"
	require.Error(t, s.validate(c, true))
	c.Actions[0].Timing.Anchor = "customer_created_at"
	c.Actions[0].Config = json.RawMessage(`{}`)
	require.NoError(t, s.validate(c, false))
	require.Error(t, s.validate(c, true))
}

func TestAutomationBusinessActionPermissionAndDispatch(t *testing.T) {
	ctx := reminderCtxFor("publisher-tenant", "publisher-env")
	f := newPlaybookFixture(t, ctx)
	p := f.params(f.reminders)
	p.UserRepo = f.users
	path, err := filepath.Abs("../../../config/rbac/roles.json")
	require.NoError(t, err)
	p.Config.RBAC.RolesConfigPath = path
	publisher := user.NewUser("publisher@example.test", types.GetTenantID(ctx))
	publisher.ID = "publisher"
	publisher.Roles = []string{"super_admin"}
	require.NoError(t, f.users.Create(ctx, publisher))
	actions := &automationRecordingActions{}
	h := &automationBusinessHandler{p: p, actions: actions}
	d := &automation.Definition{AuthorizedBy: publisher.ID, Configuration: automation.Configuration{ResourceType: "customer"}}
	step := &automation.ActionExecution{ID: "step"}
	resource := automation.Resource{ID: "customer", CustomerID: "customer", Anchor: clock.Now()}
	a := automation.Action{Type: "create_wallet", Config: json.RawMessage(`{"currency":"usd"}`)}
	state, ref, err := h.Execute(ctx, d, nil, step, resource, a)
	require.NoError(t, err)
	require.Equal(t, "succeeded", state)
	require.JSONEq(t, `{"type":"wallet","id":"wallet"}`, string(ref))
	require.Len(t, actions.commands, 1)
	require.Equal(t, "playbook:step", actions.commands[0].Key)
	require.Equal(t, "customer", actions.commands[0].CustomerID)
	publisher.Roles = []string{"reader"}
	require.NoError(t, f.users.Update(ctx, publisher))
	_, _, err = h.Execute(ctx, d, nil, step, resource, a)
	require.Error(t, err)
	require.Len(t, actions.commands, 1)
	d.AuthorizedBy = ""
	_, _, err = h.Execute(ctx, d, nil, step, resource, a)
	require.Error(t, err)
}
