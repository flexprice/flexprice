package contract

import (
	"regexp"
	"strings"
	"unicode"

	"github.com/flexprice/flexprice/internal/ee/agents/services/extraction"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

const (
	noteWaived        = "Waived in the contract."
	noteTimingAssumed = "Not in the contract; assumed in advance."

	waivedMarker = "waive"
)

var negatedWaiver = regexp.MustCompile(`(\bnot|\bcannot|\bnever|\bno|\bwithout|\bnon|n['’]t)[\s-]+(be\s+)?waiv`)

var genericChargeWords = map[string]bool{"fee": true, "fees": true, "charge": true, "charges": true}

// joinAddress writes the address parts on one line, e.g. "1200 Harbor Boulevard, Seattle, WA, 98101, US".
// It is as sure as its least certain part.
func (s *ContractExtractionService) joinAddress(c *extraction.Customer) {
	joined := extraction.Term{Options: []string{}}
	values, quotes := []string{}, []string{}
	for _, part := range []extraction.Term{c.AddressLine1, c.AddressLine2, c.City, c.State, c.PostalCode, c.Country} {
		if !part.IsSet() {
			continue
		}
		values = append(values, part.Value)
		if part.Page == 0 {
			continue
		}
		if joined.Page == 0 {
			joined.Page, joined.Confidence = part.Page, part.Confidence
		}
		joined.Confidence = min(joined.Confidence, part.Confidence)
		joined.Boxes = append(joined.Boxes, part.Boxes...)
		quotes = append(quotes, strings.TrimRight(part.Quote, ", "))
	}
	joined.Value = strings.Join(values, ", ")
	joined.Quote = strings.Join(lo.Uniq(quotes), ", ")
	joined.Boxes = lo.Uniq(joined.Boxes)
	c.BillingAddress = joined
}

// markWaived marks a zero amount as waived and raises its confidence when the contract says the fee is waived,
// either in the charge's own evidence or in the overall billing structure.
func (s *ContractExtractionService) markWaived(r *extraction.Result) {
	structureWaivers := s.waiverClauses(r.Billing.Structure.Value, r.Billing.Structure.Quote)
	for i := range r.Charges {
		ch := &r.Charges[i]
		amount, err := decimal.NewFromString(ch.Amount.Value)
		if err != nil || !amount.IsZero() {
			ch.Waived = false
			continue
		}
		ownWaiver := len(s.waiverClauses(ch.Amount.Quote, ch.Name.Quote, ch.Name.Value)) > 0
		if !ownWaiver && !s.namesCharge(structureWaivers, ch.Name.Value) {
			continue
		}
		ch.Waived = true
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

func (s *ContractExtractionService) waiverClauses(texts ...string) []string {
	clauses := []string{}
	for _, t := range texts {
		for _, clause := range strings.FieldsFunc(strings.ToLower(t), func(r rune) bool { return r == ';' || r == '.' || r == '\n' }) {
			if strings.Contains(clause, waivedMarker) && !negatedWaiver.MatchString(clause) {
				clauses = append(clauses, clause)
			}
		}
	}
	return clauses
}

func (s *ContractExtractionService) namesCharge(clauses []string, name string) bool {
	words := func(text string) []string {
		return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	}
	for _, clause := range clauses {
		clauseWords := words(clause)
		for _, word := range words(name) {
			if !genericChargeWords[word] && lo.Contains(clauseWords, word) {
				return true
			}
		}
	}
	return false
}

func (s *ContractExtractionService) appendNote(note, add string) string {
	return strings.TrimSpace(note + " " + add)
}
