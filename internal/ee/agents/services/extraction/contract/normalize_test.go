package contract

import (
	"testing"

	"github.com/flexprice/flexprice/internal/ee/agents/services/extraction"
	"github.com/flexprice/flexprice/internal/types"

	"github.com/stretchr/testify/require"
)

func term(v string) extraction.Term {
	return extraction.Term{Value: v, Confidence: 90, Page: 3, Quote: v, Options: []string{}}
}

func TestMarkWaived(t *testing.T) {
	low := func(v, quote string) extraction.Term {
		return extraction.Term{Value: v, Confidence: 34, Page: 1, Quote: quote, Options: []string{}}
	}
	tests := []struct {
		name       string
		structure  string
		charge     string
		amount     extraction.Term
		readWaived bool
		wantConf   int
		wantNote   string
		wantWaived bool
	}{
		{name: "waived in billing structure", structure: "Monthly annual usage fee; setup/platform fees waived", charge: "Platform fee", amount: low("0", "$0"), wantConf: highLabelConfidence, wantNote: noteWaived, wantWaived: true},
		{name: "structure waiver for another charge kept", structure: "Monthly annual usage fee; setup/platform fees waived", charge: "Usage fee", amount: low("0", "$0"), wantConf: 34},
		{name: "structure waiver without a charge name kept", structure: "Setup fees waived", amount: low("0", "$0"), wantConf: 34},
		{name: "waived in own quote", structure: "Monthly fee", charge: "Setup fee", amount: low("0", "Setup fee: waived"), wantConf: highLabelConfidence, wantNote: noteWaived, wantWaived: true},
		{name: "not waived in own quote kept", structure: "Monthly fee", charge: "Setup fee", amount: low("0", "Setup fee: not waived"), wantConf: 34},
		{name: "negated structure waiver kept", structure: "Setup fee won't be waived", charge: "Setup fee", amount: low("0", "$0"), wantConf: 34},
		{name: "no waiver in structure kept", structure: "No waiver of the setup fee", charge: "Setup fee", amount: low("0", "$0"), wantConf: 34},
		{name: "cannot be waived kept", structure: "Monthly fee", charge: "Setup fee", amount: low("0", "Setup fee cannot be waived"), wantConf: 34},
		{name: "not a waiver kept", structure: "Monthly fee", charge: "Setup fee", amount: low("0", "Setup fee: $0 (not a waiver)"), wantConf: 34},
		{name: "curly apostrophe in a negation kept", structure: "Setup fee won’t be waived", charge: "Setup fee", amount: low("0", "$0"), wantConf: 34},
		{name: "not waived with a price stays billed", structure: "Monthly fee", charge: "Setup fee", amount: low("10000", "Setup fee $10,000, not waived"), wantConf: 34},
		{name: "zero without waiver kept", structure: "Monthly fee", charge: "Setup fee", amount: low("0", "$0"), wantConf: 34},
		{name: "read as waived with only a zero quoted, still to check", structure: "Monthly fee", charge: "Setup fee", amount: low("0", "$0"), readWaived: true, wantConf: 34, wantWaived: true},
		{name: "read as waived against its own quote", structure: "Monthly fee", charge: "Setup fee", amount: low("0", "The setup fee is $0 and is not waived"), readWaived: true, wantConf: 34},
		{name: "read as waived against the billing structure", structure: "Setup fee won't be waived", charge: "Setup fee", amount: low("0", "$0"), readWaived: true, wantConf: 34},
		{name: "read as waived, another charge is not", structure: "Usage fee is not waived", charge: "Setup fee", amount: low("0", "$0"), readWaived: true, wantConf: 34, wantWaived: true},
		{name: "read as waived with a price stays billed", structure: "Monthly fee", charge: "Setup fee", amount: low("500", "$500"), readWaived: true, wantConf: 34},
		{name: "non-zero untouched", structure: "setup fees waived", charge: "Setup fee", amount: low("500", "$500"), wantConf: 34},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &extraction.Result{
				Billing: extraction.Billing{Structure: term(tt.structure)},
				Charges: []extraction.Charge{{Kind: types.ContractChargeKindRecurringFixed, Name: term(tt.charge), Amount: tt.amount, Waived: tt.readWaived}},
			}
			extractor().markWaived(r)
			require.Equal(t, tt.wantConf, r.Charges[0].Amount.Confidence)
			require.Equal(t, tt.wantNote, r.Charges[0].Amount.Note)
			require.Equal(t, tt.wantWaived, r.Charges[0].Waived)
			require.Equal(t, tt.amount.Value, r.Charges[0].Amount.Value)
		})
	}
}

func TestAssumeAdvance(t *testing.T) {
	tests := []struct {
		name        string
		timing      extraction.Term
		wantValue   string
		wantDerived bool
		wantNote    string
	}{
		{name: "stated in arrears kept", timing: term(BillingTimingArrears), wantValue: BillingTimingArrears},
		{name: "stated in advance kept", timing: term(BillingTimingAdvance), wantValue: BillingTimingAdvance},
		{name: "not stated assumed in advance", timing: extraction.Term{Options: []string{}}, wantValue: BillingTimingAdvance, wantDerived: true, wantNote: noteTimingAssumed},
		{name: "ambiguous options kept", timing: extraction.Term{Options: []string{BillingTimingAdvance, BillingTimingArrears}}},
		{name: "value not allowed assumed in advance with its note", timing: extraction.Term{Options: []string{}, Note: `Read as "quarterly", which is not an allowed value.`},
			wantValue: BillingTimingAdvance, wantDerived: true, wantNote: `Read as "quarterly", which is not an allowed value. ` + noteTimingAssumed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &extraction.Result{Charges: []extraction.Charge{{Kind: types.ContractChargeKindRecurringFixed, BillingTiming: tt.timing}}}
			extractor().assumeAdvance(r)
			got := r.Charges[0].BillingTiming
			require.Equal(t, tt.wantValue, got.Value)
			require.Equal(t, tt.wantDerived, got.Derived)
			require.Equal(t, tt.wantNote, got.Note)
		})
	}
}
