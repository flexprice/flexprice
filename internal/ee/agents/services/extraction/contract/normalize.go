package contract

import (
	"strings"

	"github.com/flexprice/flexprice/internal/ee/agents/services/extraction"
	"github.com/shopspring/decimal"
)

const (
	noteWaived        = "Waived in the contract."
	noteTimingAssumed = "Not in the contract; assumed in advance."

	waivedMarker = "waive"
)

// markWaived raises the confidence of a zero amount when the contract says the fee is waived,
// either in the charge's own evidence or in the overall billing structure.
func (s *ContractExtractionService) markWaived(r *extraction.Result) {
	structureWaives := s.mentionsWaiver(r.Billing.Structure.Value, r.Billing.Structure.Quote)
	for i := range r.Charges {
		ch := &r.Charges[i]
		amount, err := decimal.NewFromString(ch.Amount.Value)
		if err != nil || !amount.IsZero() {
			continue
		}
		if !structureWaives && !s.mentionsWaiver(ch.Amount.Quote, ch.Name.Quote, ch.Name.Value) {
			continue
		}
		ch.Amount.Confidence = max(ch.Amount.Confidence, highLabelConfidence)
		ch.Amount.Options = []string{}
		if !strings.Contains(ch.Amount.Note, noteWaived) {
			ch.Amount.Note = s.appendNote(ch.Amount.Note, noteWaived)
		}
		if ch.Amount.Page == 0 && r.Billing.Structure.Page > 0 {
			ch.Amount.Page, ch.Amount.Quote, ch.Amount.Boxes = r.Billing.Structure.Page, r.Billing.Structure.Quote, r.Billing.Structure.Boxes
		}
	}
}

// assumeAdvance bills a charge in advance when the contract doesn't say advance or arrears.
// The value is marked derived, so it isn't flagged for review.
func (s *ContractExtractionService) assumeAdvance(r *extraction.Result) {
	for i := range r.Charges {
		t := &r.Charges[i].BillingTiming
		if t.IsSet() || len(t.Options) > 0 {
			continue
		}
		*t = extraction.Term{Value: BillingTimingAdvance, Options: []string{}, Note: s.appendNote(t.Note, noteTimingAssumed), Derived: true}
	}
}

func (s *ContractExtractionService) mentionsWaiver(texts ...string) bool {
	for _, t := range texts {
		if strings.Contains(strings.ToLower(t), waivedMarker) {
			return true
		}
	}
	return false
}

func (s *ContractExtractionService) appendNote(note, add string) string {
	return strings.TrimSpace(note + " " + add)
}
