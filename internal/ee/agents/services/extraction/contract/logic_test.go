package contract

import (
	"encoding/json"
	"testing"

	"github.com/flexprice/flexprice/internal/ee/agents/services/extraction"
	"github.com/flexprice/flexprice/internal/types"

	"github.com/stretchr/testify/require"
)

func TestSanitizeTerm(t *testing.T) {
	tests := []struct {
		name    string
		in      extraction.Term
		allowed []string
		want    extraction.Term
	}{
		{name: "clamps confidence", in: extraction.Term{Value: "x", Confidence: 140, Page: 2}, want: extraction.Term{Value: "x", Confidence: 100, Page: 2, Options: []string{}}},
		{name: "negative page", in: extraction.Term{Value: "x", Confidence: 50, Page: -3}, want: extraction.Term{Value: "x", Confidence: 50, Page: 0, Options: []string{}}},
		{name: "missing clears evidence", in: extraction.Term{Confidence: 80, Page: 4, Quote: "q"}, want: extraction.Term{Options: []string{}}},
		{name: "options keep evidence", in: extraction.Term{Confidence: 70, Page: 9, Quote: "tiered", Options: []string{" A ", ""}},
			want: extraction.Term{Confidence: 70, Page: 9, Quote: "tiered", Options: []string{"A"}}},
		{name: "enum case folded", in: extraction.Term{Value: "quarterly", Confidence: 90, Page: 1}, allowed: billingPeriods,
			want: extraction.Term{Value: "QUARTERLY", Confidence: 90, Page: 1, Options: []string{}}},
		{name: "enum invalid cleared", in: extraction.Term{Value: "fortnightly", Confidence: 90, Page: 1, Quote: "q"}, allowed: billingPeriods,
			want: extraction.Term{Options: []string{}, Note: `Read as "fortnightly", which is not an allowed value.`}},
		{name: "missing clears boxes", in: extraction.Term{Confidence: 80, Page: 4, Quote: "q", Boxes: []extraction.Box{{Page: 4, Width: 0.1, Height: 0.1}}},
			want: extraction.Term{Options: []string{}}},
		{name: "enum invalid clears boxes", in: extraction.Term{Value: "fortnightly", Confidence: 90, Page: 1, Quote: "q", Boxes: []extraction.Box{{Page: 1, Width: 0.2, Height: 0.1}}}, allowed: billingPeriods,
			want: extraction.Term{Options: []string{}, Note: `Read as "fortnightly", which is not an allowed value.`}},
		{name: "derived flag dropped", in: extraction.Term{Value: "x", Confidence: 90, Page: 1, Derived: true}, want: extraction.Term{Value: "x", Confidence: 90, Page: 1, Options: []string{}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.in
			extractor().sanitizeTerm(&got, tt.allowed)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestSanitize_ResultShape(t *testing.T) {
	r := &extraction.Result{Documents: []extraction.Document{{Type: "SOW", PageStart: -1}, {Type: "brochure"}}, Charges: []extraction.Charge{{Kind: "Subscription"}}}
	extractor().sanitize(r)
	require.Equal(t, DocumentTypeOther, r.Documents[0].Type)
	require.Equal(t, 0, r.Documents[0].PageStart)
	require.Equal(t, DocumentTypeOther, r.Documents[1].Type)
	require.Empty(t, r.Charges[0].Kind)
	require.NotNil(t, r.Charges[0].Tiers)
	require.NotNil(t, r.Commitments)
	require.NotNil(t, r.Doubts)
}

func TestResponseSchema_Shape(t *testing.T) {
	var root map[string]any
	require.NoError(t, json.Unmarshal(extractor().schema, &root))

	var walk func(path string, node map[string]any)
	walk = func(path string, node map[string]any) {
		switch node["type"] {
		case "object":
			for k, v := range node["properties"].(map[string]any) {
				walk(path+"."+k, v.(map[string]any))
			}
		case "array":
			walk(path+"[]", node["items"].(map[string]any))
		default:
			require.NotEmpty(t, node["description"], "every leaf needs a description at %s", path)
		}
	}
	walk("$", root)

	props := root["properties"].(map[string]any)
	for _, k := range []string{"documents", "contract_type", "customer", "term", "billing", "charges", "credits", "doubts"} {
		require.Contains(t, props, k)
	}
	for _, k := range []string{"commitments", "service_levels", "customer_match", "derived"} {
		require.NotContains(t, props, k)
	}
	charge := props["charges"].(map[string]any)["items"].(map[string]any)
	require.Equal(t, []any{string(types.ContractChargeKindRecurringFixed), string(types.ContractChargeKindOneTime)}, charge["properties"].(map[string]any)["kind"].(map[string]any)["enum"])
	require.Contains(t, charge["properties"], "list_amount")
	customer := props["customer"].(map[string]any)["properties"].(map[string]any)
	for _, k := range []string{"address_line1", "address_line2", "address_city", "address_state", "address_postal_code", "address_country", "primary_contact"} {
		require.Contains(t, customer, k)
	}
	require.NotContains(t, customer, "billing_address")
	for _, k := range []string{"included_quantity", "unit", "tier_mode", "tiers"} {
		require.NotContains(t, charge["properties"], k)
	}
}

func TestSanitize_Address(t *testing.T) {
	sure := func(v string) extraction.Term {
		return extraction.Term{Value: v, Confidence: 95, Page: 2, Quote: v + ","}
	}
	tests := []struct {
		name        string
		in          extraction.Customer
		wantCountry string
		wantJoined  string
		wantConf    int
	}{
		{name: "full", in: extraction.Customer{Address: extraction.Address{Line1: sure("1200 Harbor Boulevard"), Line2: sure("Suite 4"), City: sure("Seattle"), State: sure("WA"), PostalCode: sure("98101"), Country: sure("US")}},
			wantCountry: "US", wantJoined: "1200 Harbor Boulevard, Suite 4, Seattle, WA, 98101, US", wantConf: 95},
		{name: "partial", in: extraction.Customer{Address: extraction.Address{City: sure("Berlin"), Country: sure("DE")}}, wantCountry: "DE", wantJoined: "Berlin, DE", wantConf: 95},
		{name: "missing", in: extraction.Customer{LegalName: sure("Northwind Health, Inc.")}},
		{name: "three-letter country", in: extraction.Customer{Address: extraction.Address{Country: sure("usa")}}, wantCountry: "US", wantJoined: "usa", wantConf: 95},
		{name: "UK is GB", in: extraction.Customer{Address: extraction.Address{Country: sure("UK")}}, wantCountry: "GB", wantJoined: "UK", wantConf: 95},
		{name: "country name cleared but kept in the joined address", in: extraction.Customer{Address: extraction.Address{City: sure("Berlin"), Country: sure("Germany")}}, wantJoined: "Berlin, Germany", wantConf: 95},
		{name: "region that is no country cleared", in: extraction.Customer{Address: extraction.Address{Country: sure("EU")}}, wantJoined: "EU", wantConf: 95},
		{name: "code customer creation refuses cleared", in: extraction.Customer{Address: extraction.Address{Country: sure("AC")}}, wantJoined: "AC", wantConf: 95},
		{name: "a part without a citation does not lower the confidence", in: extraction.Customer{Address: extraction.Address{City: sure("Seattle"), Country: extraction.Term{Value: "US"}}}, wantCountry: "US", wantJoined: "Seattle, US", wantConf: 95},
		{name: "as sure as the least certain part", in: extraction.Customer{Address: extraction.Address{City: sure("Seattle"), PostalCode: extraction.Term{Value: "98101", Confidence: 40, Page: 2}}}, wantJoined: "Seattle, 98101", wantConf: 40},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &extraction.Result{Customer: tt.in}
			extractor().sanitize(r)
			require.Equal(t, tt.wantCountry, r.Customer.Country.Value)
			require.Equal(t, tt.wantJoined, r.Customer.BillingAddress.Value)
			require.Equal(t, tt.wantConf, r.Customer.BillingAddress.Confidence)
			require.NotContains(t, r.Customer.BillingAddress.Quote, ",,")
			if tt.in.Country.IsSet() && tt.wantCountry == "" {
				require.Contains(t, r.Customer.Country.Note, "not an allowed value")
			}
		})
	}
}

func TestSanitize_PaymentTerms(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "canonical kept", in: "30 NET", want: "30 NET"},
		{name: "lowercase uppercased", in: "30 net", want: "30 NET"},
		{name: "due on receipt kept", in: "due_on_receipt", want: "DUE_ON_RECEIPT"},
		{name: "end of month kept", in: "END_OF_MONTH", want: "END_OF_MONTH"},
		{name: "end of next month kept", in: "END_OF_NEXT_MONTH", want: "END_OF_NEXT_MONTH"},
		{name: "zero days cleared", in: "0 NET", want: ""},
		{name: "free text cleared", in: "QUARTERLY PAYMENTS; NET 30", want: ""},
		{name: "out of range cleared", in: "400 NET", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &extraction.Result{}
			r.Billing.PaymentTerms = extraction.Term{Value: tt.in, Confidence: 90, Page: 1, Quote: "q"}
			extractor().sanitize(r)
			require.Equal(t, tt.want, r.Billing.PaymentTerms.Value)
			if tt.want == "" {
				require.Zero(t, r.Billing.PaymentTerms.Confidence)
				require.Contains(t, r.Billing.PaymentTerms.Note, "not an allowed value")
			}
		})
	}
}
