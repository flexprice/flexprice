package flow

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValueJSON(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		check   func(t *testing.T, v Value)
		wantErr bool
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
		{name: "nested or", in: `{"$ref":"input.x","$or":{"$ref":"input.y","$or":"z"}}`, wantErr: true},
		{name: "extra key next to ref", in: `{"$ref":"input.x","extra":1}`, wantErr: true},
		{name: "or without ref", in: `{"$or":"z"}`, wantErr: true},
		{name: "group in or", in: `{"$ref":"input.x","$or":{"a":"b"}}`, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var v Value
			err := json.Unmarshal([]byte(tt.in), &v)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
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
				ShowWhen   map[string]string `json:"x-show-when"`
				Properties struct {
					BillingPeriod struct {
						Enum []string `json:"enum"`
					} `json:"billing_period"`
					Currency struct {
						Format string `json:"x-format"`
					} `json:"currency"`
				} `json:"properties"`
			} `json:"create"`
		} `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(raw, &schema))

	assert.Equal(t, []string{"MONTHLY", "ANNUAL", "WEEKLY", "DAILY", "QUARTERLY", "HALF_YEARLY"}, schema.Properties.Create.Properties.BillingPeriod.Enum)
	assert.Equal(t, "plan", schema.Properties.PlanID.Entity)
	assert.Equal(t, map[string]string{"on_none": "create"}, schema.Properties.Create.ShowWhen)
	assert.Equal(t, "currency", schema.Properties.Create.Properties.Currency.Format)
	assert.ElementsMatch(t, []string{"customer_id", "plan_id", "change", "on_none"}, schema.Required)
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
