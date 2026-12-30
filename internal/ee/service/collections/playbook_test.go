package collections

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/playbook"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
)

type playbookFixture struct {
	*reminderFixture
	defs     *testutil.InMemoryWorkflowDefinitionStore
	versions *testutil.InMemoryWorkflowDefinitionVersionStore
	runs     *testutil.InMemoryWorkflowRunStore
	svc      PlaybookService
}

func newPlaybookFixture(ctx context.Context, t *testing.T) *playbookFixture {
	t.Helper()
	f := &playbookFixture{
		reminderFixture: newReminderFixture(t, ctx),
		defs:            testutil.NewInMemoryWorkflowDefinitionStore(),
		versions:        testutil.NewInMemoryWorkflowDefinitionVersionStore(),
		runs:            testutil.NewInMemoryWorkflowRunStore(),
	}
	f.svc = NewPlaybookService(f.params())
	return f
}

func (f *playbookFixture) params() service.ServiceParams {
	p := f.reminderFixture.params(f.reminders)
	p.WorkflowDefinitionRepo, p.WorkflowVersionRepo, p.WorkflowRunRepo = f.defs, f.versions, f.runs
	return p
}

const highValueConfig = `{"conditions":[{"field":"invoice.amount_due","op":"gt","value":"10000","currency":"USD"}],
	"steps":[{"name":"Friendly","wait_days":3,"action":"send_email","tone":"friendly"},{"name":"Pause","wait_days":20,"action":"pause_services"}],
	"promise_config":{"max_promises":3}}`

// catchAllStepsOnly is a catch-all edit that leaves out the stop, so its runs would never hand off.
const catchAllStepsOnly = `{"steps":[{"name":"Friendly","wait_days":3,"action":"send_email","tone":"friendly"}]}`

func playbookNames(list *dto.ListPlaybooksResponse) []string {
	return lo.Map(list.Items, func(p *dto.PlaybookResponse, _ int) string { return p.Name })
}

func TestPlaybooks_ListSeedsTheCatchAllOnce(t *testing.T) {
	ctx := reminderCtxFor("tenant_a", "env_a")
	f := newPlaybookFixture(ctx, t)

	first, err := f.svc.ListPlaybooks(ctx, nil)
	require.NoError(t, err)
	second, err := f.svc.ListPlaybooks(ctx, nil)
	require.NoError(t, err)

	require.Len(t, first.Items, 1)
	require.Len(t, second.Items, 1)
	assert.Equal(t, first.Items[0].ID, second.Items[0].ID)
	catchAll := first.Items[0]
	assert.True(t, catchAll.IsDefault)
	assert.True(t, catchAll.Enabled)
	assert.Equal(t, playbook.CatchAllName, catchAll.Name)
	assert.Equal(t, 1, catchAll.Version)
	assert.Empty(t, catchAll.Config.Conditions)
	assert.Equal(t, playbook.DefaultMaxPromises, catchAll.Config.PromiseConfig.MaxPromises)

	other := reminderCtxFor("tenant_a", "env_b")
	f.setCollections(t, other, true)
	otherList, err := f.svc.ListPlaybooks(other, nil)
	require.NoError(t, err)
	require.Len(t, otherList.Items, 1)
	assert.NotEqual(t, catchAll.ID, otherList.Items[0].ID, "each environment gets its own catch-all")
}

func TestPlaybooks_CreateGoesAboveTheCatchAll(t *testing.T) {
	ctx := reminderCtxFor("tenant_a", "env_a")
	f := newPlaybookFixture(ctx, t)

	a, err := f.svc.CreatePlaybook(ctx, dto.CreatePlaybookRequest{
		Name:   "High value",
		Config: json.RawMessage(highValueConfig),
	})
	require.NoError(t, err)
	_, err = f.svc.CreatePlaybook(ctx, dto.CreatePlaybookRequest{
		Name:   "Enterprise",
		Config: json.RawMessage(highValueConfig),
	})
	require.NoError(t, err)

	assert.Equal(t, 3, a.Config.PromiseConfig.MaxPromises)
	assert.Equal(t, "usd", a.Config.Conditions[0].Currency)
	list, err := f.svc.ListPlaybooks(ctx, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"High value", "Enterprise", playbook.CatchAllName}, playbookNames(list))
	assert.Equal(t, []int{1, 2, 3}, lo.Map(list.Items, func(p *dto.PlaybookResponse, _ int) int { return p.Position }))
}

func TestPlaybooks_UpdateVersionsOnlyConfigChanges(t *testing.T) {
	ctx := reminderCtxFor("tenant_a", "env_a")
	f := newPlaybookFixture(ctx, t)
	created, err := f.svc.CreatePlaybook(ctx, dto.CreatePlaybookRequest{
		Name:   "High value",
		Config: json.RawMessage(highValueConfig),
	})
	require.NoError(t, err)

	off, err := f.svc.UpdatePlaybook(ctx, created.ID, dto.UpdatePlaybookRequest{Enabled: lo.ToPtr(false)})
	require.NoError(t, err)
	assert.False(t, off.Enabled)
	assert.Equal(t, created.VersionID, off.VersionID, "a toggle keeps the version")

	edited, err := f.svc.UpdatePlaybook(ctx, created.ID, dto.UpdatePlaybookRequest{Config: json.RawMessage(`{"steps":[{"name":"Only","wait_days":5,"action":"send_email","tone":"firm"}]}`)})
	require.NoError(t, err)
	assert.Equal(t, 2, edited.Version)
	assert.NotEqual(t, created.VersionID, edited.VersionID)
	assert.False(t, edited.Enabled)

	old, err := f.versions.Get(ctx, created.VersionID)
	require.NoError(t, err)
	oldCfg, err := playbook.ParseConfig(old.Definition)
	require.NoError(t, err)
	assert.Len(t, oldCfg.Steps, 2, "the old version is unchanged for runs pinned to it")

	_, err = f.svc.UpdatePlaybook(ctx, created.ID, dto.UpdatePlaybookRequest{Config: json.RawMessage(`{"steps":[{"name":"x","action":"send_email","tone":"firm"}],"promise_config":{"max_promises":0}}`)})
	requireKind(t, err, ierr.ErrValidation)
}

func TestPlaybooks_CatchAllIsLocked(t *testing.T) {
	ctx := reminderCtxFor("tenant_a", "env_a")
	f := newPlaybookFixture(ctx, t)
	list, err := f.svc.ListPlaybooks(ctx, nil)
	require.NoError(t, err)
	id := list.Items[0].ID

	requireKind(t, f.svc.DeletePlaybook(ctx, id), ierr.ErrInvalidOperation)
	_, err = f.svc.UpdatePlaybook(ctx, id, dto.UpdatePlaybookRequest{Enabled: lo.ToPtr(false)})
	requireKind(t, err, ierr.ErrInvalidOperation)
	_, err = f.svc.UpdatePlaybook(ctx, id, dto.UpdatePlaybookRequest{Config: json.RawMessage(highValueConfig)})
	requireKind(t, err, ierr.ErrValidation)
	_, err = f.svc.UpdatePlaybook(ctx, id, dto.UpdatePlaybookRequest{Config: json.RawMessage(catchAllStepsOnly)})
	requireKind(t, err, ierr.ErrValidation)
	_, err = f.svc.UpdatePlaybook(ctx, id, dto.UpdatePlaybookRequest{Config: json.RawMessage(catchAllStepsOnly[:len(catchAllStepsOnly)-1] + `,"stop":{"after_days_overdue":60,"then":"hand_off_to_owner"}}`)})
	require.NoError(t, err, "the catch-all's steps and stop age stay editable")

	renamed, err := f.svc.UpdatePlaybook(ctx, id, dto.UpdatePlaybookRequest{Name: lo.ToPtr("Everyone else")})
	require.NoError(t, err)
	assert.Equal(t, "Everyone else", renamed.Name)
}

func TestPlaybooks_DeleteAndReorder(t *testing.T) {
	ctx := reminderCtxFor("tenant_a", "env_a")
	f := newPlaybookFixture(ctx, t)
	ids := make([]string, 0, 3)
	for _, name := range []string{"A", "B", "C"} {
		p, err := f.svc.CreatePlaybook(ctx, dto.CreatePlaybookRequest{
			Name:   name,
			Config: json.RawMessage(highValueConfig),
		})
		require.NoError(t, err)
		ids = append(ids, p.ID)
	}

	reordered, err := f.svc.ReorderPlaybooks(ctx, dto.ReorderPlaybooksRequest{IDs: []string{ids[2], ids[0], ids[1]}})
	require.NoError(t, err)
	assert.Equal(t, []string{"C", "A", "B", playbook.CatchAllName}, playbookNames(reordered))

	list, err := f.svc.ListPlaybooks(ctx, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"C", "A", "B", playbook.CatchAllName}, playbookNames(list))

	catchAllID := list.Items[3].ID
	tests := []struct {
		name string
		ids  []string
	}{
		{"missing one", []string{ids[0], ids[1]}},
		{"duplicate", []string{ids[0], ids[0], ids[1]}},
		{"includes the catch-all", []string{ids[0], ids[1], catchAllID}},
		{"unknown id", []string{ids[0], ids[1], "wfd_unknown"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := f.svc.ReorderPlaybooks(ctx, dto.ReorderPlaybooksRequest{IDs: tt.ids})
			requireKind(t, err, ierr.ErrValidation)
		})
	}

	require.NoError(t, f.svc.DeletePlaybook(ctx, ids[0]))
	list, err = f.svc.ListPlaybooks(ctx, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"C", "B", playbook.CatchAllName}, playbookNames(list))
	assert.Equal(t, []int{1, 2, 3}, lo.Map(list.Items, func(p *dto.PlaybookResponse, _ int) int { return p.Position }))
	_, err = f.svc.GetPlaybook(ctx, ids[0])
	requireKind(t, err, ierr.ErrNotFound)
}

func TestPlaybooks_ForbiddenWhileCollectionsOff(t *testing.T) {
	ctx := reminderCtxFor("tenant_a", "env_a")
	f := newPlaybookFixture(ctx, t)
	f.setCollections(t, ctx, false)

	_, err := f.svc.ListPlaybooks(ctx, nil)
	requireKind(t, err, ierr.ErrPermissionDenied)
	_, err = f.svc.CreatePlaybook(ctx, dto.CreatePlaybookRequest{
		Name:   "x",
		Config: json.RawMessage(highValueConfig),
	})
	requireKind(t, err, ierr.ErrPermissionDenied)
	defs, err := f.defs.List(ctx, types.NewWorkflowDefinitionFilter())
	require.NoError(t, err)
	assert.Empty(t, defs)
}

func TestPlaybooks_ActivePlaybooksInMatchOrder(t *testing.T) {
	ctx := reminderCtxFor("tenant_a", "env_a")
	f := newPlaybookFixture(ctx, t)
	off, err := f.svc.CreatePlaybook(ctx, dto.CreatePlaybookRequest{
		Name:    "Off",
		Enabled: lo.ToPtr(false),
		Config:  json.RawMessage(highValueConfig),
	})
	require.NoError(t, err)
	on, err := f.svc.CreatePlaybook(ctx, dto.CreatePlaybookRequest{
		Name:   "On",
		Config: json.RawMessage(highValueConfig),
	})
	require.NoError(t, err)

	active, err := f.svc.ActivePlaybooks(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{on.ID, active[1].PlaybookID}, lo.Map(active, func(c playbook.Candidate, _ int) string { return c.PlaybookID }))
	assert.NotContains(t, lo.Map(active, func(c playbook.Candidate, _ int) string { return c.PlaybookID }), off.ID)
	assert.True(t, active[1].IsDefault)
	assert.Equal(t, on.VersionID, active[0].VersionID)
}
