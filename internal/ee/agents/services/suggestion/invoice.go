package suggestion

import (
	"context"
	"sort"
	"strings"
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

const (
	SignalReferenceInNarration = "reference_in_narration"
	SignalExactAmount          = "exact_amount"
	SignalExactSubset          = "exact_subset"
	SignalOldestFirst          = "oldest_first"
)

const (
	confidenceReference       = 95
	confidenceDigitsReference = 80
	confidenceExactSubset     = 75
	confidenceExactAmount     = 70
	confidenceOldestFirst     = 50

	// minReferenceLength is the shortest invoice number, or digits of one, matched inside a narration.
	minReferenceLength = 4
	subsetPool         = 20
	subsetMaxSize      = 5
)

// InvoiceRequest is a payment and the open invoices of its customer it may pay.
type InvoiceRequest struct {
	Amount    decimal.Decimal
	Currency  string
	Narration string
	Invoices  []*InvoiceRecord
}

type InvoiceRecord struct {
	ID        string
	Number    string
	Remaining decimal.Decimal
	Currency  string
	DueDate   time.Time
}

// InvoiceSuggestionService suggests which open invoices a payment pays, by rules only: an invoice number in the
// narration, one invoice with the exact amount, one exact set of invoices, else the oldest invoices first.
type InvoiceSuggestionService struct{}

func NewInvoiceSuggestionService() SuggestionService[*InvoiceRequest] {
	return &InvoiceSuggestionService{}
}

func (s *InvoiceSuggestionService) Type() SuggestionType {
	return SuggestionTypeInvoice
}

func (s *InvoiceSuggestionService) IsConfigured() bool {
	return true
}

func (s *InvoiceSuggestionService) Suggest(_ context.Context, req *InvoiceRequest) (*Suggestion, error) {
	if req == nil || !req.Amount.IsPositive() {
		return nil, ierr.NewError("a positive payment amount is required").
			WithHint("There is no payment amount to match").
			Mark(ierr.ErrValidation)
	}
	open := s.oldestFirst(lo.Filter(req.Invoices, func(inv *InvoiceRecord, _ int) bool {
		return inv.Remaining.IsPositive() && strings.EqualFold(inv.Currency, req.Currency)
	}))
	if len(open) == 0 {
		return s.none(req, "No open invoice in "+strings.ToUpper(req.Currency)), nil
	}

	if referenced, confidence := s.byReference(open, req.Narration); len(referenced) > 0 {
		return s.split(req, referenced, confidence, "Invoice number in the narration", SignalReferenceInNarration), nil
	}

	exact := lo.Filter(open, func(inv *InvoiceRecord, _ int) bool { return inv.Remaining.Equal(req.Amount) })
	switch {
	case len(exact) == 1:
		return s.split(req, exact, confidenceExactAmount, "One open invoice has the exact amount", SignalExactAmount), nil
	case len(exact) > 1:
		return s.none(req, "More than one open invoice has the exact amount"), nil
	}

	switch subsets := s.exactSubsets(open, req.Amount); {
	case len(subsets) == 1:
		return s.split(req, subsets[0], confidenceExactSubset, "The invoices add up to the payment", SignalExactSubset), nil
	case len(subsets) > 1:
		return s.none(req, "More than one set of invoices adds up to the payment"), nil
	}

	return s.split(req, open, confidenceOldestFirst, "Oldest open invoices first", SignalOldestFirst), nil
}

// split applies the amount to the invoices in order; what is left after them is written off.
func (s *InvoiceSuggestionService) split(req *InvoiceRequest, invoices []*InvoiceRecord, confidence int, reason, signal string) *Suggestion {
	evidence := func() *SuggestionEvidence {
		return &SuggestionEvidence{Source: SuggestionSourceRules, Confidence: confidence, Signals: []string{signal}, Reason: reason}
	}
	out := &InvoiceSuggestion{Invoices: []*InvoiceCandidate{}, Evidence: evidence()}
	left := req.Amount
	for _, inv := range invoices {
		if !left.IsPositive() {
			break
		}
		apply := decimal.Min(left, inv.Remaining)
		left = left.Sub(apply)
		out.Invoices = append(out.Invoices, &InvoiceCandidate{InvoiceID: inv.ID, InvoiceNumber: inv.Number, Amount: apply, Evidence: evidence()})
	}
	out.WrittenOffAmount = left
	return &Suggestion{Type: SuggestionTypeInvoice, Invoice: out}
}

func (s *InvoiceSuggestionService) none(req *InvoiceRequest, reason string) *Suggestion {
	return &Suggestion{Type: SuggestionTypeInvoice, Invoice: &InvoiceSuggestion{
		Invoices:         []*InvoiceCandidate{},
		WrittenOffAmount: req.Amount,
		Evidence:         &SuggestionEvidence{Source: SuggestionSourceRules, Reason: reason},
	}}
}

// byReference returns the invoices whose numbers the narration names, ignoring separators, a letter prefix and
// leading zeros. A number matched only by its digits is less certain.
func (s *InvoiceSuggestionService) byReference(open []*InvoiceRecord, narration string) ([]*InvoiceRecord, int) {
	tokens := s.referenceTokens(narration)
	if len(tokens) == 0 {
		return nil, 0
	}
	var referenced []*InvoiceRecord
	confidence := confidenceReference
	for _, inv := range open {
		found, withLetters := s.mentions(s.referenceTokens(inv.Number), tokens)
		if !found {
			continue
		}
		referenced = append(referenced, inv)
		if !withLetters {
			confidence = confidenceDigitsReference
		}
	}
	return referenced, confidence
}

// mentions reports whether the narration has the number's tokens in order, whole or without a letter prefix, and
// whether letters were part of the match.
func (s *InvoiceSuggestionService) mentions(number, narration []string) (bool, bool) {
	for k := 0; k < len(number); k++ {
		rest := number[k:]
		letters := len(strings.Join(rest, "")) - s.digitCount(rest)
		if k > 0 && s.digitCount(number[:k]) > 0 {
			// Dropping digits ("2025" of "2025-AB-5678") leaves another invoice's number possible.
			letters = 0
		}
		specific := s.digitCount(rest) >= minReferenceLength || (letters > 0 && s.digitCount(rest) > 0 && len(strings.Join(rest, "")) >= minReferenceLength)
		if specific && s.containsRun(narration, rest) {
			return true, letters > 0
		}
	}
	return false, false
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
	return lo.SumBy(tokens, func(t string) int { return lo.Ternary(t[0] >= '0' && t[0] <= '9', len(t), 0) })
}

// exactSubsets returns the smallest sets of 2 to 5 of the oldest invoices whose open amounts add up to amount.
func (s *InvoiceSuggestionService) exactSubsets(open []*InvoiceRecord, amount decimal.Decimal) [][]*InvoiceRecord {
	pool := open[:min(len(open), subsetPool)]
	for size := 2; size <= subsetMaxSize && size <= len(pool); size++ {
		var found [][]*InvoiceRecord
		var walk func(start int, chosen []*InvoiceRecord, sum decimal.Decimal)
		walk = func(start int, chosen []*InvoiceRecord, sum decimal.Decimal) {
			if len(chosen) == size {
				if sum.Equal(amount) {
					found = append(found, append([]*InvoiceRecord(nil), chosen...))
				}
				return
			}
			for i := start; i < len(pool); i++ {
				if next := sum.Add(pool[i].Remaining); next.LessThanOrEqual(amount) {
					walk(i+1, append(chosen, pool[i]), next)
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
