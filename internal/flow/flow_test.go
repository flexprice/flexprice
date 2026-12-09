package flow

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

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
		{name: "fixed", in: `"plan_pro"`, check: func(t *testing.T, v Value) { assert.Equal(t, "plan_pro", v.Fixed) }},
		{name: "ref", in: `{"$ref":"input.x"}`, check: func(t *testing.T, v Value) {
			assert.Equal(t, "input.x", v.Ref)
			assert.Nil(t, v.Or)
		}},
		{name: "ref with or", in: `{"$ref":"steps.a.output.id","$or":{"$ref":"steps.b.output.id"}}`, check: func(t *testing.T, v Value) {
			assert.Equal(t, "steps.a.output.id", v.Ref)
			require.NotNil(t, v.Or)
			assert.Equal(t, "steps.b.output.id", v.Or.Ref)
		}},
		{name: "ref with fixed or", in: `{"$ref":"input.x","$or":"z"}`, check: func(t *testing.T, v Value) {
			require.NotNil(t, v.Or)
			assert.Equal(t, "z", v.Or.Fixed)
		}},
		{name: "group", in: `{"change_at":"immediate"}`, check: func(t *testing.T, v Value) {
			require.True(t, v.IsGroup())
			assert.Equal(t, "immediate", v.Fields["change_at"].Fixed)
		}},
		{name: "number", in: `12.5`, check: func(t *testing.T, v Value) { assert.Equal(t, json.Number("12.5"), v.Fixed) }},
		{name: "group in a group", in: `{"a":{"b":"c"}}`, check: func(t *testing.T, v Value) {
			assert.Equal(t, "c", v.Fields["a"].Fields["b"].Fixed)
		}},
		{name: "nested or", in: `{"$ref":"input.x","$or":{"$ref":"input.y","$or":"z"}}`, wantInvalid: true},
		{name: "extra key next to ref", in: `{"$ref":"input.x","extra":1}`, wantInvalid: true},
		{name: "or without ref", in: `{"$or":"z"}`, wantInvalid: true},
		{name: "group in or", in: `{"$ref":"input.x","$or":{"a":"b"}}`, wantInvalid: true},
		{name: "ref that is not a string", in: `{"$ref":5}`, wantInvalid: true},
		{name: "group three deep", in: `{"a":{"b":{"c":"d"}}}`, wantInvalid: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var v Value
			require.NoError(t, json.Unmarshal([]byte(tt.in), &v))
			if tt.wantInvalid {
				assert.True(t, hasInvalid(v))
				return
			}
			assert.False(t, hasInvalid(v))
			tt.check(t, v)

			out, err := json.Marshal(v)
			require.NoError(t, err)
			assert.JSONEq(t, tt.in, string(out))
		})
	}
}

func hasInvalid(v Value) bool {
	if v.invalid != "" {
		return true
	}
	for _, field := range v.Fields {
		if hasInvalid(field) {
			return true
		}
	}
	return false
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
	cat := NewCatalog()

	var names, categories []string
	for _, a := range cat.List() {
		names = append(names, a.Name)
		categories = append(categories, string(a.Category))
	}
	assert.Equal(t, []string{"if", "ensure_customer", "ensure_subscription"}, names)
	assert.Equal(t, []string{"Logic", "Customer", "Subscription"}, categories)

	a, err := cat.Lookup("ensure_subscription")
	require.NoError(t, err)
	raw, err := json.Marshal(a.InputSchema())
	require.NoError(t, err)

	var schema struct {
		Required   []string `json:"required"`
		Properties struct {
			PlanID struct {
				Entity string `json:"x-entity"`
			} `json:"plan_id"`
			Create struct {
				Required   []string `json:"required"`
				Properties struct {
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
			} `json:"create"`
		} `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(raw, &schema))

	assert.Equal(t, []string{"MONTHLY", "ANNUAL", "WEEKLY", "DAILY", "QUARTERLY", "HALF_YEARLY"}, schema.Properties.Create.Properties.BillingPeriod.Enum)
	assert.Equal(t, []string{"charge_automatically", "send_invoice"}, schema.Properties.Create.Properties.CollectionMethod.Enum)
	assert.Equal(t, "plan", schema.Properties.PlanID.Entity)
	assert.Equal(t, "currency", schema.Properties.Create.Properties.Currency.Format)
	assert.ElementsMatch(t, []string{"customer_id", "plan_id", "change", "create"}, schema.Required)
	assert.ElementsMatch(t, []string{"currency", "billing_period"}, schema.Properties.Create.Required)
}

func TestCatalogLookup(t *testing.T) {
	cat := NewCatalog()

	for _, ref := range []string{"ensure_customer", "ensure_customer@1"} {
		a, err := cat.Lookup(ref)
		require.NoError(t, err, ref)
		assert.Equal(t, "ensure_customer", a.Name)
	}

	for _, ref := range []string{"ensure_customer@2", "nope"} {
		_, err := cat.Lookup(ref)
		require.Error(t, err, ref)
	}
}

const exampleFlow = `{
  "schema_version": 1,
  "trigger": {"type": "api"},
  "inputs": {"external_customer_id": {"type": "string", "required": true}},
  "concurrency": {"key": {"$ref": "input.external_customer_id"}},
  "steps": [
    {"id": "customer", "kind": "action", "action": "ensure_customer",
     "inputs": {"external_id": {"$ref": "input.external_customer_id"}}},
    {"id": "plan", "kind": "action", "action": "ensure_subscription",
     "inputs": {
       "customer_id": {"$ref": "steps.customer.output.customer_id"},
       "plan_id": "plan_pro",
       "replace": "any",
       "change": %s,
       "create": {"currency": "usd", "billing_cycle": "anniversary", "billing_period": %s}
     }}
  ]
}`

const immediateChange = `{"change_at": "immediate", "proration_behavior": "create_prorations"}`

func example(change, period string) string {
	return fmt.Sprintf(exampleFlow, change, period)
}

// branchFlow is the route flow; next reads tail as its customer_id.
func branchFlow(elseSteps, tail string) string {
	return fmt.Sprintf(`{
  "schema_version": 1,
  "trigger": {"type": "api"},
  "inputs": {"external_customer_id": {"type": "string", "required": true}},
  "steps": [
    {"id": "customer", "kind": "action", "action": "ensure_customer",
     "inputs": {"external_id": {"$ref": "input.external_customer_id"}}},
    {"id": "route", "kind": "if", "condition": "steps.customer.output.decision == 'created'",
     "then": [{"id": "starter", "kind": "action", "action": "ensure_subscription", "inputs": {
       "customer_id": {"$ref": "steps.customer.output.customer_id"}, "plan_id": "plan_basic",
       "change": {"proration_behavior": "none"}, "create": {"currency": "usd", "billing_period": "MONTHLY"}}}]
     %s},
    {"id": "next", "kind": "action", "action": "ensure_subscription", "inputs": {
       "customer_id": %s, "plan_id": "plan_pro",
       "change": {"proration_behavior": "none"}, "create": {"currency": "usd", "billing_period": "MONTHLY"}}}
  ]
}`, elseSteps, tail)
}

const upgradeElse = `, "else": [{"id": "upgrade", "kind": "action", "action": "ensure_subscription", "inputs": {
       "customer_id": {"$ref": "steps.customer.output.customer_id"}, "plan_id": "plan_pro",
       "change": {"proration_behavior": "none"}, "create": {"currency": "usd", "billing_period": "MONTHLY"}}}]`

const nestedElse = `, "else": [{"id": "inner", "kind": "if", "condition": "steps.customer.output.decision == 'found'",
     "then": [{"id": "deep", "kind": "action", "action": "ensure_subscription", "inputs": {
       "customer_id": {"$ref": "steps.customer.output.customer_id"}, "plan_id": "plan_pro",
       "change": {"proration_behavior": "none"}, "create": {"currency": "usd", "billing_period": "MONTHLY"}}}]}]`

func manyCustomers(n int) string {
	steps := make([]string, n)
	for i := range steps {
		steps[i] = fmt.Sprintf(`{"id": "c%d", "kind": "action", "action": "ensure_customer", "inputs": {"external_id": "x"}}`, i)
	}
	return `{"schema_version": 1, "trigger": {"type": "api"}, "steps": [` + strings.Join(steps, ",") + `]}`
}

func withCreate(fields string) string {
	return strings.Replace(example(immediateChange, `"MONTHLY"`), `"currency": "usd", `, `"currency": "usd", `+fields+`, `, 1)
}

func withCondition(condition string) string {
	return strings.Replace(branchFlow(upgradeElse, `{"$ref": "steps.customer.output.customer_id"}`),
		`"steps.customer.output.decision == 'created'"`, condition, 1)
}

func TestValidate(t *testing.T) {
	tests := []struct {
		name      string
		def       string
		wantPaths []string
	}{
		{name: "example flow", def: example(immediateChange, `"MONTHLY"`)},
		{
			name:      "reference to a missing step",
			def:       strings.Replace(example(immediateChange, `"MONTHLY"`), "steps.customer.output.customer_id", "steps.cust.output.customer_id", 1),
			wantPaths: []string{"steps.plan.inputs.customer_id"},
		},
		{name: "51 steps", def: manyCustomers(51), wantPaths: []string{"steps"}},
		{name: "50 steps", def: manyCustomers(50)},
		{
			name:      "end_of_period with create_prorations",
			def:       example(`{"change_at": "end_of_period", "proration_behavior": "create_prorations"}`, `"MONTHLY"`),
			wantPaths: []string{"steps.plan.inputs.change"},
		},
		{name: "or to the other branch", def: branchFlow(upgradeElse, `{"$ref": "steps.starter.output.subscription_id", "$or": {"$ref": "steps.upgrade.output.subscription_id"}}`)},
		{name: "branch step without or", def: branchFlow(upgradeElse, `{"$ref": "steps.starter.output.subscription_id"}`), wantPaths: []string{"steps.next.inputs.customer_id"}},
		{name: "or fixed", def: branchFlow(upgradeElse, `{"$ref": "steps.starter.output.subscription_id", "$or": "sub_fixed"}`)},
		{name: "or null", def: branchFlow(upgradeElse, `{"$ref": "steps.starter.output.subscription_id", "$or": null}`), wantPaths: []string{"steps.next.inputs.customer_id"}},
		{
			name: "or to an optional input",
			def: strings.Replace(branchFlow(upgradeElse, `{"$ref": "steps.starter.output.subscription_id", "$or": {"$ref": "input.fallback_id"}}`),
				`"inputs": {"external_customer_id"`, `"inputs": {"fallback_id": {"type": "string"}, "external_customer_id"`, 1),
			wantPaths: []string{"steps.next.inputs.customer_id"},
		},
		{name: "or to a step that doesn't exist", def: branchFlow(upgradeElse, `{"$ref": "steps.customer.output.customer_id", "$or": {"$ref": "steps.typo.output.x"}}`), wantPaths: []string{"steps.next.inputs.customer_id"}},
		{name: "or to a step inside a nested if", def: branchFlow(nestedElse, `{"$ref": "steps.starter.output.subscription_id", "$or": {"$ref": "steps.deep.output.subscription_id"}}`), wantPaths: []string{"steps.next.inputs.customer_id"}},
		{name: "or to a step that always runs", def: branchFlow(upgradeElse, `{"$ref": "steps.starter.output.subscription_id", "$or": {"$ref": "steps.customer.output.customer_id"}}`)},
		{
			name:      "if without else, or to the same branch",
			def:       branchFlow("", `{"$ref": "steps.starter.output.subscription_id", "$or": {"$ref": "steps.upgrade.output.subscription_id"}}`),
			wantPaths: []string{"steps.next.inputs.customer_id"},
		},
		{
			name: "condition reads a step inside an earlier if",
			def: strings.Replace(branchFlow(upgradeElse, `{"$ref": "steps.customer.output.customer_id"}`),
				`{"id": "next", "kind": "action"`,
				`{"id": "again", "kind": "if", "condition": "steps.starter.output.decision == 'created'", "then": [{"id": "c2", "kind": "action", "action": "ensure_customer", "inputs": {"external_id": "x"}}]},
    {"id": "next", "kind": "action"`, 1),
			wantPaths: []string{"steps.again.condition"},
		},
		{name: "condition on decision", def: withCondition(`"steps.customer.output.decision == 'created'"`)},
		{name: "condition does not compile", def: withCondition(`"1 +"`), wantPaths: []string{"steps.route.condition"}},
		{name: "condition is not boolean", def: withCondition(`"1 + 2"`), wantPaths: []string{"steps.route.condition"}},
		{
			name:      "unknown action",
			def:       `{"schema_version": 1, "trigger": {"type": "api"}, "steps": [{"id": "x", "kind": "action", "action": "nope"}]}`,
			wantPaths: []string{"steps.x.action"},
		},
		{name: "ONETIME billing period", def: example(immediateChange, `"ONETIME"`), wantPaths: []string{"steps.plan.inputs.create.billing_period"}},
		{name: "unknown billing period", def: example(immediateChange, `"WEEKLY_X"`), wantPaths: []string{"steps.plan.inputs.create.billing_period"}},
		{
			name:      "duplicate step id inside a branch",
			def:       strings.Replace(branchFlow(upgradeElse, `{"$ref": "steps.customer.output.customer_id"}`), `"id": "upgrade"`, `"id": "starter"`, 1),
			wantPaths: []string{"steps.starter"},
		},
		{
			name:      "concurrency key on an undeclared input",
			def:       strings.Replace(example(immediateChange, `"MONTHLY"`), `"key": {"$ref": "input.external_customer_id"}`, `"key": {"$ref": "input.missing"}`, 1),
			wantPaths: []string{"concurrency.key"},
		},
		{
			name:      "unknown input name",
			def:       strings.Replace(example(immediateChange, `"MONTHLY"`), `"replace": "any"`, `"replaces": "any"`, 1),
			wantPaths: []string{"steps.plan.inputs.replaces"},
		},
		{
			name:      "create without currency",
			def:       strings.Replace(example(immediateChange, `"MONTHLY"`), `"currency": "usd", `, "", 1),
			wantPaths: []string{"steps.plan.inputs.create.currency"},
		},
		{name: "collection method and payment terms", def: withCreate(`"collection_method": "send_invoice", "payment_terms_type": "DAYS", "payment_terms_days": 30`)},
		{name: "unknown collection method", def: withCreate(`"collection_method": "manual"`), wantPaths: []string{"steps.plan.inputs.create.collection_method"}},
		{name: "unknown payment terms type", def: withCreate(`"payment_terms_type": "NET"`), wantPaths: []string{"steps.plan.inputs.create.payment_terms_type"}},
		{name: "DAYS without days", def: withCreate(`"payment_terms_type": "DAYS"`), wantPaths: []string{"steps.plan.inputs.create.payment_terms_days"}},
		{name: "days with DUE_ON_RECEIPT", def: withCreate(`"payment_terms_type": "DUE_ON_RECEIPT", "payment_terms_days": 30`), wantPaths: []string{"steps.plan.inputs.create.payment_terms_days"}},
		{name: "days without a type", def: withCreate(`"payment_terms_days": 30`), wantPaths: []string{"steps.plan.inputs.create.payment_terms_type"}},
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
			name:      "group where a single value belongs",
			def:       strings.Replace(example(immediateChange, `"MONTHLY"`), `"plan_id": "plan_pro"`, `"plan_id": {"id": "plan_pro"}`, 1),
			wantPaths: []string{"steps.plan.inputs.plan_id"},
		},
	}

	cat := NewCatalog()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			def, err := ParseDefinition(json.RawMessage(tt.def))
			require.NoError(t, err)

			err = Validate(def, cat)
			if len(tt.wantPaths) == 0 {
				require.NoError(t, err)
				return
			}

			assert.Equal(t, tt.wantPaths, problemPaths(t, err))
		})
	}
}

func problemPaths(t *testing.T, err error) []string {
	require.Error(t, err)
	assert.True(t, ierr.IsValidation(err))
	var problems Problems
	require.True(t, ierr.As(err, &problems))
	paths := make([]string, len(problems))
	for i, p := range problems {
		paths[i] = p.Path
	}
	return paths
}

func TestParseDefinition(t *testing.T) {
	step := func(id string) string {
		return `{"id": "` + id + `", "kind": "action", "action": "ensure_customer", "inputs": {"external_id": "x"}}`
	}

	tests := []struct {
		name      string
		def       string
		wantPaths []string
		wantSteps []string
	}{
		{
			name:      "case-variant duplicate key",
			def:       `{"schema_version": 1, "trigger": {"type": "api"}, "steps": [` + step("a") + `], "Steps": [` + step("b") + `]}`,
			wantSteps: []string{"b"},
		},
		{name: "wrong type", def: `{"schema_version": "1"}`, wantPaths: []string{"schema_version"}},
		{name: "wrong type inside a branch", def: `{"steps": [{"id": "a"}, {"id": "b", "then": [{"id": 5}]}]}`, wantPaths: []string{"steps.b.then[0].id"}},
		{name: "unknown field", def: `{"schema_version": 1, "bogus": true}`, wantPaths: []string{"bogus"}},
		{name: "unknown field inside a branch", def: `{"steps": [{"id": "a"}, {"id": "b", "then": [{"id": "c", "bogus": 1}]}]}`, wantPaths: []string{"steps.c.bogus"}},
		{name: "not an object", def: `"flow"`, wantPaths: []string{"definition"}},
		{
			name:      "over the size limit",
			def:       `{"schema_version": 1, "trigger": {"type": "` + strings.Repeat("a", MaxDefinitionBytes) + `"}}`,
			wantPaths: []string{"definition"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			def, err := ParseDefinition(json.RawMessage(tt.def))
			if len(tt.wantPaths) > 0 {
				assert.Equal(t, tt.wantPaths, problemPaths(t, err))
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

	refs := FixedEntityRefs(def, NewCatalog())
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
			"a": {"decision": "changed"},
			"b": {"id": "sub_b"},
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
		{name: "step not run uses or", value: `{"$ref":"steps.c.output.id","$or":{"$ref":"steps.b.output.id"}}`, want: "sub_b"},
		{name: "key absent uses fixed or", value: `{"$ref":"steps.a.output.previous_plan_id","$or":"none"}`, want: "none"},
		{name: "or also absent", value: `{"$ref":"steps.c.output.id","$or":{"$ref":"steps.d.output.id"}}`, omit: true},
		{name: "group", value: `{"change_at":{"$ref":"input.x"},"proration_behavior":"none"}`, want: map[string]any{"change_at": "org_42", "proration_behavior": "none"}},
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

func TestSelectBranch(t *testing.T) {
	then := []Step{{ID: "then_step"}}
	els := []Step{{ID: "else_step"}}
	state := func(decision string) RunState {
		return RunState{Outputs: map[string]map[string]any{"customer": {"decision": decision}}}
	}

	tests := []struct {
		name      string
		condition string
		els       []Step
		st        RunState
		want      []Step
		wantCode  ErrorCode
	}{
		{name: "true takes then", condition: "steps.customer.output.decision == 'created'", els: els, st: state("created"), want: then},
		{name: "false takes else", condition: "steps.customer.output.decision == 'created'", els: els, st: state("existing"), want: els},
		{name: "false without else", condition: "steps.customer.output.decision == 'created'", st: state("existing")},
		{name: "eval error", condition: "steps.customer.output.decision + 1", els: els, st: state("created"), wantCode: ErrorCodeConditionError},
		{name: "not a bool", condition: "'x'", els: els, st: state("created"), wantCode: ErrorCodeConditionError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := SelectBranch(Step{ID: "route", Kind: StepKindIf, Condition: tt.condition, Then: then, Else: tt.els}, tt.st)
			if tt.wantCode != "" {
				var stepErr *StepError
				require.True(t, ierr.As(err, &stepErr))
				assert.Equal(t, tt.wantCode, stepErr.Code)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestCheckRunInput(t *testing.T) {
	def := &Definition{
		Inputs: map[string]InputSpec{
			"name":   {Type: InputTypeString, Required: true},
			"n":      {Type: InputTypeNumber},
			"flag":   {Type: InputTypeBoolean},
			"when":   {Type: InputTypeTimestamp},
			"region": {Type: InputTypeString},
		},
		Concurrency: &Concurrency{Key: Value{Ref: "input.region"}},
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
		{name: "concurrency value too long", input: map[string]any{"name": "a", "region": strings.Repeat("x", 256)}, wantPaths: []string{"input.region"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := def.CheckRunInput(tt.input)
			if len(tt.wantPaths) == 0 {
				require.NoError(t, err)
				return
			}
			assert.Equal(t, tt.wantPaths, problemPaths(t, err))
		})
	}
}

func TestConcurrencyValue(t *testing.T) {
	keyed := &Definition{
		Inputs:      map[string]InputSpec{"org": {Type: InputTypeString}, "n": {Type: InputTypeNumber}},
		Concurrency: &Concurrency{Key: Value{Ref: "input.org"}},
	}
	numeric := &Definition{
		Inputs:      map[string]InputSpec{"n": {Type: InputTypeNumber}},
		Concurrency: &Concurrency{Key: Value{Ref: "input.n"}},
	}

	assert.Equal(t, "org_42", keyed.ConcurrencyValue(map[string]any{"org": "org_42"}))
	assert.Equal(t, "", keyed.ConcurrencyValue(map[string]any{}))
	assert.Equal(t, "", (&Definition{}).ConcurrencyValue(map[string]any{"org": "org_42"}))
	assert.Equal(t, "12345678901", numeric.ConcurrencyValue(map[string]any{"n": 12345678901.0}))
}

func TestRequestHash(t *testing.T) {
	hash := func(flowID, input string) string {
		t.Helper()
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(input), &m))
		h, err := RequestHash(flowID, m)
		require.NoError(t, err)
		return h
	}

	base := hash("flow_a", `{"a":"x","b":2}`)
	assert.Len(t, base, 64)
	assert.Equal(t, base, hash("flow_a", `{"b":2,"a":"x"}`))
	assert.Equal(t, hash("flow_a", `{"n":1}`), hash("flow_a", `{"n":1.0}`))
	assert.NotEqual(t, base, hash("flow_b", `{"a":"x","b":2}`))
	assert.NotEqual(t, base, hash("flow_a", `{"a":"y","b":2}`))
}

func TestWorkflowID(t *testing.T) {
	a := WorkflowID("flow_1", "frun_1", "org_42")
	assert.Equal(t, a, WorkflowID("flow_1", "frun_2", "org_42"))
	assert.NotEqual(t, a, WorkflowID("flow_1", "frun_1", "org_43"))
	assert.NotEqual(t, a, WorkflowID("flow_2", "frun_1", "org_42"))
	assert.NotEqual(t, WorkflowID("flow_1", "frun_1", ""), WorkflowID("flow_1", "frun_2", ""))
}

func TestDecideSubscription(t *testing.T) {
	active := func(id, plan string) SubscriptionFact {
		return SubscriptionFact{ID: id, PlanID: plan, Status: types.SubscriptionStatusActive}
	}
	with := func(s SubscriptionFact, edit func(*SubscriptionFact)) SubscriptionFact {
		edit(&s)
		return s
	}

	tests := []struct {
		name          string
		subs          []SubscriptionFact
		recorded      *types.FlowStepDecision
		changeAt      types.ScheduleType
		onNone        string
		wantKind      OutcomeKind
		wantCode      ErrorCode
		wantSub       string
		wantPrevious  string
		wantSupersede bool
	}{
		{name: "none creates", onNone: OnNoneCreate, wantKind: OutcomeCreate},
		{name: "none with on_none fail", onNone: OnNoneFail, wantKind: OutcomeFail, wantCode: ErrorCodeNoSubscription},
		{name: "cancelled and draft are ignored", onNone: OnNoneCreate, subs: []SubscriptionFact{
			with(active("sub_1", "plan_basic"), func(s *SubscriptionFact) { s.Status = types.SubscriptionStatusCancelled }),
			with(active("sub_2", "plan_basic"), func(s *SubscriptionFact) { s.Status = types.SubscriptionStatusDraft }),
		}, wantKind: OutcomeCreate},
		{name: "active on basic changes", subs: []SubscriptionFact{active("sub_1", "plan_basic")}, wantKind: OutcomeChange, wantSub: "sub_1", wantPrevious: "plan_basic"},
		{name: "trialing on basic changes", subs: []SubscriptionFact{
			with(active("sub_1", "plan_basic"), func(s *SubscriptionFact) { s.Status = types.SubscriptionStatusTrialing }),
		}, wantKind: OutcomeChange, wantSub: "sub_1", wantPrevious: "plan_basic"},
		{name: "active on pro is unchanged", subs: []SubscriptionFact{active("sub_1", "plan_pro")}, wantKind: OutcomeUnchanged, wantSub: "sub_1"},
		{name: "paused", subs: []SubscriptionFact{
			with(active("sub_77", "plan_basic"), func(s *SubscriptionFact) { s.Status = types.SubscriptionStatusPaused }),
		}, wantKind: OutcomeFail, wantCode: ErrorCodeSubscriptionPaused},
		{name: "scheduled pause", subs: []SubscriptionFact{
			with(active("sub_1", "plan_basic"), func(s *SubscriptionFact) { s.PauseStatus = types.PauseStatusScheduled }),
		}, wantKind: OutcomeFail, wantCode: ErrorCodeSubscriptionPaused},
		{name: "incomplete", subs: []SubscriptionFact{
			with(active("sub_1", "plan_basic"), func(s *SubscriptionFact) { s.Status = types.SubscriptionStatusIncomplete }),
		}, wantKind: OutcomeFail, wantCode: ErrorCodeSubscriptionNotActive},
		{name: "two active", subs: []SubscriptionFact{active("sub_1", "plan_basic"), active("sub_2", "plan_basic")}, wantKind: OutcomeFail, wantCode: ErrorCodeAmbiguousSubscription},
		{name: "active and incomplete", subs: []SubscriptionFact{
			active("sub_1", "plan_basic"),
			with(active("sub_2", "plan_basic"), func(s *SubscriptionFact) { s.Status = types.SubscriptionStatusIncomplete }),
		}, wantKind: OutcomeFail, wantCode: ErrorCodeAmbiguousSubscription},
		{name: "active and draft", subs: []SubscriptionFact{
			active("sub_1", "plan_basic"),
			with(active("sub_2", "plan_basic"), func(s *SubscriptionFact) { s.Status = types.SubscriptionStatusDraft }),
		}, wantKind: OutcomeChange, wantSub: "sub_1", wantPrevious: "plan_basic"},
		{name: "pending change to another plan", subs: []SubscriptionFact{
			with(active("sub_1", "plan_pro"), func(s *SubscriptionFact) { s.PendingPlanChangeTo = "plan_basic" }),
		}, wantKind: OutcomeFail, wantCode: ErrorCodePendingChange},
		{name: "pending change to the plan, immediate", subs: []SubscriptionFact{
			with(active("sub_1", "plan_basic"), func(s *SubscriptionFact) { s.PendingPlanChangeTo = "plan_pro" }),
		}, wantKind: OutcomeChange, wantSub: "sub_1", wantPrevious: "plan_basic", wantSupersede: true},
		{name: "pending change to the plan, end of period", changeAt: types.ScheduleTypePeriodEnd, subs: []SubscriptionFact{
			with(active("sub_1", "plan_basic"), func(s *SubscriptionFact) { s.PendingPlanChangeTo = "plan_pro" }),
		}, wantKind: OutcomeScheduled, wantSub: "sub_1"},
		{name: "pending cancellation", subs: []SubscriptionFact{
			with(active("sub_1", "plan_pro"), func(s *SubscriptionFact) { s.PendingCancellation = true }),
		}, wantKind: OutcomeFail, wantCode: ErrorCodePendingChange},
		{name: "pending cancellation next to a change to the plan", subs: []SubscriptionFact{
			with(active("sub_1", "plan_basic"), func(s *SubscriptionFact) {
				s.PendingCancellation = true
				s.PendingPlanChangeTo = "plan_pro"
			}),
		}, wantKind: OutcomeFail, wantCode: ErrorCodePendingChange},
		{name: "phases", subs: []SubscriptionFact{
			with(active("sub_1", "plan_basic"), func(s *SubscriptionFact) { s.HasPhases = true }),
		}, wantKind: OutcomeFail, wantCode: ErrorCodeSubscriptionHasPhases},
		{name: "recorded changed and now on the plan", subs: []SubscriptionFact{active("sub_1", "plan_pro")},
			recorded: &types.FlowStepDecision{Decision: DecisionChanged, SubscriptionID: "sub_1", PreviousPlanID: "plan_basic"},
			wantKind: OutcomeChanged, wantSub: "sub_1", wantPrevious: "plan_basic"},
		{name: "recorded changed but not applied yet", subs: []SubscriptionFact{active("sub_1", "plan_basic")},
			recorded: &types.FlowStepDecision{Decision: DecisionChanged, SubscriptionID: "sub_1", PreviousPlanID: "plan_basic"},
			wantKind: OutcomeChange, wantSub: "sub_1", wantPrevious: "plan_basic"},
		{name: "recorded created and one subscription on the plan", onNone: OnNoneCreate, subs: []SubscriptionFact{active("sub_9", "plan_pro")},
			recorded: &types.FlowStepDecision{Decision: DecisionCreated},
			wantKind: OutcomeCreated, wantSub: "sub_9"},
		{name: "recorded created but not created yet", onNone: OnNoneCreate,
			recorded: &types.FlowStepDecision{Decision: DecisionCreated},
			wantKind: OutcomeCreate},
		{name: "recorded scheduled and the change still pending", subs: []SubscriptionFact{
			with(active("sub_1", "plan_basic"), func(s *SubscriptionFact) { s.PendingPlanChangeTo = "plan_pro" }),
		}, recorded: &types.FlowStepDecision{Decision: DecisionScheduled, SubscriptionID: "sub_1"},
			wantKind: OutcomeScheduled, wantSub: "sub_1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := DecideSubscription(SubscriptionFacts{
				CustomerID:    "cust_1",
				Subscriptions: tt.subs,
				Recorded:      tt.recorded,
				PlanID:        "plan_pro",
				ChangeAt:      tt.changeAt,
				OnNone:        tt.onNone,
			})

			assert.Equal(t, tt.wantKind, got.Kind)
			assert.Equal(t, tt.wantSub, got.SubscriptionID)
			assert.Equal(t, tt.wantPrevious, got.PreviousPlanID)
			assert.Equal(t, tt.wantSupersede, got.Supersede)
			if tt.wantCode == "" {
				assert.Nil(t, got.Err)
				return
			}
			require.NotNil(t, got.Err)
			assert.Equal(t, tt.wantCode, got.Err.Code)
		})
	}
}
