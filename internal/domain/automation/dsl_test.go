package automation

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testCatalog() staticCatalog {
	invoice := ResourceSpec{
		Name: "invoice", Label: "Invoice",
		Fields: []FieldSpec{
			{Path: "invoice.number", Label: "Invoice number", Type: FieldString},
			{Path: "invoice.status", Label: "Invoice status", Type: FieldEnum, Options: []string{"DRAFT", "FINALIZED"}},
			{Path: "invoice.total", Label: "Original total", Type: FieldMoney},
			{Path: "invoice.amount_remaining", Label: "Remaining balance", Type: FieldMoney},
			{Path: "invoice.days_overdue", Label: "Days overdue", Type: FieldNumber},
			{Path: "invoice.due_date", Label: "Due date", Type: FieldTime},
			{Path: "invoice.customer.segment", Label: "Customer segment", Type: FieldString},
		},
		MetadataPrefixes: []string{"invoice.metadata."},
		Events:           []string{"invoice.update.finalized"},
	}
	subscription := ResourceSpec{
		Name: "subscription", Label: "Subscription",
		Fields: []FieldSpec{
			{Path: "subscription.status", Label: "Status", Type: FieldEnum, Options: []string{"active", "cancelled"}},
			{Path: "subscription.days_until_period_end", Label: "Days until period end", Type: FieldNumber},
			{Path: "subscription.current_period_end", Label: "Period end", Type: FieldTime},
			{Path: "subscription.id", Label: "ID", Type: FieldString},
			{Path: "subscription.customer.name", Label: "Customer", Type: FieldString},
		},
	}
	customer := ResourceSpec{Name: "customer", Label: "Customer", MetadataPrefixes: []string{"customer.metadata."},
		Fields: []FieldSpec{{Path: "customer.name", Label: "Name", Type: FieldString}}, Events: []string{"customer.created"}}
	email := []InputSpec{
		{Name: "subject", Label: "Subject", Type: FieldString, Required: true, Template: true},
		{Name: "body", Label: "Message", Type: FieldString, Required: true, Template: true},
	}
	return staticCatalog{
		Resources: map[string]ResourceSpec{"invoice": invoice, "subscription": subscription, "customer": customer},
		Actions: map[string]ActionSpec{
			"send_invoice_reminder": {Name: "send_invoice_reminder", Label: "Send payment reminder", Resources: []string{"invoice"}, SupportsReview: true,
				Inputs: email},
			"notify_team": {Name: "notify_team", Label: "Notify a teammate", Resources: []string{"invoice", "customer", "subscription"}, Repeating: true,
				Inputs: append([]InputSpec{{Name: "to", Label: "Email address", Type: FieldString, Required: true}}, email...)},
			"create_wallet": {Name: "create_wallet", Label: "Create a wallet", Resources: []string{"customer"},
				Inputs: []InputSpec{{Name: "currency", Label: "Currency", Type: FieldString, Required: true}}},
			"update_metadata": {Name: "update_metadata", Label: "Tag the customer", Resources: []string{"invoice", "customer", "subscription"}, Repeating: true,
				Inputs: []InputSpec{{Name: "key", Label: "Key", Type: FieldString, Required: true}, {Name: "value", Label: "Value", Type: FieldString, Required: true, Template: true}}},
		},
		Unavailable: map[string]string{},
	}
}

func parse(t *testing.T, s string) *Definition {
	t.Helper()
	var d Definition
	require.NoError(t, json.Unmarshal([]byte(s), &d))
	return &d
}

// The four worked examples of docs/design/2026-12-07-playbooks-dsl.md, which express PRD examples A–C and ERD
// traces 1–2, must validate for publishing.
var examples = map[string]string{
	"A high-value independent reminders": `{
	  "trigger": {"type": "schedule", "schedule": {"frequency": "daily", "local_time": "09:00", "timezone": "UTC"}},
	  "target": {"resource": "invoice", "filter": {"all": [
	    {"field": "invoice.total", "op": "gt", "value": {"amount": "10000.00", "currency": "USD"}},
	    {"field": "invoice.amount_remaining", "op": "gt", "value": {"amount": "0", "currency": "USD"}}]}},
	  "steps": {"id": "root", "type": "group", "mode": "parallel", "steps": [
	    {"id": "day_1", "type": "action", "action": "send_invoice_reminder", "when": {"field": "invoice.days_overdue", "op": "eq", "value": 1},
	     "inputs": {"subject": "A reminder about invoice {{invoice.number}}", "body": "Hello"}},
	    {"id": "day_7", "type": "action", "action": "send_invoice_reminder", "when": {"field": "invoice.days_overdue", "op": "eq", "value": 7},
	     "inputs": {"subject": "Invoice {{invoice.number}} is a week overdue", "body": "Hello"}},
	    {"id": "day_14", "type": "action", "action": "send_invoice_reminder", "when": {"field": "invoice.days_overdue", "op": "eq", "value": 14},
	     "inputs": {"subject": "Final notice", "body": "Hello"}, "review": "require_review"}]},
	  "settings": {"participation": "occurrence"}}`,
	"B soft reminder, wait, branch": `{
	  "trigger": {"type": "schedule", "schedule": {"frequency": "daily", "local_time": "09:00", "timezone": "Asia/Kolkata"}},
	  "target": {"resource": "invoice", "filter": {"field": "invoice.days_overdue", "op": "eq", "value": 1}},
	  "steps": {"id": "root", "type": "group", "mode": "sequential", "steps": [
	    {"id": "soft", "type": "action", "action": "send_invoice_reminder", "inputs": {"subject": "s", "body": "b"}},
	    {"id": "wait_3d", "type": "wait", "duration": "P3D"},
	    {"id": "stop_if_paid", "type": "exit", "reason": "settled",
	     "when": {"field": "invoice.amount_remaining", "op": "lte", "value": {"amount": "0", "currency": "USD"}}},
	    {"id": "by_segment", "type": "branch",
	     "cases": [
	       {"when": {"field": "invoice.customer.segment", "op": "eq", "value": "reliable"},
	        "steps": [{"id": "gentle", "type": "action", "action": "send_invoice_reminder", "inputs": {"subject": "s", "body": "b"}}]},
	       {"when": {"field": "invoice.customer.segment", "op": "eq", "value": "chronic_late"},
	        "steps": [{"id": "escalate", "type": "action", "action": "notify_team", "inputs": {"to": "ar@example.com", "subject": "Escalate {{invoice.number}}", "body": "b"}}]}],
	     "default": [{"id": "firm", "type": "action", "action": "send_invoice_reminder", "inputs": {"subject": "s", "body": "b"}}]}]},
	  "settings": {"participation": "resource"}}`,
	"C onboarding": `{
	  "trigger": {"type": "event", "event": "customer.created"},
	  "target": {"resource": "customer", "filter": {"field": "customer.metadata.plan_tier", "op": "eq", "value": "starter"}},
	  "steps": {"id": "root", "type": "group", "mode": "sequential", "steps": [
	    {"id": "wallet", "type": "action", "action": "create_wallet", "inputs": {"currency": "USD"}},
	    {"id": "tag", "type": "action", "action": "update_metadata", "inputs": {"key": "wallet_id", "value": "{{steps.wallet.output.wallet_id}}"}}]},
	  "settings": {"participation": "resource", "reentry": "never"}}`,
	"D renewal approval": `{
	  "trigger": {"type": "schedule", "schedule": {"frequency": "daily", "local_time": "08:00", "timezone": "UTC"}},
	  "target": {"resource": "subscription", "filter": {"all": [
	    {"field": "subscription.status", "op": "eq", "value": "active"},
	    {"field": "subscription.days_until_period_end", "op": "lte", "value": 30}]}},
	  "steps": {"id": "root", "type": "group", "mode": "sequential", "steps": [
	    {"id": "approval", "type": "approval", "title": "Renew {{subscription.id}} for {{subscription.customer.name}}?", "timeout": "P7D", "on_timeout": "exit"},
	    {"id": "still_active", "type": "exit", "reason": "no_longer_eligible", "when": {"field": "subscription.status", "op": "neq", "value": "active"}},
	    {"id": "mark", "type": "action", "action": "update_metadata", "inputs": {"key": "renewal_approved", "value": "true"}}]},
	  "settings": {"participation": "resource", "reentry": "after_completion"}}`,
}

func TestWorkedExamplesValidate(t *testing.T) {
	for name, src := range examples {
		t.Run(name, func(t *testing.T) {
			assert.Empty(t, Validate(parse(t, src), testCatalog(), "Example", true))
		})
	}
}

func TestValidateReportsProblems(t *testing.T) {
	cases := []struct {
		name, def string
		publish   bool
		paths     []string
	}{
		{"draft may be incomplete", `{"target": {"resource": "invoice"}}`, false, nil},
		{"publish needs trigger, steps and name", `{"target": {"resource": "invoice"}}`, true, []string{"name", "trigger.type", "steps"}},
		{"unknown resource", `{"target": {"resource": "payment"}}`, false, []string{"target.resource"}},
		{"unknown field", `{"target": {"resource": "invoice", "filter": {"field": "invoice.colour", "op": "eq", "value": "red"}}}`, false, []string{"target.filter.field"}},
		{"operator does not fit type", `{"target": {"resource": "invoice", "filter": {"field": "invoice.due_date", "op": "contains", "value": "x"}}}`, false, []string{"target.filter.op"}},
		{"money needs currency", `{"target": {"resource": "invoice", "filter": {"field": "invoice.total", "op": "gt", "value": 10}}}`, false, []string{"target.filter.value"}},
		{"enum option", `{"target": {"resource": "invoice", "filter": {"field": "invoice.status", "op": "eq", "value": "PAID"}}}`, false, []string{"target.filter.value"}},
		{"condition with two kinds", `{"target": {"resource": "invoice", "filter": {"all": [{"field": "invoice.number", "op": "exists"}], "not": {"field": "invoice.number", "op": "exists"}}}}`, false, []string{"target.filter"}},
		{"duplicate step id", `{"target": {"resource": "invoice"}, "steps": {"id": "root", "type": "group", "mode": "parallel", "steps": [
			{"id": "a", "type": "exit"}, {"id": "a", "type": "exit"}]}}`, false, []string{"steps.steps[1].id"}},
		{"action on wrong resource", `{"target": {"resource": "invoice"}, "steps": {"id": "w", "type": "action", "action": "create_wallet", "inputs": {"currency": "USD"}}}`, false, []string{"steps.action"}},
		{"unknown input", `{"target": {"resource": "invoice"}, "steps": {"id": "r", "type": "action", "action": "send_invoice_reminder", "inputs": {"colour": "red"}}}`, false, []string{"steps.inputs.colour"}},
		{"required input on publish", `{"trigger": {"type": "manual"}, "target": {"resource": "invoice"}, "steps": {"id": "r", "type": "action", "action": "send_invoice_reminder", "inputs": {"subject": "s"}}}`, true, []string{"name", "steps.inputs.body"}},
		{"unknown template field", `{"target": {"resource": "invoice"}, "steps": {"id": "r", "type": "action", "action": "send_invoice_reminder", "inputs": {"subject": "{{invoice.colour}}"}}}`, false, []string{"steps.inputs.subject"}},
		{"output of a later step", `{"target": {"resource": "customer"}, "steps": {"id": "root", "type": "group", "mode": "sequential", "steps": [
			{"id": "tag", "type": "action", "action": "update_metadata", "inputs": {"key": "k", "value": "{{steps.wallet.output.wallet_id}}"}},
			{"id": "wallet", "type": "action", "action": "create_wallet", "inputs": {"currency": "USD"}}]}}`, false, []string{"steps.steps[0].inputs.value"}},
		{"output of a parallel sibling", `{"target": {"resource": "customer"}, "steps": {"id": "root", "type": "group", "mode": "parallel", "steps": [
			{"id": "wallet", "type": "action", "action": "create_wallet", "inputs": {"currency": "USD"}},
			{"id": "tag", "type": "action", "action": "update_metadata", "inputs": {"key": "k", "value": "{{steps.wallet.output.wallet_id}}"}}]}}`, false, []string{"steps.steps[1].inputs.value"}},
		{"wait out of range", `{"target": {"resource": "invoice"}, "steps": {"id": "w", "type": "wait", "duration": "P400D"}}`, false, []string{"steps.duration"}},
		{"wait until a non-date", `{"target": {"resource": "invoice"}, "steps": {"id": "w", "type": "wait", "until": {"field": "invoice.number"}}}`, false, []string{"steps.until.field"}},
		{"review on an action without review", `{"target": {"resource": "invoice"}, "steps": {"id": "n", "type": "action", "action": "notify_team", "review": "require_review"}}`, false, []string{"steps.review"}},
		{"schedule time and zone", `{"trigger": {"type": "schedule", "schedule": {"frequency": "daily", "local_time": "25:00", "timezone": "Mars/Base"}}, "target": {"resource": "invoice"}}`, false,
			[]string{"trigger.schedule.local_time", "trigger.schedule.timezone"}},
		{"event not offered by resource", `{"trigger": {"type": "event", "event": "customer.created"}, "target": {"resource": "invoice"}}`, false, []string{"trigger.event"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			issues := Validate(parse(t, tc.def), testCatalog(), "", tc.publish)
			paths := make([]string, 0, len(issues))
			for _, i := range issues {
				paths = append(paths, i.Path)
			}
			assert.ElementsMatch(t, tc.paths, paths, "%v", issues)
		})
	}
}

func TestValidateUnavailableActionBlocksPublishOnly(t *testing.T) {
	cat := testCatalog()
	cat.Unavailable["send_invoice_reminder"] = "Emails are not available in this deployment."
	d := parse(t, examples["A high-value independent reminders"])
	assert.Empty(t, Validate(d, cat, "A", false))
	issues := Validate(d, cat, "A", true)
	require.Len(t, issues, 3)
	assert.Equal(t, "unavailable", issues[0].Code)
}

func money(amount, currency string) Money {
	return Money{Amount: decimal.RequireFromString(amount), Currency: currency}
}

func TestEvaluate(t *testing.T) {
	due := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	facts := Facts{
		"invoice.status":           "FINALIZED",
		"invoice.total":            money("12000", "USD"),
		"invoice.amount_remaining": money("4000", "USD"),
		"invoice.days_overdue":     decimal.NewFromInt(7),
		"invoice.due_date":         due,
		"invoice.customer.segment": "reliable",
		"invoice.metadata.region":  "EU",
	}
	cases := []struct {
		expr string
		want bool
	}{
		{`{"field": "invoice.days_overdue", "op": "eq", "value": 7}`, true},
		{`{"field": "invoice.days_overdue", "op": "eq", "value": 1}`, false},
		{`{"field": "invoice.days_overdue", "op": "in", "value": [1, 7, 14]}`, true},
		// Original total and remaining balance are separate facts.
		{`{"field": "invoice.total", "op": "gt", "value": {"amount": "10000.00", "currency": "USD"}}`, true},
		{`{"field": "invoice.amount_remaining", "op": "gt", "value": {"amount": "10000.00", "currency": "USD"}}`, false},
		// Money in another currency never compares as greater or equal.
		{`{"field": "invoice.total", "op": "gt", "value": {"amount": "1", "currency": "EUR"}}`, false},
		{`{"field": "invoice.total", "op": "neq", "value": {"amount": "1", "currency": "EUR"}}`, true},
		{`{"field": "invoice.due_date", "op": "lt", "value": "2026-12-02T00:00:00Z"}`, true},
		{`{"field": "invoice.customer.segment", "op": "contains", "value": "REL"}`, true},
		{`{"field": "invoice.metadata.region", "op": "not_in", "value": ["US"]}`, true},
		// Missing fields: comparisons are false, except not-equal and not-exists.
		{`{"field": "invoice.metadata.tier", "op": "eq", "value": "gold"}`, false},
		{`{"field": "invoice.metadata.tier", "op": "neq", "value": "gold"}`, true},
		{`{"field": "invoice.metadata.tier", "op": "not_exists"}`, true},
		{`{"all": [{"field": "invoice.status", "op": "eq", "value": "FINALIZED"}, {"field": "invoice.days_overdue", "op": "gte", "value": 7}]}`, true},
		{`{"any": [{"field": "invoice.status", "op": "eq", "value": "DRAFT"}, {"field": "invoice.days_overdue", "op": "lt", "value": 7}]}`, false},
		{`{"not": {"field": "invoice.status", "op": "eq", "value": "DRAFT"}}`, true},
	}
	for _, tc := range cases {
		t.Run(tc.expr, func(t *testing.T) {
			var e Expr
			require.NoError(t, json.Unmarshal([]byte(tc.expr), &e))
			got, err := Evaluate(&e, facts)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
	got, err := Evaluate(nil, facts)
	require.NoError(t, err)
	assert.True(t, got, "no condition means every record")
}

func TestParseDuration(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"P3D": 72 * time.Hour, "PT12H": 12 * time.Hour, "PT30M": 30 * time.Minute, "P1W": 168 * time.Hour,
		"P1DT2H": 26 * time.Hour, "-P14D": -14 * 24 * time.Hour,
	} {
		got, err := ParseDuration(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	for _, bad := range []string{"", "P", "PT", "3D", "P1Y", "P1DT"} {
		_, err := ParseDuration(bad)
		assert.Error(t, err, bad)
	}
}

func TestRender(t *testing.T) {
	facts := Facts{"invoice.number": "INV-7", "invoice.amount_remaining": money("40", "USD")}
	outputs := map[string]map[string]any{"wallet": {"wallet_id": "w_1"}}
	got := Render("{{invoice.number}} owes {{ invoice.amount_remaining }} · {{steps.wallet.output.wallet_id}} · {{invoice.missing}}.", facts, outputs)
	assert.Equal(t, "INV-7 owes 40.00 USD · w_1 · .", got)
	assert.Equal(t, []string{"invoice.number", "steps.wallet.output.wallet_id"}, TemplateRefs("{{invoice.number}} {{steps.wallet.output.wallet_id}}"))
}

func TestDefinitionRoundTrip(t *testing.T) {
	d := parse(t, examples["B soft reminder, wait, branch"])
	trigger, _ := ToMap(d.Trigger)
	target, _ := ToMap(d.Target)
	steps, _ := ToMap(d.Steps)
	settings, _ := ToMap(d.Settings)
	back, err := ParseDefinition(trigger, target, steps, settings)
	require.NoError(t, err)
	assert.Equal(t, d.Steps.Find("escalate").Action, back.Steps.Find("escalate").Action)
	assert.JSONEq(t, string(d.Steps.Find("escalate").Inputs["to"]), string(back.Steps.Find("escalate").Inputs["to"]))
	ids := []string{}
	back.Steps.Walk(func(s *Step) { ids = append(ids, s.ID) })
	assert.Equal(t, "root,soft,wait_3d,stop_if_paid,by_segment,gentle,escalate,firm", strings.Join(ids, ","))
	assert.Equal(t, ParticipationResource, back.Settings.WithDefaults().Participation)
	assert.Equal(t, 10, back.Settings.WithDefaults().MaxConcurrency)
}

// staticCatalog is a Catalog over fixed specs, with an optional availability check.
type staticCatalog struct {
	Resources   map[string]ResourceSpec
	Actions     map[string]ActionSpec
	Unavailable map[string]string
}

func (c staticCatalog) Resource(name string) (ResourceSpec, bool) {
	r, ok := c.Resources[name]
	return r, ok
}

func (c staticCatalog) Action(name string) (ActionSpec, bool) {
	a, ok := c.Actions[name]
	return a, ok
}

func (c staticCatalog) ActionAvailable(name string) string {
	return c.Unavailable[name]
}
