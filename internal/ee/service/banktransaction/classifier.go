package banktransaction

import (
	"regexp"
	"sort"
	"strings"
	"time"

	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// paymentClassifierVersion is stored with every classification; bump it when a rule changes.
const paymentClassifierVersion = "v4"

const (
	// classifierSubsetMax is the most invoices one line is matched across; classifierSubsetPool caps how many of a
	// customer's oldest open invoices the subset search looks at.
	classifierSubsetMax  = 5
	classifierSubsetPool = 20
	// classifierMinReference is the shortest invoice number core matched inside a narration.
	classifierMinReference = 4
)

// ruleConfidence is the confidence shown with a suggestion: it follows the rule that fired.
var ruleConfidence = map[types.MatchRule]decimal.Decimal{
	types.MatchRuleReference: decimal.RequireFromString("0.95"),
	types.MatchRuleAlias:     decimal.RequireFromString("0.90"),
	types.MatchRuleSubset:    decimal.RequireFromString("0.75"),
	types.MatchRuleAmount:    decimal.RequireFromString("0.70"),
	types.MatchRuleDuplicate: decimal.RequireFromString("0.80"),
	types.MatchRuleNone:      decimal.Zero,
	types.MatchRuleAI:        decimal.RequireFromString("0.60"),
}

// weakReferenceConfidence is a reference found only by its digits: weaker than a whole invoice number.
var weakReferenceConfidence = decimal.RequireFromString("0.80")

// paymentClassifier matches a bank line in two stages: first whose money it is (identifyCustomer), then which of that
// customer's open invoices it pays (matchInvoices). Each step must yield exactly one candidate or fall through; two
// qualifying candidates route the line to review. It only suggests; nothing is written to payments or invoices.
type paymentClassifier struct{}

// classifierInput is everything the classifier looks at for one bank statement line.
type classifierInput struct {
	line *bankline.BankTransaction
	// signals name the payer's customer: chosen by a person, an alias, the AI's pick, the payer name. The
	// classifier adds the invoice reference signal itself.
	signals []customerSignal
	// aiReferences are invoice numbers the AI read from the narration.
	aiReferences []string
	// open are the environment's open invoices in any currency; paid are recently settled ones, for double payments.
	open []*invoice.Invoice
	paid []*invoice.Invoice
	// duplicateOf is an earlier pending line that looks like the same money.
	duplicateOf string
	// claimed maps an invoice to an earlier line in this run already proposed to settle it in full.
	claimed map[string]string
}

// customerSource is a kind of customer signal, strongest first in customerSourceOrder.
type customerSource string

const (
	customerSourceNone customerSource = ""
	// customerSourcePayment is a customer a person chose for the line.
	customerSourcePayment   customerSource = "payment"
	customerSourceAlias     customerSource = "alias"
	customerSourceReference customerSource = "reference"
	customerSourceAI        customerSource = "ai"
	customerSourceName      customerSource = "name"
)

// customerSourceOrder ranks the signals; the customer is taken from the strongest one present.
var customerSourceOrder = []customerSource{customerSourcePayment, customerSourceAlias, customerSourceReference, customerSourceAI, customerSourceName}

// customerSignal is one source naming a customer for a bank statement line.
type customerSignal struct {
	source     customerSource
	customerID string
	detail     string
	// readByAI marks a reference signal found only in the invoice numbers the AI read, not in the narration itself.
	readByAI bool
}

// customerDecision is the customer stage's answer: the customer and the signal it came from, or unclear when signals
// name different customers.
type customerDecision struct {
	customerID string
	source     customerSource
	// readByAI is set when the customer came from invoice numbers only the AI read.
	readByAI bool
	signals  []customerSignal
	unclear  bool
	reasons  []string
}

// nonCustomerPattern spots credits that are not a customer paying: tax refunds and bank interest.
var nonCustomerPattern = regexp.MustCompile(`(?i)\b(itd\s*tax\s*refund|itdtax|income\s*tax\s*refund|tax\s*refund|tds\s*refund|gst\s*refund|it\s*refund)\b|\b(int\.?\s*pd|interest\s*(paid|credit|credited)|sb\s*int)\b`)

// classifierResult is a classification with the rule that produced it, the invoices it proposes, and the customer
// decision behind it.
type classifierResult struct {
	classification types.MatchClassification
	rule           types.MatchRule
	customerID     string
	candidates     []types.MatchCandidate
	// reasons explain a result that has no candidate to carry them.
	reasons  []string
	customer customerDecision
	// splitLeftToPerson: a person chose a customer the matcher did not find; nothing is applied for them.
	splitLeftToPerson bool
	// weakReference: the invoice numbers were found only by their digits.
	weakReference bool
}

// confidence is shown with the suggestion: the rule's, lower for a reference found only by its digits.
func (r classifierResult) confidence() decimal.Decimal {
	if r.weakReference {
		return weakReferenceConfidence
	}
	return ruleConfidence[r.rule]
}

// classify runs the customer stage, then the invoice stage for the customer it found.
func (c *paymentClassifier) classify(in classifierInput) classifierResult {
	decision := c.identifyCustomer(in)
	result := c.classifyFor(in, decision)
	result.customer = decision
	return result
}

func (c *paymentClassifier) classifyFor(in classifierInput, decision customerDecision) classifierResult {
	p := in.line
	if in.duplicateOf != "" {
		return classifierResult{classification: types.MatchClassificationDuplicateSuspect, rule: types.MatchRuleDuplicate, customerID: decision.customerID}
	}
	if match := nonCustomerPattern.FindString(lo.FromPtr(p.Narration)); match != "" {
		return classifierResult{classification: types.MatchClassificationNotCustomerPayment, rule: types.MatchRuleNone,
			reasons: []string{"the narration says " + strings.ToUpper(match) + ", which is not a customer payment; exclude it"}}
	}
	switch {
	case decision.unclear:
		return classifierResult{classification: types.MatchClassificationCustomerUnclear, rule: types.MatchRuleNone,
			reasons: append([]string{"the signals name different customers; choose the customer"}, decision.reasons...)}
	case decision.customerID == "":
		return classifierResult{classification: types.MatchClassificationUnknownCustomer, rule: types.MatchRuleNone,
			reasons: append([]string{"no customer recognised from the payer, its account or the narration"}, decision.reasons...)}
	}
	result := c.capExactness(c.matchInvoices(in, decision), decision)
	if decision.source == customerSourcePayment && !decision.matcherAgrees() && result.classification != types.MatchClassificationCurrencyMismatch {
		return c.leaveSplitToPerson(in, decision, result)
	}
	return result
}

// matcherAgrees reports a person's customer that one of the matcher's own signals (an alias, the payer name, an
// invoice number, the AI) also names.
func (d customerDecision) matcherAgrees() bool {
	for _, signal := range d.signals {
		if signal.source != customerSourcePayment && signal.customerID == d.customerID {
			return true
		}
	}
	return false
}

// leaveSplitToPerson lists every open invoice of the customer a person chose, in the line's currency and oldest first,
// with nothing to apply: the matcher did not find this customer, so it does not decide which invoices are paid. The
// invoices the match proposed keep its reasons.
func (c *paymentClassifier) leaveSplitToPerson(in classifierInput, decision customerDecision, matched classifierResult) classifierResult {
	reasons := map[string][]string{}
	for _, candidate := range matched.candidates {
		reasons[candidate.InvoiceID] = candidate.Reasons
	}
	open := lo.Filter(in.open, func(inv *invoice.Invoice, _ int) bool {
		return inv.CustomerID == decision.customerID && types.IsMatchingCurrency(inv.Currency, in.line.Currency)
	})

	result := matched
	result.candidates = nil
	result.splitLeftToPerson = true
	result.reasons = append(result.reasons, "the customer was chosen by a person; enter the amount for each invoice")
	for _, inv := range c.oldestFirst(open) {
		candidate := c.candidate(inv, decimal.Zero, reasons[inv.ID])
		result.candidates = append(result.candidates, candidate)
	}
	return result
}

// candidate is one invoice a result proposes and the amount it would apply.
func (c *paymentClassifier) candidate(inv *invoice.Invoice, apply decimal.Decimal, reasons []string) types.MatchCandidate {
	return types.MatchCandidate{
		InvoiceID:            inv.ID,
		InvoiceNumber:        lo.FromPtr(inv.InvoiceNumber),
		CustomerID:           inv.CustomerID,
		AmountToApply:        decimal.Max(apply, decimal.Zero).String(),
		RemainingSeen:        inv.AmountRemaining.String(),
		DueDate:              inv.DueDate,
		InvoiceUpdatedAtSeen: inv.UpdatedAt,
		Reasons:              reasons,
	}
}

// identifyCustomer decides whose money a line is from its signals and the invoice numbers in its narration. A
// customer a person chose wins; otherwise every signal must name the same customer, or the line is
// unclear. It never looks at invoice amounts.
func (c *paymentClassifier) identifyCustomer(in classifierInput) customerDecision {
	decision := customerDecision{signals: append([]customerSignal(nil), in.signals...)}
	signal, reasons := c.referenceSignal(in)
	if signal != nil {
		decision.signals = append(decision.signals, *signal)
	}
	decision.reasons = append(decision.reasons, reasons...)
	// Invoice numbers of several customers in the narration leave the customer unclear unless a person chose one.
	referencesDisagree := signal == nil && len(reasons) > 0
	sort.SliceStable(decision.signals, func(i, j int) bool {
		return lo.IndexOf(customerSourceOrder, decision.signals[i].source) < lo.IndexOf(customerSourceOrder, decision.signals[j].source)
	})
	if len(decision.signals) == 0 {
		decision.unclear = referencesDisagree
		return decision
	}

	strongest := decision.signals[0]
	named := lo.Uniq(lo.Map(decision.signals, func(s customerSignal, _ int) string { return s.customerID }))
	switch {
	case strongest.source == customerSourcePayment:
		if len(named) > 1 || referencesDisagree {
			decision.reasons = append(decision.reasons, "another signal names a different customer; the customer a person chose wins")
		}
	case len(named) > 1 || referencesDisagree:
		decision.unclear = true
		return decision
	}
	decision.customerID, decision.source, decision.readByAI = strongest.customerID, strongest.source, strongest.readByAI
	return decision
}

// referenceSignal is the customer whose invoice numbers the narration names, else those the AI read, when
// exactly one customer's do. Paid invoices count: an invoice paid twice still says whose money it is.
func (c *paymentClassifier) referenceSignal(in classifierInput) (*customerSignal, []string) {
	written := c.referenceTokens(strings.TrimSpace(lo.FromPtr(in.line.Narration)))
	signal, reasons := c.referenceSignalIn(in, written)
	if signal != nil || len(reasons) > 0 || len(in.aiReferences) == 0 {
		return signal, reasons
	}
	signal, reasons = c.referenceSignalIn(in, c.narrationTokens(in))
	if signal != nil {
		signal.readByAI = true
		signal.detail = strings.Replace(signal.detail, "in the narration", "read by the AI", 1)
	}
	return signal, reasons
}

func (c *paymentClassifier) referenceSignalIn(in classifierInput, narration []string) (*customerSignal, []string) {
	if len(narration) == 0 {
		return nil, nil
	}
	byCustomer := map[string][]string{}
	for _, inv := range append(append([]*invoice.Invoice(nil), in.open...), in.paid...) {
		if c.mentions(inv, narration) != referenceNone {
			byCustomer[inv.CustomerID] = append(byCustomer[inv.CustomerID], lo.FromPtr(inv.InvoiceNumber))
		}
	}
	switch len(byCustomer) {
	case 0:
		return nil, nil
	case 1:
		for customerID, numbers := range byCustomer {
			return &customerSignal{source: customerSourceReference, customerID: customerID, detail: strings.Join(lo.Uniq(numbers), ", ") + " in the narration"}, nil
		}
	}
	return nil, []string{"the narration names invoices of several customers"}
}

// narrationTokens are the reference tokens of the narration and the invoice numbers the AI read from them.
func (c *paymentClassifier) narrationTokens(in classifierInput) []string {
	text := strings.TrimSpace(lo.FromPtr(in.line.Narration))
	tokens := c.referenceTokens(text)
	for _, ref := range in.aiReferences {
		tokens = append(tokens, c.referenceTokens(ref)...)
	}
	return tokens
}

// matchInvoices finds which of the customer's open invoices the line pays: a referenced invoice, one exact amount,
// one exact subset, else partial (oldest first) or overpayment; a customer with open invoices only in other
// currencies is a currency mismatch.
func (c *paymentClassifier) matchInvoices(in classifierInput, decision customerDecision) classifierResult {
	p := in.line
	amount := p.Amount
	customerID := decision.customerID
	ofCustomer := func(inv *invoice.Invoice, _ int) bool { return inv.CustomerID == customerID }
	customerOpen := lo.Filter(in.open, ofCustomer)
	customerPaid := lo.Filter(in.paid, ofCustomer)

	if result, ok := c.byReference(in, decision, customerOpen, customerPaid, amount); ok {
		return result
	}

	inCurrency := lo.Filter(customerOpen, func(inv *invoice.Invoice, _ int) bool { return types.IsMatchingCurrency(inv.Currency, p.Currency) })
	// An invoice an earlier line of this run already pays in full is not offered again by amount.
	sameCurrency := lo.Filter(inCurrency, func(inv *invoice.Invoice, _ int) bool {
		claimedBy := in.claimed[inv.ID]
		return claimedBy == "" || claimedBy == p.ID
	})
	reason := c.customerReason(decision.source)
	rule := lo.Ternary(decision.source == customerSourceAlias, types.MatchRuleAlias, types.MatchRuleAmount)

	exact := lo.Filter(sameCurrency, func(inv *invoice.Invoice, _ int) bool { return inv.AmountRemaining.Equal(amount) })
	switch len(exact) {
	case 1:
		return c.result(types.MatchClassificationExactMatch, rule, customerID, exact, amount, "exact amount", reason)
	case 0:
	default:
		return c.result(types.MatchClassificationAmbiguousMatch, rule, customerID, c.oldestFirst(exact), amount, "several invoices of this customer have this exact amount")
	}

	if subsets := c.exactSubsets(sameCurrency, amount); len(subsets) == 1 {
		return c.result(types.MatchClassificationMultipleInvoices, types.MatchRuleSubset, customerID, subsets[0], amount, "the invoices add up to the payment", reason)
	} else if len(subsets) > 1 {
		return c.result(types.MatchClassificationAmbiguousMatch, types.MatchRuleSubset, customerID, subsets[0], amount, "more than one set of invoices adds up to the payment")
	}

	if len(sameCurrency) == 0 && len(inCurrency) > 0 {
		return classifierResult{classification: types.MatchClassificationNoMatchingInvoice, rule: types.MatchRuleNone, customerID: customerID,
			reasons: []string{"earlier payments already pay this customer's open invoices in " + strings.ToUpper(p.Currency), reason}}
	}
	if len(sameCurrency) == 0 {
		if len(customerOpen) > 0 {
			return c.zeroApplied(c.result(types.MatchClassificationCurrencyMismatch, types.MatchRuleNone, customerID, c.oldestFirst(customerOpen), decimal.Zero,
				"this customer's open invoices are in another currency"))
		}
		return classifierResult{classification: types.MatchClassificationNoMatchingInvoice, rule: types.MatchRuleNone, customerID: customerID,
			reasons: []string{"this customer has no open invoice in " + strings.ToUpper(p.Currency), reason}}
	}

	oldest := c.oldestFirst(sameCurrency)
	total := decimal.Zero
	for _, inv := range oldest {
		total = total.Add(inv.AmountRemaining)
	}
	if amount.GreaterThan(total) {
		return c.result(types.MatchClassificationOverpayment, rule, customerID, oldest, amount, "more than everything this customer owes", reason)
	}
	if amount.LessThanOrEqual(oldest[0].AmountRemaining) {
		return c.result(types.MatchClassificationPartialPayment, rule, customerID, oldest[:1], amount, "less than the oldest open invoice of this customer", reason)
	}
	// More than the oldest invoice owes: pay invoices oldest first, so no credit is kept while an invoice is open.
	covered, taken := decimal.Zero, 0
	for taken < len(oldest) && covered.LessThan(amount) {
		covered = covered.Add(oldest[taken].AmountRemaining)
		taken++
	}
	return c.result(types.MatchClassificationPartialPayment, rule, customerID, oldest[:taken], amount, "less than this customer owes; oldest invoices first", reason)
}

// byReference matches the customer's invoice numbers written in the narration, or read by the AI, ignoring
// separators, prefixes and leading zeros.
func (c *paymentClassifier) byReference(in classifierInput, decision customerDecision, open, paid []*invoice.Invoice, amount decimal.Decimal) (classifierResult, bool) {
	narration := c.narrationTokens(in)
	if len(narration) == 0 {
		return classifierResult{}, false
	}
	customerID := decision.customerID

	written := c.referenceTokens(strings.TrimSpace(lo.FromPtr(in.line.Narration)))
	var referenced, referencedPaid []*invoice.Invoice
	weak := false
	for _, inv := range open {
		if strength := c.mentions(inv, narration); strength != referenceNone {
			referenced = append(referenced, inv)
			// Only digits, or only what the AI read, suggests the invoice; it never makes the match exact.
			weak = weak || strength == referenceDigitsOnly || c.mentions(inv, written) == referenceNone
		}
	}
	for _, inv := range paid {
		if c.mentions(inv, narration) != referenceNone {
			referencedPaid = append(referencedPaid, inv)
		}
	}

	switch {
	case len(referenced) == 0 && len(referencedPaid) > 0:
		return classifierResult{classification: types.MatchClassificationDoublePayment, rule: types.MatchRuleReference, customerID: customerID,
			reasons: []string{"the invoice named in the narration is already paid"}}, true
	case len(referenced) == 0:
		return classifierResult{}, false
	}

	for _, inv := range referenced {
		if !types.IsMatchingCurrency(inv.Currency, in.line.Currency) {
			return c.zeroApplied(c.result(types.MatchClassificationCurrencyMismatch, types.MatchRuleReference, customerID, referenced, decimal.Zero,
				"invoice number in the narration", "the invoice is in another currency")), true
		}
	}

	for _, inv := range referenced {
		if earlier := in.claimed[inv.ID]; earlier != "" && earlier != in.line.ID {
			return classifierResult{classification: types.MatchClassificationDoublePayment, rule: types.MatchRuleReference, customerID: customerID,
				candidates: c.result("", "", customerID, c.oldestFirst(referenced), amount, "an earlier payment already pays an invoice named here").candidates}, true
		}
	}
	// The narration also names a paid invoice: whether this pays the open one or repeats the paid one is a person's call.
	weak = weak || len(referencedPaid) > 0

	if len(referenced) > 1 {
		total := decimal.Zero
		for _, inv := range referenced {
			total = total.Add(inv.AmountRemaining)
		}
		switch {
		case total.Equal(amount) && weak:
			result := c.result(types.MatchClassificationLikelyMatch, types.MatchRuleReference, customerID, c.oldestFirst(referenced), amount, c.weakReason(referencedPaid), "the invoices add up to the payment")
			result.weakReference = true
			return result, true
		case total.Equal(amount):
			return c.result(types.MatchClassificationMultipleInvoices, types.MatchRuleReference, customerID, c.oldestFirst(referenced), amount, "invoice numbers in the narration", "the invoices add up to the payment"), true
		}
		return c.result(types.MatchClassificationAmbiguousMatch, types.MatchRuleReference, customerID, c.oldestFirst(referenced), amount, "several invoice numbers in the narration"), true
	}

	inv := referenced[0]
	switch {
	case amount.Equal(inv.AmountRemaining) && weak:
		result := c.result(types.MatchClassificationLikelyMatch, types.MatchRuleReference, customerID, referenced, amount, c.weakReason(referencedPaid), "exact amount")
		result.weakReference = true
		return result, true
	case amount.Equal(inv.AmountRemaining):
		return c.result(types.MatchClassificationExactMatch, types.MatchRuleReference, customerID, referenced, amount, "invoice number in the narration", "exact amount"), true
	case amount.LessThan(inv.AmountRemaining):
		return c.result(types.MatchClassificationPartialPayment, types.MatchRuleReference, customerID, referenced, amount, "invoice number in the narration", "less than the amount due"), true
	default:
		return c.result(types.MatchClassificationOverpayment, types.MatchRuleReference, customerID, referenced, amount, "invoice number in the narration", "more than the amount due"), true
	}
}

func (c *paymentClassifier) weakReason(referencedPaid []*invoice.Invoice) string {
	if len(referencedPaid) > 0 {
		return "the narration also names an invoice already paid"
	}
	return "invoice numbers matched only by their digits, or read only by the AI"
}

// capExactness turns an exact or multi-invoice match into a likely one unless the customer came from a person
// itself or an invoice number written in its narration: an alias, a name or the AI only suggest whose money it is.
func (c *paymentClassifier) capExactness(result classifierResult, decision customerDecision) classifierResult {
	if decision.source == customerSourcePayment || (decision.source == customerSourceReference && !decision.readByAI) {
		return result
	}
	switch result.classification {
	case types.MatchClassificationExactMatch, types.MatchClassificationMultipleInvoices:
		result.classification = types.MatchClassificationLikelyMatch
	}
	return result
}

// zeroApplied clears what a currency-mismatch result would apply: the money cannot go to an invoice in another currency.
func (c *paymentClassifier) zeroApplied(result classifierResult) classifierResult {
	for i := range result.candidates {
		result.candidates[i].AmountToApply = "0"
	}
	return result
}

// referenceTokens splits text into letter runs and digit runs, upper-cased, digit runs without leading zeros:
// "INV-202611-00002" and "inv202611/2" both give [INV 202611 2].
func (c *paymentClassifier) referenceTokens(text string) []string {
	var tokens []string
	current := strings.Builder{}
	digits := false
	flush := func() {
		if current.Len() == 0 {
			return
		}
		token := current.String()
		if digits {
			token = strings.TrimLeft(token, "0")
			if token == "" {
				token = "0"
			}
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

// referenceStrength is how an invoice number was found in a narration; digits alone never make an exact match.
type referenceStrength int

const (
	referenceNone referenceStrength = iota
	referenceDigitsOnly
	referenceWithLetters
)

// mentions reports whether the narration's tokens contain the invoice number's tokens in order, either whole or
// without its leading letter prefix when what is left is specific enough, and whether letters were part of the match.
func (c *paymentClassifier) mentions(inv *invoice.Invoice, narration []string) referenceStrength {
	number := c.referenceTokens(lo.FromPtr(inv.InvoiceNumber))
	if len(number) == 0 {
		return referenceNone
	}
	joined := len(strings.Join(number, ""))
	// A whole number matches with a digit in it, or when long enough to be specific without one.
	if c.containsRun(narration, number) && joined >= classifierMinReference && (c.digitCount(number) > 0 || joined >= 2*classifierMinReference) {
		return c.strength(number)
	}

	// Prefix dropped: "CH-37-2" still names "MOCK-CH-37-2"; a digits-only rest must be long enough to be specific.
	// Dropping a number ("2025" of "2025-AB-5678") leaves only a weak match: "2026-AB-5678" names another invoice.
	for k := 1; k < len(number); k++ {
		rest := number[k:]
		hasLetters := c.digitCount(rest) < len(strings.Join(rest, ""))
		specific := lo.Ternary(hasLetters, len(strings.Join(rest, "")) >= classifierMinReference && c.digitCount(rest) > 0, c.digitCount(rest) >= classifierMinReference)
		if specific && c.containsRun(narration, rest) {
			if c.digitCount(number[:k]) > 0 {
				return referenceDigitsOnly
			}
			return c.strength(rest)
		}
	}
	return referenceNone
}

func (c *paymentClassifier) strength(matched []string) referenceStrength {
	if c.digitCount(matched) < len(strings.Join(matched, "")) {
		return referenceWithLetters
	}
	return referenceDigitsOnly
}

func (c *paymentClassifier) containsRun(haystack, needle []string) bool {
	if len(needle) == 0 || len(needle) > len(haystack) {
		return false
	}
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if strings.Join(haystack[i:i+len(needle)], " ") == strings.Join(needle, " ") {
			return true
		}
	}
	return false
}

func (c *paymentClassifier) digitCount(tokens []string) int {
	count := 0
	for _, t := range tokens {
		if t[0] >= '0' && t[0] <= '9' {
			count += len(t)
		}
	}
	return count
}

// exactSubsets returns the smallest sets of 2 to 5 invoices whose open amounts add up exactly to amount, oldest set first.
func (c *paymentClassifier) exactSubsets(invoices []*invoice.Invoice, amount decimal.Decimal) [][]*invoice.Invoice {
	pool := c.oldestFirst(invoices)
	if len(pool) > classifierSubsetPool {
		pool = pool[:classifierSubsetPool]
	}

	for size := 2; size <= classifierSubsetMax && size <= len(pool); size++ {
		var found [][]*invoice.Invoice
		var walk func(start int, chosen []*invoice.Invoice, sum decimal.Decimal)
		walk = func(start int, chosen []*invoice.Invoice, sum decimal.Decimal) {
			if len(chosen) == size {
				if sum.Equal(amount) {
					found = append(found, append([]*invoice.Invoice(nil), chosen...))
				}
				return
			}
			for i := start; i < len(pool); i++ {
				next := sum.Add(pool[i].AmountRemaining)
				if next.GreaterThan(amount) {
					continue
				}
				walk(i+1, append(chosen, pool[i]), next)
			}
		}
		walk(0, nil, decimal.Zero)
		if len(found) > 0 {
			return found
		}
	}
	return nil
}

func (c *paymentClassifier) oldestFirst(invoices []*invoice.Invoice) []*invoice.Invoice {
	sorted := append([]*invoice.Invoice(nil), invoices...)
	sort.SliceStable(sorted, func(i, j int) bool {
		di, dj := c.dueDate(sorted[i]), c.dueDate(sorted[j])
		if di.Equal(dj) {
			return sorted[i].ID < sorted[j].ID
		}
		return di.Before(dj)
	})
	return sorted
}

func (c *paymentClassifier) dueDate(inv *invoice.Invoice) time.Time {
	switch {
	case inv.DueDate != nil:
		return *inv.DueDate
	case inv.FinalizedAt != nil:
		return *inv.FinalizedAt
	default:
		return inv.CreatedAt
	}
}

func (c *paymentClassifier) customerReason(source customerSource) string {
	switch source {
	case customerSourceAlias:
		return "payer learned from an earlier match"
	case customerSourceName:
		return "payer name matches the customer"
	case customerSourceAI:
		return "customer suggested by AI from the payer details"
	case customerSourceReference:
		return "customer found from the invoice number in the narration"
	default:
		return "customer chosen by a person"
	}
}

// result builds a classification whose candidates take the line's money oldest invoice first.
func (c *paymentClassifier) result(classification types.MatchClassification, rule types.MatchRule, customerID string, invoices []*invoice.Invoice, amount decimal.Decimal, reasons ...string) classifierResult {
	result := classifierResult{classification: classification, rule: rule, customerID: customerID}
	left := amount
	for _, inv := range invoices {
		apply := decimal.Min(left, inv.AmountRemaining)
		if classification == types.MatchClassificationAmbiguousMatch {
			apply = decimal.Min(amount, inv.AmountRemaining)
		} else {
			left = left.Sub(apply)
		}
		result.candidates = append(result.candidates, c.candidate(inv, apply, reasons))
	}
	return result
}
