package engine

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/flexprice/flexprice/internal/ee/service/workflows/actions"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValueJSON(t *testing.T) {
	tests := []struct {
		name        string
		in          string
		check       func(t *testing.T, v Value)
		wantInvalid bool
	}{
		{name: "fixed", in: `"plan_pro"`, check: func(t *testing.T, v Value) {
			assert.Equal(t, Value{Type: types.WorkflowValueTypeFixed, Value: "plan_pro"}, v)
		}},
		{name: "ref", in: `{"$ref":"input.x"}`, check: func(t *testing.T, v Value) {
			assert.Equal(t, Value{Type: types.WorkflowValueTypeRef, Value: "input.x"}, v)
		}},
		{name: "number", in: `12.5`, check: func(t *testing.T, v Value) {
			assert.Equal(t, Value{Type: types.WorkflowValueTypeFixed, Value: json.Number("12.5")}, v)
		}},
		{name: "extra key next to ref", in: `{"$ref":"input.x","extra":1}`, wantInvalid: true},
		{name: "$or next to ref", in: `{"$ref":"input.x","$or":"z"}`, wantInvalid: true},
		{name: "ref that is not a string", in: `{"$ref":5}`, wantInvalid: true},
		{name: "object without $ref", in: `{"change_at":"immediate"}`, wantInvalid: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var v Value
			require.NoError(t, json.Unmarshal([]byte(tt.in), &v))
			if tt.wantInvalid {
				assert.NotEmpty(t, v.parseError)
				return
			}
			assert.Empty(t, v.parseError)
			tt.check(t, v)

			out, err := json.Marshal(v)
			require.NoError(t, err)
			assert.JSONEq(t, tt.in, string(out))
		})
	}
}

func TestParseRef(t *testing.T) {
	tests := []struct {
		in      string
		want    Ref
		wantErr bool
	}{
		{in: "input.a", want: Ref{Input: "a"}},
		{in: "steps.s1.output.customer_id", want: Ref{StepID: "s1", OutputKey: "customer_id"}},
		{in: "steps.s1.customer_id", wantErr: true},
		{in: "foo.bar", wantErr: true},
		{in: "input.", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := ParseRef(tt.in)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.in, got.String())
		})
	}
}

func TestCatalogSchemas(t *testing.T) {
	cat := actions.NewCatalog()

	var names, categories []string
	for _, a := range cat.List() {
		names = append(names, a.Name)
		categories = append(categories, string(a.Category))
	}
	assert.Equal(t, []string{"find_or_create_customer", "change_plan", "pause_services", "send_dunning_email"}, names)
	assert.Equal(t, []string{"customer", "subscription", "dunning", "dunning"}, categories)

	a, err := cat.Lookup("change_plan")
	require.NoError(t, err)
	raw, err := json.Marshal(a.InputSchema())
	require.NoError(t, err)

	var schema struct {
		Required   []string `json:"required"`
		Properties struct {
			PlanID struct {
				Entity string `json:"x-entity"`
			} `json:"plan_id"`
			BillingPeriod struct {
				Enum []string `json:"enum"`
			} `json:"billing_period"`
			CollectionMethod struct {
				Enum []string `json:"enum"`
			} `json:"collection_method"`
			Currency struct {
				Format string `json:"x-format"`
			} `json:"currency"`
		} `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(raw, &schema))

	assert.Equal(t, []string{"MONTHLY", "ANNUAL", "WEEKLY", "DAILY", "QUARTERLY", "HALF_YEARLY"}, schema.Properties.BillingPeriod.Enum)
	assert.Equal(t, []string{"charge_automatically", "send_invoice"}, schema.Properties.CollectionMethod.Enum)
	assert.Equal(t, "plan", schema.Properties.PlanID.Entity)
	assert.Equal(t, "currency", schema.Properties.Currency.Format)
	assert.ElementsMatch(t, []string{"customer_id", "plan_id", "proration_behavior", "currency", "billing_period"}, schema.Required)

	// Step inputs hold one value each, so every action input is flat.
	for _, a := range cat.List() {
		in := reflect.TypeOf(a.NewInput()).Elem()
		for i := range in.NumField() {
			assert.NotEqual(t, reflect.Struct, actions.DerefType(in.Field(i).Type).Kind(), "%s.%s", a.Name, in.Field(i).Name)
		}
	}
}

func TestCatalogDunningSchemas(t *testing.T) {
	cat := actions.NewCatalog()

	a, err := cat.Lookup(actions.ActionSendDunningEmail)
	require.NoError(t, err)
	assert.Equal(t, "Send email", a.Title)
	raw, err := json.Marshal(a.InputSchema())
	require.NoError(t, err)

	var schema struct {
		Required   []string `json:"required"`
		Properties map[string]struct {
			Title string   `json:"title"`
			Enum  []string `json:"enum"`
		} `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(raw, &schema))
	assert.ElementsMatch(t, []string{"tone", "thread_mode", "approval_mode"}, schema.Required)
	assert.Equal(t, []string{"friendly", "firm", "final"}, schema.Properties["tone"].Enum)
	assert.Equal(t, []string{"same_thread", "new_thread"}, schema.Properties["thread_mode"].Enum)
	assert.Equal(t, []string{"ask", "auto"}, schema.Properties["approval_mode"].Enum)
	assert.Equal(t, "Template", schema.Properties["template_id"].Title)
	assert.Equal(t, []string{"email_id"}, a.OutputKeys())

	pause, err := cat.Lookup(actions.ActionPauseServices)
	require.NoError(t, err)
	assert.Equal(t, []string{"paused"}, pause.OutputKeys())

	in := &actions.SendDunningEmailInput{
		Tone:         "loud",
		ThreadMode:   "same_thread",
		ApprovalMode: "ask",
	}
	assert.Equal(t, []string{"tone"}, fieldErrorPaths(t, in.Validate()))
}

func TestCatalogLookup(t *testing.T) {
	cat := actions.NewCatalog()

	a, err := cat.Lookup("find_or_create_customer")
	require.NoError(t, err)
	assert.Equal(t, "find_or_create_customer", a.Name)

	for _, ref := range []string{"find_or_create_customer@1", "nope"} {
		_, err := cat.Lookup(ref)
		require.Error(t, err, ref)
	}
}

const exampleWorkflowDefinition = `{
  "schema_version": 1,
  "trigger": {"type": "manual"},
  "inputs": {"external_customer_id": {"type": "string", "required": true}},
  "steps": [
    {"id": "customer", "kind": "action", "action": "find_or_create_customer",
     "inputs": {"external_id": {"$ref": "input.external_customer_id"}}},
    {"id": "plan", "kind": "action", "action": "change_plan",
     "inputs": {
       "customer_id": {"$ref": "steps.customer.output.customer_id"},
       "plan_id": "plan_pro",
       %s,
       "currency": "usd", "billing_cycle": "anniversary", "billing_period": %s
     }}
  ]
}`

const immediateChange = `"change_at": "immediate", "proration_behavior": "create_prorations"`

func example(change, period string) string {
	return fmt.Sprintf(exampleWorkflowDefinition, change, period)
}

func manyCustomers(n int) string {
	steps := make([]string, n)
	for i := range steps {
		steps[i] = fmt.Sprintf(`{"id": "c%d", "kind": "action", "action": "find_or_create_customer", "inputs": {"external_id": "x"}}`, i)
	}
	return `{"schema_version": 1, "trigger": {"type": "manual"}, "steps": [` + strings.Join(steps, ",") + `]}`
}

func withCreate(fields string) string {
	return strings.Replace(example(immediateChange, `"MONTHLY"`), `"currency": "usd", `, `"currency": "usd", `+fields+`, `, 1)
}

func TestValidate(t *testing.T) {
	tests := []struct {
		name      string
		def       string
		wantPaths []string
	}{
		{name: "example workflow", def: example(immediateChange, `"MONTHLY"`)},
		{
			name:      "if step is refused",
			def:       `{"schema_version": 1, "trigger": {"type": "manual"}, "steps": [{"id": "route", "kind": "if"}]}`,
			wantPaths: []string{"steps.route.kind"},
		},
		{
			name:      "$or is refused",
			def:       strings.Replace(example(immediateChange, `"MONTHLY"`), `{"$ref": "steps.customer.output.customer_id"}`, `{"$ref": "steps.customer.output.customer_id", "$or": "cust_x"}`, 1),
			wantPaths: []string{"steps.plan.inputs.customer_id"},
		},
		{
			name:      "reference to a missing step",
			def:       strings.Replace(example(immediateChange, `"MONTHLY"`), "steps.customer.output.customer_id", "steps.cust.output.customer_id", 1),
			wantPaths: []string{"steps.plan.inputs.customer_id"},
		},
		{name: "51 steps", def: manyCustomers(51), wantPaths: []string{"steps"}},
		{name: "50 steps", def: manyCustomers(50)},
		{
			name:      "end_of_period with create_prorations",
			def:       example(`"change_at": "end_of_period", "proration_behavior": "create_prorations"`, `"MONTHLY"`),
			wantPaths: []string{"steps.plan.inputs.proration_behavior"},
		},
		{
			name:      "unknown action",
			def:       `{"schema_version": 1, "trigger": {"type": "manual"}, "steps": [{"id": "x", "kind": "action", "action": "nope"}]}`,
			wantPaths: []string{"steps.x.action"},
		},
		{
			name:      "dunning action",
			def:       `{"schema_version": 1, "trigger": {"type": "manual"}, "steps": [{"id": "x", "kind": "action", "action": "send_dunning_email", "inputs": {"tone": "firm", "thread_mode": "same_thread", "approval_mode": "ask"}}]}`,
			wantPaths: []string{"steps.x.action"},
		},
		{
			name:      "invoice_overdue trigger",
			def:       strings.Replace(example(immediateChange, `"MONTHLY"`), `"type": "manual"`, `"type": "invoice_overdue"`, 1),
			wantPaths: []string{"trigger.type"},
		},
		{
			name:      "step id over 50 characters",
			def:       `{"schema_version": 1, "trigger": {"type": "manual"}, "steps": [{"id": "` + strings.Repeat("a", 51) + `", "kind": "action", "action": "nope"}]}`,
			wantPaths: []string{"steps[0].id", "steps[0].action"},
		},
		{name: "ONETIME billing period", def: example(immediateChange, `"ONETIME"`), wantPaths: []string{"steps.plan.inputs.billing_period"}},
		{name: "unknown billing period", def: example(immediateChange, `"WEEKLY_X"`), wantPaths: []string{"steps.plan.inputs.billing_period"}},
		{name: "duplicate step id", def: strings.Replace(manyCustomers(2), `"c1"`, `"c0"`, 1), wantPaths: []string{"steps.c0"}},
		{
			name:      "unknown input name",
			def:       strings.Replace(example(immediateChange, `"MONTHLY"`), `"plan_id": "plan_pro",`, `"plan_id": "plan_pro", "replaces": "any",`, 1),
			wantPaths: []string{"steps.plan.inputs.replaces"},
		},
		{
			name:      "without currency",
			def:       strings.Replace(example(immediateChange, `"MONTHLY"`), `"currency": "usd", `, "", 1),
			wantPaths: []string{"steps.plan.inputs.currency"},
		},
		{name: "collection method and payment terms", def: withCreate(`"collection_method": "send_invoice", "payment_terms_type": "DAYS", "payment_terms_days": 30`)},
		{name: "unknown collection method", def: withCreate(`"collection_method": "manual"`), wantPaths: []string{"steps.plan.inputs.collection_method"}},
		{name: "unknown payment terms type", def: withCreate(`"payment_terms_type": "NET"`), wantPaths: []string{"steps.plan.inputs.payment_terms_type"}},
		{name: "DAYS without days", def: withCreate(`"payment_terms_type": "DAYS"`), wantPaths: []string{"steps.plan.inputs.payment_terms_days"}},
		{name: "days with DUE_ON_RECEIPT", def: withCreate(`"payment_terms_type": "DUE_ON_RECEIPT", "payment_terms_days": 30`), wantPaths: []string{"steps.plan.inputs.payment_terms_days"}},
		{name: "days without a type", def: withCreate(`"payment_terms_days": 30`), wantPaths: []string{"steps.plan.inputs.payment_terms_type"}},
		{name: "out-of-range days with a type from run input", def: withCreate(`"payment_terms_type": {"$ref": "input.external_customer_id"}, "payment_terms_days": 0`), wantPaths: []string{"steps.plan.inputs.payment_terms_days"}},
		{name: "valid days with a type from run input", def: withCreate(`"payment_terms_type": {"$ref": "input.external_customer_id"}, "payment_terms_days": 30`)},
		{
			name:      "fixed value of the wrong type",
			def:       strings.Replace(example(immediateChange, `"MONTHLY"`), `"plan_id": "plan_pro"`, `"plan_id": 5`, 1),
			wantPaths: []string{"steps.plan.inputs.plan_id"},
		},
		{
			name:      "malformed reference",
			def:       strings.Replace(example(immediateChange, `"MONTHLY"`), `"plan_id": "plan_pro"`, `"plan_id": {"$ref": "input.external_customer_id", "extra": 1}`, 1),
			wantPaths: []string{"steps.plan.inputs.plan_id"},
		},
		{
			name:      "object where a single value belongs",
			def:       strings.Replace(example(immediateChange, `"MONTHLY"`), `"plan_id": "plan_pro"`, `"plan_id": {"id": "plan_pro"}`, 1),
			wantPaths: []string{"steps.plan.inputs.plan_id"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			def, err := ParseDefinition(json.RawMessage(tt.def))
			require.NoError(t, err)

			err = def.Validate(actions.NewCatalog())
			if len(tt.wantPaths) == 0 {
				require.NoError(t, err)
				return
			}

			assert.Equal(t, tt.wantPaths, fieldErrorPaths(t, err))
		})
	}
}

func fieldErrorPaths(t *testing.T, err error) []string {
	require.Error(t, err)
	assert.True(t, ierr.IsValidation(err))
	var fieldErrors ierr.FieldErrors
	require.True(t, ierr.As(err, &fieldErrors))
	paths := make([]string, len(fieldErrors))
	for i, p := range fieldErrors {
		paths[i] = p.Path
	}
	return paths
}

func TestParseDefinition(t *testing.T) {
	step := func(id string) string {
		return `{"id": "` + id + `", "kind": "action", "action": "find_or_create_customer", "inputs": {"external_id": "x"}}`
	}

	tests := []struct {
		name      string
		def       string
		wantPaths []string
		wantSteps []string
	}{
		{
			name:      "case-variant duplicate key",
			def:       `{"schema_version": 1, "trigger": {"type": "manual"}, "steps": [` + step("a") + `], "Steps": [` + step("b") + `]}`,
			wantSteps: []string{"b"},
		},
		{name: "wrong type", def: `{"schema_version": "1"}`, wantPaths: []string{"schema_version"}},
		{name: "wrong type inside a step", def: `{"steps": [{"id": "a"}, {"id": "b", "kind": 5}]}`, wantPaths: []string{"steps.b.kind"}},
		{name: "unknown field", def: `{"schema_version": 1, "bogus": true}`, wantPaths: []string{"bogus"}},
		{name: "unknown field inside a step", def: `{"steps": [{"id": "a"}, {"id": "c", "bogus": 1}]}`, wantPaths: []string{"steps.c.bogus"}},
		{name: "then is not a step field", def: `{"steps": [{"id": "b", "then": []}]}`, wantPaths: []string{"steps.b.then"}},
		{name: "not an object", def: `"workflow_definition"`, wantPaths: []string{"definition"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			def, err := ParseDefinition(json.RawMessage(tt.def))
			if len(tt.wantPaths) > 0 {
				assert.Equal(t, tt.wantPaths, fieldErrorPaths(t, err))
				return
			}
			require.NoError(t, err)

			stored, err := json.Marshal(def)
			require.NoError(t, err)

			var keys map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(stored, &keys))
			assert.NotContains(t, keys, "Steps")

			reparsed, err := ParseDefinition(stored)
			require.NoError(t, err)
			for _, d := range []*Definition{def, reparsed} {
				ids := make([]string, len(d.Steps))
				for i, s := range d.Steps {
					ids[i] = s.ID
				}
				assert.Equal(t, tt.wantSteps, ids)
			}
		})
	}
}

func TestFixedEntityRefs(t *testing.T) {
	def, err := ParseDefinition(json.RawMessage(example(immediateChange, `"MONTHLY"`)))
	require.NoError(t, err)

	refs := FixedEntityRefs(def, actions.NewCatalog())
	assert.Equal(t, []EntityRef{{Path: "steps.plan.inputs.plan_id", Entity: "plan", ID: "plan_pro"}}, refs)
}

func mustValue(t *testing.T, raw string) Value {
	t.Helper()
	var v Value
	require.NoError(t, json.Unmarshal([]byte(raw), &v))
	return v
}

func TestResolveInputs(t *testing.T) {
	st := RunState{
		Input: map[string]any{"x": "org_42"},
		Outputs: map[string]map[string]any{
			"a": {"customer_id": "cus_a"},
		},
	}

	tests := []struct {
		name  string
		value string
		want  any
		omit  bool
	}{
		{name: "fixed", value: `"plan_pro"`, want: "plan_pro"},
		{name: "input present", value: `{"$ref":"input.x"}`, want: "org_42"},
		{name: "input absent", value: `{"$ref":"input.y"}`, omit: true},
		{name: "step output", value: `{"$ref":"steps.a.output.customer_id"}`, want: "cus_a"},
		{name: "step not run", value: `{"$ref":"steps.c.output.id"}`, omit: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ResolveInputs(map[string]Value{"k": mustValue(t, tt.value)}, st)
			v, ok := got["k"]
			if tt.omit {
				assert.False(t, ok)
				return
			}
			require.True(t, ok)
			assert.Equal(t, tt.want, v)
		})
	}
}

func TestCheckRunInput(t *testing.T) {
	def := &Definition{
		Inputs: map[string]InputSpec{
			"name":   {Type: types.WorkflowInputTypeString, Required: true},
			"n":      {Type: types.WorkflowInputTypeNumber},
			"flag":   {Type: types.WorkflowInputTypeBoolean},
			"when":   {Type: types.WorkflowInputTypeTimestamp},
			"region": {Type: types.WorkflowInputTypeString},
		},
	}

	tests := []struct {
		name      string
		input     map[string]any
		wantPaths []string
	}{
		{name: "valid", input: map[string]any{"name": "a", "n": 1.5, "flag": true, "when": "2026-12-09T10:00:00Z"}},
		{name: "required missing", input: map[string]any{}, wantPaths: []string{"input.name"}},
		{name: "string wrong type", input: map[string]any{"name": 5.0}, wantPaths: []string{"input.name"}},
		{name: "number wrong type", input: map[string]any{"name": "a", "n": "1"}, wantPaths: []string{"input.n"}},
		{name: "boolean wrong type", input: map[string]any{"name": "a", "flag": "true"}, wantPaths: []string{"input.flag"}},
		{name: "timestamp wrong type", input: map[string]any{"name": "a", "when": "yesterday"}, wantPaths: []string{"input.when"}},
		{name: "unknown key", input: map[string]any{"name": "a", "extra": 1.0}, wantPaths: []string{"input.extra"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := def.CheckRunInput(tt.input)
			if len(tt.wantPaths) == 0 {
				require.NoError(t, err)
				return
			}
			assert.Equal(t, tt.wantPaths, fieldErrorPaths(t, err))
		})
	}
}

func TestDecideChangePlan(t *testing.T) {
	active := func(id, plan string) actions.SubscriptionFact {
		return actions.SubscriptionFact{ID: id, PlanID: plan, Status: types.SubscriptionStatusActive}
	}
	with := func(s actions.SubscriptionFact, edit func(*actions.SubscriptionFact)) actions.SubscriptionFact {
		edit(&s)
		return s
	}

	tests := []struct {
		name          string
		subs          []actions.SubscriptionFact
		changeAt      types.ScheduleType
		wantKind      actions.OutcomeKind
		wantMessage   string
		wantSub       string
		wantSupersede bool
	}{
		{name: "none creates", wantKind: actions.OutcomeCreate},
		{name: "cancelled and draft are ignored", subs: []actions.SubscriptionFact{
			with(active("sub_1", "plan_basic"), func(s *actions.SubscriptionFact) { s.Status = types.SubscriptionStatusCancelled }),
			with(active("sub_2", "plan_basic"), func(s *actions.SubscriptionFact) { s.Status = types.SubscriptionStatusDraft }),
		}, wantKind: actions.OutcomeCreate},
		{name: "active on basic changes", subs: []actions.SubscriptionFact{active("sub_1", "plan_basic")}, wantKind: actions.OutcomeChange, wantSub: "sub_1"},
		{name: "trialing on basic changes", subs: []actions.SubscriptionFact{
			with(active("sub_1", "plan_basic"), func(s *actions.SubscriptionFact) { s.Status = types.SubscriptionStatusTrialing }),
		}, wantKind: actions.OutcomeChange, wantSub: "sub_1"},
		{name: "active on pro is unchanged", subs: []actions.SubscriptionFact{active("sub_1", "plan_pro")}, wantKind: actions.OutcomeUnchanged, wantSub: "sub_1"},
		{name: "paused", subs: []actions.SubscriptionFact{
			with(active("sub_77", "plan_basic"), func(s *actions.SubscriptionFact) { s.Status = types.SubscriptionStatusPaused }),
		}, wantKind: actions.OutcomeFail, wantMessage: "is paused"},
		{name: "scheduled pause", subs: []actions.SubscriptionFact{
			with(active("sub_1", "plan_basic"), func(s *actions.SubscriptionFact) { s.PauseStatus = types.PauseStatusScheduled }),
		}, wantKind: actions.OutcomeFail, wantMessage: "scheduled pause"},
		{name: "incomplete", subs: []actions.SubscriptionFact{
			with(active("sub_1", "plan_basic"), func(s *actions.SubscriptionFact) { s.Status = types.SubscriptionStatusIncomplete }),
		}, wantKind: actions.OutcomeFail, wantMessage: "is incomplete"},
		{name: "two active", subs: []actions.SubscriptionFact{active("sub_1", "plan_basic"), active("sub_2", "plan_basic")}, wantKind: actions.OutcomeFail, wantMessage: "more than one"},
		{name: "active and incomplete", subs: []actions.SubscriptionFact{
			active("sub_1", "plan_basic"),
			with(active("sub_2", "plan_basic"), func(s *actions.SubscriptionFact) { s.Status = types.SubscriptionStatusIncomplete }),
		}, wantKind: actions.OutcomeFail, wantMessage: "more than one"},
		{name: "active and draft", subs: []actions.SubscriptionFact{
			active("sub_1", "plan_basic"),
			with(active("sub_2", "plan_basic"), func(s *actions.SubscriptionFact) { s.Status = types.SubscriptionStatusDraft }),
		}, wantKind: actions.OutcomeChange, wantSub: "sub_1"},
		{name: "pending change to another plan", subs: []actions.SubscriptionFact{
			with(active("sub_1", "plan_pro"), func(s *actions.SubscriptionFact) { s.PendingPlanChangeTo = "plan_basic" }),
		}, wantKind: actions.OutcomeFail, wantMessage: "scheduled change or cancellation"},
		{name: "pending change to the plan, immediate", subs: []actions.SubscriptionFact{
			with(active("sub_1", "plan_basic"), func(s *actions.SubscriptionFact) { s.PendingPlanChangeTo = "plan_pro" }),
		}, wantKind: actions.OutcomeChange, wantSub: "sub_1", wantSupersede: true},
		{name: "pending change to the plan, end of period", changeAt: types.ScheduleTypePeriodEnd, subs: []actions.SubscriptionFact{
			with(active("sub_1", "plan_basic"), func(s *actions.SubscriptionFact) { s.PendingPlanChangeTo = "plan_pro" }),
		}, wantKind: actions.OutcomeScheduled, wantSub: "sub_1"},
		{name: "pending cancellation", subs: []actions.SubscriptionFact{
			with(active("sub_1", "plan_pro"), func(s *actions.SubscriptionFact) { s.PendingCancellation = true }),
		}, wantKind: actions.OutcomeFail, wantMessage: "scheduled change or cancellation"},
		{name: "pending cancellation next to a change to the plan", subs: []actions.SubscriptionFact{
			with(active("sub_1", "plan_basic"), func(s *actions.SubscriptionFact) {
				s.PendingCancellation = true
				s.PendingPlanChangeTo = "plan_pro"
			}),
		}, wantKind: actions.OutcomeFail, wantMessage: "scheduled change or cancellation"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := actions.DecideChangePlan(actions.ChangePlanFacts{
				CustomerID:    "cust_1",
				Subscriptions: tt.subs,
				PlanID:        "plan_pro",
				ChangeAt:      tt.changeAt,
			})

			assert.Equal(t, tt.wantKind, got.Kind)
			assert.Equal(t, tt.wantSub, got.SubscriptionID)
			assert.Equal(t, tt.wantSupersede, got.Supersede)
			if tt.wantMessage == "" {
				assert.Nil(t, got.Err)
				return
			}
			require.NotNil(t, got.Err)
			assert.Contains(t, got.Err.Message, tt.wantMessage)
		})
	}
}
