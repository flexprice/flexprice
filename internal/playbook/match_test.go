package playbook

import (
	"encoding/json"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func conditions(t *testing.T, raw string) []Condition {
	t.Helper()
	cfg, err := ParseConfig(json.RawMessage(`{"steps":[{"name":"x","action":"send_email","tone":"firm"}],"conditions":` + raw + `}`))
	require.NoError(t, err)
	return cfg.Conditions
}

func TestMatches(t *testing.T) {
	bigUSD := NewSubject(decimal.RequireFromString("11000"), "USD", "send_invoice", []string{"vip"}, map[string]string{"segment": "enterprise"}, "be_1")
	smallEUR := NewSubject(decimal.RequireFromString("10000.00"), "eur", "charge_automatically", nil, nil, "")

	tests := []struct {
		name  string
		conds string
		big   bool
		small bool
	}{
		{"no conditions match everything", `[]`, true, true},
		{"amount over a threshold in its currency", `[{"field":"invoice.amount_due","op":"gt","value":"10000","currency":"USD"}]`, true, false},
		{"amount threshold is exact, not float", `[{"field":"invoice.amount_due","op":"gte","value":"10000","currency":"eur"}]`, false, true},
		{"currency", `[{"field":"invoice.currency","op":"eq","value":"EUR"}]`, false, true},
		{"payment method", `[{"field":"invoice.payment_method_type","op":"neq","value":"send_invoice"}]`, false, true},
		{"tag", `[{"field":"customer.tags","op":"contains","value":"vip"}]`, true, false},
		{"missing tag", `[{"field":"customer.tags","op":"not_contains","value":"vip"}]`, false, true},
		{"metadata", `[{"field":"customer.metadata.segment","op":"eq","value":"enterprise"}]`, true, false},
		{"metadata value with quotes", `[{"field":"customer.metadata.segment","op":"neq","value":"a\"b"}]`, true, true},
		{"billing entity", `[{"field":"customer.billing_entity_id","op":"eq","value":"be_1"}]`, true, false},
		{"all conditions must pass", `[{"field":"customer.tags","op":"contains","value":"vip"},{"field":"invoice.currency","op":"eq","value":"eur"}]`, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conds := conditions(t, tt.conds)
			got, err := Matches(conds, bigUSD)
			require.NoError(t, err)
			assert.Equal(t, tt.big, got, "11000 USD")
			got, err = Matches(conds, smallEUR)
			require.NoError(t, err)
			assert.Equal(t, tt.small, got, "10000 EUR")
		})
	}
}

func TestMatchPlaybookFirstMatchWins(t *testing.T) {
	candidates := []Candidate{
		{
			PlaybookID: "high",
			Config:     Config{Conditions: conditions(t, `[{"field":"invoice.amount_due","op":"gt","value":"10000","currency":"usd"}]`)},
		},
		{
			PlaybookID: "enterprise",
			Config:     Config{Conditions: conditions(t, `[{"field":"customer.metadata.segment","op":"eq","value":"enterprise"}]`)},
		},
		{
			PlaybookID: "catch_all",
			IsDefault:  true,
			Config:     CatchAllConfig(),
		},
	}
	tests := []struct {
		amount string
		meta   map[string]string
		want   string
	}{
		{"11000", map[string]string{"segment": "enterprise"}, "high"},
		{"500", map[string]string{"segment": "enterprise"}, "enterprise"},
		{"500", nil, "catch_all"},
	}
	for _, tt := range tests {
		got, ok, err := MatchPlaybook(candidates, NewSubject(decimal.RequireFromString(tt.amount), "usd", "", nil, tt.meta, ""))
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, tt.want, got.PlaybookID)
	}

	_, ok, err := MatchPlaybook(candidates[:1], NewSubject(decimal.NewFromInt(1), "usd", "", nil, nil, ""))
	require.NoError(t, err)
	assert.False(t, ok)
}
