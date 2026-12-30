package invoice

import (
	"context"
	"fmt"
	"sort"
	"strings"

	suggestiondomain "github.com/flexprice/flexprice/internal/domain/suggestion"
	"github.com/flexprice/flexprice/internal/ee/agents/services/suggestion"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// InvoiceSuggestionService suggests which open invoices a payment pays, by rules only: invoice numbers in the
// narration when the payment fits them, one invoice with the exact amount, one exact set of invoices, else the
// named invoices and then the oldest first. "Oldest" is the earliest due date, so the most overdue invoice comes
// first. When several invoices or sets fit equally, the most overdue one is still suggested, marked ambiguous.
type InvoiceSuggestionService struct{}

func NewInvoiceSuggestionService() suggestion.SuggestionService[*InvoiceRequest] {
	return &InvoiceSuggestionService{}
}

func (s *InvoiceSuggestionService) Type() types.SuggestionType {
	return types.SuggestionTypeInvoice
}

func (s *InvoiceSuggestionService) IsConfigured() bool {
	return true
}

// Suggest returns one suggestion per item, in item order.
func (s *InvoiceSuggestionService) Suggest(_ context.Context, req *InvoiceRequest) ([]*suggestiondomain.Suggestion, error) {
	if err := s.validateRequest(req); err != nil {
		return nil, err
	}
	return lo.Map(req.Items, func(q *InvoiceQuery, _ int) *suggestiondomain.Suggestion { return s.suggest(q) }), nil
}

func (s *InvoiceSuggestionService) suggest(q *InvoiceQuery) *suggestiondomain.Suggestion {
	open := s.oldestFirst(lo.Filter(q.Invoices, func(inv *InvoiceRecord, _ int) bool { return inv.Remaining.IsPositive() }))
	if len(open) == 0 {
		return s.none(q, "", "No open invoice")
	}
	inCurrency := lo.Filter(open, func(inv *InvoiceRecord, _ int) bool { return strings.EqualFold(inv.Currency, q.Currency) })

	referenced, digitsOnly, ambiguous := s.byReference(open, q.Narration)
	if ambiguous {
		named := lo.Filter(referenced, func(inv *InvoiceRecord, _ int) bool { return strings.EqualFold(inv.Currency, q.Currency) })
		// The invoice the payment pays in full goes before an older one it would only part-pay.
		owesExactly := lo.Filter(named, func(inv *InvoiceRecord, _ int) bool { return inv.Remaining.Equal(q.Amount) })
		if len(owesExactly) == 1 {
			return s.split(q, owesExactly, confidenceAmbiguous, "More than one invoice has the number in the narration; %s owes exactly the payment", SignalAmbiguous)
		}
		if len(owesExactly) > 1 {
			named = owesExactly
		}
		if len(named) > 0 {
			return s.split(q, named[:1], confidenceAmbiguous, "More than one invoice has the number in the narration; %s is the most overdue", SignalAmbiguous)
		}
	}
	if lo.SomeBy(referenced, func(inv *InvoiceRecord) bool { return !strings.EqualFold(inv.Currency, q.Currency) }) {
		return s.none(q, SignalCurrencyMismatch, "The invoice in the narration is in another currency")
	}

	exact := lo.Filter(inCurrency, func(inv *InvoiceRecord, _ int) bool { return inv.Remaining.Equal(q.Amount) })
	owed := decimal.Zero
	for _, inv := range referenced {
		owed = owed.Add(inv.Remaining)
	}
	// A reference stands when the payment fits it; one matched only by digits gives way to another invoice
	// with the exact amount.
	if len(referenced) > 0 && q.Amount.LessThanOrEqual(owed) && (!digitsOnly || len(exact) != 1 || lo.Contains(referenced, exact[0])) {
		if digitsOnly {
			return s.split(q, referenced, confidenceDigitsReference, "The digits of "+numbers(referenced)+" are in the narration", SignalDigitsReference)
		}
		return s.split(q, referenced, confidenceReference, numbers(referenced)+isOrAre(referenced)+"in the narration", SignalReference)
	}

	switch {
	case len(exact) == 1:
		return s.split(q, exact, confidenceExactAmount, numbers(exact)+" owes exactly the payment", SignalExactAmount)
	case len(exact) > 1:
		return s.split(q, exact[:1], confidenceAmbiguous, "More than one open invoice has the exact amount; %s is the most overdue", SignalAmbiguous)
	}
	if len(inCurrency) == 0 {
		return s.none(q, SignalCurrencyMismatch, "No open invoice in "+strings.ToUpper(q.Currency))
	}
	if len(inCurrency) <= subsetPool {
		switch subsets := s.exactSubsets(inCurrency, q.Amount); {
		case len(subsets) == 1:
			return s.split(q, subsets[0], confidenceExactSubset, numbers(subsets[0])+" add up to the payment", SignalExactSubset)
		case len(subsets) > 1:
			return s.split(q, subsets[0], confidenceAmbiguous, "More than one set of invoices adds up to the payment; %s are the most overdue", SignalAmbiguous)
		}
	}

	if len(referenced) > 0 {
		ordered := append(append([]*InvoiceRecord{}, referenced...), lo.Without(inCurrency, referenced...)...)
		return s.split(q, ordered, confidenceOldestFirst, numbers(referenced)+" from the narration first, then the oldest open invoices", SignalOldestFirst)
	}
	return s.split(q, inCurrency, confidenceOldestFirst, "Pays the oldest open invoices first: %s", SignalOldestFirst)
}

// split applies the amount to the invoices in order; what is left after them stays unapplied. A %s in reason names
// the invoices paid.
func (s *InvoiceSuggestionService) split(q *InvoiceQuery, invoices []*InvoiceRecord, confidence int, reason, signal string) *suggestiondomain.Suggestion {
	out := &suggestiondomain.InvoiceSuggestion{
		Invoices: []*suggestiondomain.InvoiceCandidate{},
		Evidence: &suggestiondomain.SuggestionEvidence{Source: types.SuggestionSourceRules, Confidence: confidence, Signals: []string{signal}, Reason: reason},
	}
	left := q.Amount
	for _, inv := range invoices {
		if !left.IsPositive() {
			break
		}
		apply := decimal.Min(left, inv.Remaining)
		left = left.Sub(apply)
		out.Invoices = append(out.Invoices, &suggestiondomain.InvoiceCandidate{
			InvoiceID:       inv.ID,
			InvoiceNumber:   inv.Number,
			Amount:          apply,
			AmountRemaining: lo.ToPtr(inv.Remaining),
		})
	}
	out.UnappliedAmount = left
	if strings.Contains(reason, "%s") {
		paid := lo.Map(out.Invoices, func(c *suggestiondomain.InvoiceCandidate, _ int) string {
			return lo.CoalesceOrEmpty(c.InvoiceNumber, c.InvoiceID)
		})
		out.Evidence.Reason = fmt.Sprintf(reason, strings.Join(paid, ", "))
	}
	if left.IsPositive() {
		out.Evidence.Reason += "; the payment is more than they owe, " + left.String() + " stays unapplied"
	}
	return &suggestiondomain.Suggestion{Type: types.SuggestionTypeInvoice, Invoice: out}
}

// none is no pick; signal says why, when there is a reason beyond no open invoice.
func (s *InvoiceSuggestionService) none(q *InvoiceQuery, signal, reason string) *suggestiondomain.Suggestion {
	return &suggestiondomain.Suggestion{Type: types.SuggestionTypeInvoice, Invoice: &suggestiondomain.InvoiceSuggestion{
		Invoices:        []*suggestiondomain.InvoiceCandidate{},
		UnappliedAmount: q.Amount,
		Evidence:        &suggestiondomain.SuggestionEvidence{Source: types.SuggestionSourceRules, Signals: lo.Compact([]string{signal}), Reason: reason},
	}}
}

// byReference returns the invoices whose numbers the narration names, oldest first, ignoring separators, a letter
// prefix and leading zeros. Matches with letters win over matches by digits only; two invoices named by the same
// text are ambiguous, and are still returned.
func (s *InvoiceSuggestionService) byReference(open []*InvoiceRecord, narration string) ([]*InvoiceRecord, bool, bool) {
	tokens := s.referenceTokens(narration)
	if len(tokens) == 0 {
		return nil, false, false
	}
	type hit struct {
		invoice *InvoiceRecord
		needle  string
		letters bool
	}
	var hits []hit
	for _, inv := range open {
		if needle, letters, ok := s.mentions(s.referenceTokens(inv.Number), tokens); ok {
			hits = append(hits, hit{invoice: inv, needle: needle, letters: letters})
		}
	}
	if lo.SomeBy(hits, func(h hit) bool { return h.letters }) {
		hits = lo.Filter(hits, func(h hit, _ int) bool { return h.letters })
	}
	referenced := lo.Map(hits, func(h hit, _ int) *InvoiceRecord { return h.invoice })
	ambiguous := len(lo.UniqBy(hits, func(h hit) string { return h.needle })) < len(hits)
	return referenced, len(hits) > 0 && !hits[0].letters, ambiguous
}

// mentions finds the number's tokens in the narration, whole or without a letter prefix. Dropping a prefix that
// holds digits ("2025" of "2025-AB-5678") is never done: the rest could be another invoice's number.
func (s *InvoiceSuggestionService) mentions(number, narration []string) (string, bool, bool) {
	for k := 0; k < len(number) && s.digitCount(number[:k]) == 0; k++ {
		rest := number[k:]
		length, digits := len(strings.Join(rest, "")), s.digitCount(rest)
		letters := length - digits
		specific := digits >= minReferenceLength || (letters > 0 && digits > 0 && length >= minReferenceLength)
		if specific && s.containsRun(narration, rest) {
			return strings.Join(rest, " "), letters > 0, true
		}
	}
	return "", false, false
}

// referenceTokens splits text into upper-case letter runs and digit runs without leading zeros:
// "INV-202611-00002" and "inv202611/2" both give [INV 202611 2].
func (s *InvoiceSuggestionService) referenceTokens(text string) []string {
	var tokens []string
	var current strings.Builder
	digits := false
	flush := func() {
		if current.Len() == 0 {
			return
		}
		token := current.String()
		if digits {
			token = lo.Ternary(strings.TrimLeft(token, "0") == "", "0", strings.TrimLeft(token, "0"))
		}
		tokens = append(tokens, token)
		current.Reset()
	}
	for _, r := range strings.ToUpper(text) {
		isDigit := r >= '0' && r <= '9'
		isLetter := r >= 'A' && r <= 'Z'
		switch {
		case !isDigit && !isLetter:
			flush()
		case current.Len() > 0 && isDigit != digits:
			flush()
			current.WriteRune(r)
		default:
			current.WriteRune(r)
		}
		digits = isDigit
	}
	flush()
	return tokens
}

func (s *InvoiceSuggestionService) containsRun(haystack, needle []string) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if strings.Join(haystack[i:i+len(needle)], " ") == strings.Join(needle, " ") {
			return true
		}
	}
	return false
}

func (s *InvoiceSuggestionService) digitCount(tokens []string) int {
	count := 0
	for _, t := range tokens {
		if t[0] >= '0' && t[0] <= '9' {
			count += len(t)
		}
	}
	return count
}

// exactSubsets returns the smallest sets of 2 to 5 invoices whose open amounts add up to amount.
func (s *InvoiceSuggestionService) exactSubsets(invoices []*InvoiceRecord, amount decimal.Decimal) [][]*InvoiceRecord {
	for size := 2; size <= subsetMaxSize && size <= len(invoices); size++ {
		var found [][]*InvoiceRecord
		var walk func(start int, chosen []*InvoiceRecord, sum decimal.Decimal)
		walk = func(start int, chosen []*InvoiceRecord, sum decimal.Decimal) {
			if len(chosen) == size {
				if sum.Equal(amount) {
					found = append(found, append([]*InvoiceRecord(nil), chosen...))
				}
				return
			}
			for i := start; i < len(invoices); i++ {
				if next := sum.Add(invoices[i].Remaining); next.LessThanOrEqual(amount) {
					walk(i+1, append(chosen, invoices[i]), next)
				}
			}
		}
		walk(0, nil, decimal.Zero)
		if len(found) > 0 {
			return found
		}
	}
	return nil
}

func (s *InvoiceSuggestionService) oldestFirst(invoices []*InvoiceRecord) []*InvoiceRecord {
	sorted := append([]*InvoiceRecord(nil), invoices...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if !sorted[i].DueDate.Equal(sorted[j].DueDate) {
			return sorted[i].DueDate.Before(sorted[j].DueDate)
		}
		return sorted[i].ID < sorted[j].ID
	})
	return sorted
}

func (s *InvoiceSuggestionService) validateRequest(req *InvoiceRequest) error {
	if req == nil || len(req.Items) == 0 {
		return ierr.NewError("items are required").
			WithHint("There is no payment to match").
			Mark(ierr.ErrValidation)
	}
	for i, q := range req.Items {
		if q == nil || !q.Amount.IsPositive() || strings.TrimSpace(q.Currency) == "" {
			return ierr.NewErrorf("item %d needs a positive amount and a currency", i).
				WithHint("Each payment needs a positive amount and a currency").
				Mark(ierr.ErrValidation)
		}
	}
	return nil
}

// numbers names the invoices by number, or by id when one has no number.
func numbers(invoices []*InvoiceRecord) string {
	names := lo.Map(invoices, func(inv *InvoiceRecord, _ int) string { return lo.CoalesceOrEmpty(inv.Number, inv.ID) })
	return strings.Join(names, ", ")
}

func isOrAre(invoices []*InvoiceRecord) string {
	if len(invoices) > 1 {
		return " are "
	}
	return " is "
}
