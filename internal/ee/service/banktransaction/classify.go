package banktransaction

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/ee/agents/services/customermatch"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/ee/service/customerdirectory"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// classifyScope narrows a classification run: to listed lines, or to the lines of listed customers.
type classifyScope struct {
	lineIDs     []string
	customerIDs []string
	// useAI asks the AI about every line in scope before matching; only background runs set it.
	useAI bool
	// storeCustomerStage stores each line's customer stage as soon as it is known, for an import's progress.
	storeCustomerStage bool
	// displaced are lines whose suggested invoices a confirmation just paid, by line.
	displaced map[string]*types.DisplacedBy
	// autoApply confirms the lines just classified whose match is certain, when the environment turned it on.
	autoApply bool
	// classifiedOnly leaves lines with no classification yet to their import, which identifies them first.
	classifiedOnly bool
}

// classify matches the PENDING lines and stores a suggestion for each line in scope: first whose money it is, then
// which of that customer's open invoices it pays. Every PENDING line is walked in value-date order, so one invoice is
// never proposed to two lines; a customer-scoped run reads only those customers' invoices. It writes only the
// suggestion fields. With useAI, the AI reads every line in scope first; without it, an answer stored earlier is reused.
func (s *paymentMatchingService) classify(ctx context.Context, scope classifyScope) error {
	ctx = types.WithForceWriter(ctx)
	open, err := s.pendingLines(ctx)
	if err != nil {
		return err
	}
	if len(open) == 0 {
		// Nothing to match: no customers or invoices are read.
		return nil
	}
	run, err := s.newClassifyRun(ctx, open, scope.customerIDs)
	if err != nil {
		return err
	}

	wantedLines := lo.SliceToMap(scope.lineIDs, func(id string) (string, bool) { return id, true })
	wantedCustomers := lo.SliceToMap(scope.customerIDs, func(id string) (string, bool) { return id, true })
	inScope := func(line *bankline.BankTransaction) bool { return len(wantedLines) == 0 || wantedLines[line.ID] }
	if scope.useAI {
		if err := s.identifyWithAI(ctx, run, lo.Filter(open, func(l *bankline.BankTransaction, _ int) bool { return inScope(l) }), scope.storeCustomerStage); err != nil {
			return err
		}
	}

	// A customer-scoped run sees only those customers' invoices. A line naming another customer's invoice, or one this
	// run would take from its customer, is matched again against the whole environment's invoices instead.
	foreign, err := s.linesNamingOtherCustomers(ctx, open, wantedCustomers)
	if err != nil {
		return err
	}
	var classified, unscoped []string
	for _, line := range open {
		answer := run.answer(line.ID)
		result := s.classifier.classify(s.classifierInput(run, line, answer))
		if len(wantedCustomers) > 0 {
			wanted := wantedCustomers[result.customerID]
			wasWanted := wantedCustomers[lo.FromPtr(line.SuggestedCustomerID)] || scope.displaced[line.ID] != nil
			if (wanted && foreign[line.ID]) || (!wanted && wasWanted) {
				if inScope(line) && !(scope.classifiedOnly && line.Classification == nil) {
					unscoped = append(unscoped, line.ID)
				}
				continue
			}
			if !wanted {
				continue
			}
		}
		s.claim(run.claimed, line, result)
		if !inScope(line) || (scope.classifiedOnly && line.Classification == nil) {
			continue
		}
		evidence := s.evidence(run, line, result, answer)
		suggested, displaced := s.displacedResult(run, line, result, scope.displaced[line.ID])
		evidence.DisplacedBy = displaced
		if displaced != nil {
			evidence.Reasons = suggested.reasons
		}
		if err := s.saveSuggestion(ctx, line, suggested, evidence, run.now); err != nil {
			// The lines already saved are auto-applied as if the run had finished; a retry skips them as matched.
			s.autoApplyIf(ctx, scope, classified)
			return err
		}
		classified = append(classified, line.ID)
	}
	s.autoApplyIf(ctx, scope, classified)
	if len(unscoped) == 0 {
		return nil
	}
	return s.classify(ctx, classifyScope{lineIDs: unscoped, displaced: scope.displaced, autoApply: scope.autoApply, classifiedOnly: scope.classifiedOnly})
}

// linesNamingOtherCustomers are the lines whose narration names an invoice of a customer outside a scoped run, found
// environment-wide by the narration's numbered words, at most classifyReferenceLookups lookups per run; a line whose
// words were not all looked up counts as naming one. An unscoped run needs none.
func (s *paymentMatchingService) linesNamingOtherCustomers(ctx context.Context, lines []*bankline.BankTransaction, wanted map[string]bool) (map[string]bool, error) {
	foreign := map[string]bool{}
	if len(wanted) == 0 {
		return foreign, nil
	}
	tokensByLine := map[string][]string{}
	lookupsByLine := map[string][]string{}
	var lookups []string
	for _, line := range lines {
		narration := strings.ToUpper(lo.FromPtr(line.Narration))
		tokensByLine[line.ID] = s.classifier.referenceTokens(narration)
		// Whole numbered words ("INV-2026-0042") and long numbers find an invoice; a short number alone matches too many.
		for _, word := range strings.Fields(narration) {
			word = strings.Trim(word, ".,;:()[]#")
			if !strings.ContainsAny(word, "0123456789") {
				continue
			}
			if len(word) >= classifyReferenceMinLength || (strings.ContainsAny(word, "-/") && len(word) >= 3) {
				lookupsByLine[line.ID] = append(lookupsByLine[line.ID], word)
			}
		}
		lookups = append(lookups, lookupsByLine[line.ID]...)
	}
	lookups = lo.Uniq(lookups)
	looked := map[string]bool{}
	var named []*invoice.Invoice
	for _, token := range lookups[:min(len(lookups), classifyReferenceLookups)] {
		filter := &types.InvoiceFilter{QueryFilter: types.NewDefaultQueryFilter(), InvoiceNumberContains: token, SkipLineItems: true}
		filter.InvoiceStatus = []types.InvoiceStatus{types.InvoiceStatusFinalized}
		filter.Limit = lo.ToPtr(classifyReferenceMatches)
		found, err := s.InvoiceRepo.List(ctx, filter)
		if err != nil {
			return nil, err
		}
		named = append(named, found...)
		looked[token] = true
	}

	for _, line := range lines {
		for _, word := range lookupsByLine[line.ID] {
			if !looked[word] {
				foreign[line.ID] = true
			}
		}
		for _, inv := range named {
			if !wanted[inv.CustomerID] && s.classifier.mentions(inv, tokensByLine[line.ID]) != referenceNone {
				foreign[line.ID] = true
			}
		}
	}
	return foreign, nil
}

// autoApplyIf confirms the qualifying lines when the run auto-applies.
func (s *paymentMatchingService) autoApplyIf(ctx context.Context, scope classifyScope, lineIDs []string) {
	if scope.autoApply {
		s.autoApply(ctx, lineIDs)
	}
}

// newClassifyRun reads what a run over the PENDING lines shares: the invoices (only those customers' when listed) and
// who each line may be.
func (s *paymentMatchingService) newClassifyRun(ctx context.Context, open []*bankline.BankTransaction, customerIDs []string) (*classifyRun, error) {
	openInvoices, paidInvoices, err := s.classifierInvoices(ctx, customerIDs)
	if err != nil {
		return nil, err
	}
	resolver, err := s.newCustomerResolver(ctx, open, append(openInvoices, paidInvoices...), len(customerIDs) > 0)
	if err != nil {
		return nil, err
	}
	// A suppressed customer's invoices are never offered: the classifier would name the customer.
	ofReadable := func(inv *invoice.Invoice, _ int) bool { return resolver.readable(inv.CustomerID) }
	return &classifyRun{
		open:       lo.Filter(openInvoices, ofReadable),
		paid:       lo.Filter(paidInvoices, ofReadable),
		lines:      lo.SliceToMap(open, func(l *bankline.BankTransaction) (string, *bankline.BankTransaction) { return l.ID, l }),
		resolver:   resolver,
		duplicates: s.duplicates(open),
		claimed:    map[string]string{},
		answers:    map[string]aiAnswer{},
		now:        clock.Now(),
	}, nil
}

// classifyRun is what one classification run reads once and shares across its lines.
type classifyRun struct {
	open, paid []*invoice.Invoice
	lines      map[string]*bankline.BankTransaction
	resolver   *customerResolver
	duplicates map[string]string
	claimed    map[string]string
	// answers are the AI's answers asked for in this run, by line.
	answers map[string]aiAnswer
	mu      sync.Mutex
	now     time.Time
}

// aiAnswer is the AI's answer for one line and how the call went.
type aiAnswer struct {
	evidence *types.AIMatchEvidence
	status   types.AIStatus
}

// answer is the AI's answer for a line: asked in this run, else the one stored with its last suggestion.
func (r *classifyRun) answer(lineID string) aiAnswer {
	r.mu.Lock()
	answer, ok := r.answers[lineID]
	r.mu.Unlock()
	if ok {
		return answer
	}
	if line := r.lines[lineID]; line != nil && line.MatchEvidence != nil {
		return aiAnswer{evidence: r.readableAnswer(line.MatchEvidence.AI), status: line.MatchEvidence.AIStatus}
	}
	return aiAnswer{}
}

// readableAnswer is a stored AI answer without its customer when that customer can no longer be read (suppressed or
// deleted since); the invoice references it read stay.
func (r *classifyRun) readableAnswer(ai *types.AIMatchEvidence) *types.AIMatchEvidence {
	if ai == nil || ai.CustomerID == "" || r.resolver.readable(ai.CustomerID) {
		return ai
	}
	kept := *ai
	kept.CustomerID, kept.Confidence, kept.Reason, kept.MatchedOn = "", 0, "", nil
	return &kept
}

func (r *classifyRun) setAnswer(lineID string, answer aiAnswer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.answers[lineID] = answer
}

// identifyWithAI asks the AI about each line, in parallel up to the matcher's cap. With storeCustomerStage, each line's
// customer stage is stored as soon as its answer is in, so an import's progress can count it.
func (s *paymentMatchingService) identifyWithAI(ctx context.Context, run *classifyRun, lines []*bankline.BankTransaction, storeCustomerStage bool) error {
	directory := customerdirectory.New(service.NewCustomerService(s.ServiceParams))
	slots := make(chan struct{}, s.matcher.parallelism())
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	for _, line := range lines {
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-slots; wg.Done() }()
			defer func() {
				recovered := recover()
				if recovered == nil {
					return
				}
				s.Logger.Error(ctx, "panic while asking the AI about a bank transaction", "error", fmt.Sprintf("%v", recovered), "bank_transaction_id", line.ID)
				failed := aiAnswer{status: types.AIStatusFailed}
				run.setAnswer(line.ID, failed)
				if !storeCustomerStage {
					return
				}
				// A stored failed stage takes the line out of the next batch, so the workflow's identify loop ends.
				if err := s.saveCustomerStage(ctx, run, line, failed); err != nil {
					mu.Lock()
					firstErr = lo.Ternary(firstErr == nil, err, firstErr)
					mu.Unlock()
				}
			}()
			answer := s.askAI(ctx, directory, line)
			run.setAnswer(line.ID, answer)
			if !storeCustomerStage {
				return
			}
			if err := s.saveCustomerStage(ctx, run, line, answer); err != nil {
				mu.Lock()
				firstErr = lo.Ternary(firstErr == nil, err, firstErr)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return firstErr
}

// askAI asks the AI who paid the line and what its narration says. A customer a person chose is passed along so the
// AI only reads the narration.
func (s *paymentMatchingService) askAI(ctx context.Context, directory customermatch.CustomerDirectory, line *bankline.BankTransaction) aiAnswer {
	req := paymentAssist{
		payerName:       lo.FromPtr(line.PayerName),
		narration:       lo.FromPtr(line.Narration),
		amount:          line.Amount.String(),
		currency:        line.Currency,
		knownCustomerID: lo.FromPtr(line.CustomerID),
	}
	evidence, status := s.matcher.Assist(ctx, directory, req)
	if status == types.AIStatusFailed || status == types.AIStatusTimedOut {
		s.Logger.Error(ctx, "AI reading of a bank transaction failed; classifying by rules only", "error", string(status), "bank_transaction_id", line.ID)
	}
	if evidence != nil {
		// A copy: the cached answer is shared across lines and runs.
		copied := *evidence
		evidence = &copied
	}
	return aiAnswer{evidence: evidence, status: status}
}

// saveCustomerStage stores whose money the line is, before its invoices are matched: the evidence with every signal,
// the suggested customer, and no classification yet.
func (s *paymentMatchingService) saveCustomerStage(ctx context.Context, run *classifyRun, line *bankline.BankTransaction, answer aiAnswer) error {
	decision := s.classifier.identifyCustomer(s.classifierInput(run, line, answer))
	stage := &bankline.BankTransaction{
		ID:                  line.ID,
		SuggestedCustomerID: lo.EmptyableToPtr(decision.customerID),
		MatchEvidence:       s.evidence(run, line, classifierResult{customer: decision, reasons: decision.reasons}, answer),
		BaseModel:           types.BaseModel{UpdatedAt: clock.Now()},
	}
	return s.BankTransactionRepo.SaveSuggestion(ctx, stage)
}

// classifierInput gathers one line's customer signals and the invoice numbers the AI read for it.
func (s *paymentMatchingService) classifierInput(run *classifyRun, line *bankline.BankTransaction, answer aiAnswer) classifierInput {
	in := classifierInput{
		line:        line,
		signals:     run.resolver.signals(line),
		open:        run.open,
		paid:        run.paid,
		duplicateOf: run.duplicates[line.ID],
		claimed:     run.claimed,
	}
	ai := answer.evidence
	if ai == nil {
		return in
	}
	if ai.CustomerID != "" {
		in.signals = append(in.signals, customerSignal{source: customerSourceAI, customerID: ai.CustomerID, detail: strings.TrimSpace(ai.Reason)})
	}
	if ai.Extracted != nil {
		in.aiReferences = append(in.aiReferences, ai.Extracted.InvoiceReferences...)
		for _, remittance := range ai.Extracted.RemittanceLines {
			in.aiReferences = append(in.aiReferences, remittance.InvoiceNumber)
		}
	}
	return in
}

// evidence explains a classification: every customer signal with its customer's name, the one used, the reasons, and
// how the AI call went. A line the AI could not read says it was classified by rules only.
func (s *paymentMatchingService) evidence(run *classifyRun, line *bankline.BankTransaction, result classifierResult, answer aiAnswer) *types.MatchEvidence {
	evidence := &types.MatchEvidence{
		CustomerSource:  string(result.customer.source),
		CustomerSignals: make([]types.CustomerSignal, 0, len(result.customer.signals)),
		Reasons:         result.reasons,
		AIStatus:        answer.status,
		AI:              answer.evidence,
		PayerGuessed:    line.Evidence().PayerGuessed,
	}
	for _, signal := range result.customer.signals {
		evidence.CustomerSignals = append(evidence.CustomerSignals, types.CustomerSignal{
			Source:       string(signal.source),
			CustomerID:   signal.customerID,
			CustomerName: run.resolver.names[signal.customerID],
			Detail:       signal.detail,
		})
	}
	return evidence
}

// displacedResult explains a line whose suggested invoices a confirmed line paid: with no other invoice proposed it is
// a DOUBLE_PAYMENT naming the line that paid them. A displacement found earlier is kept while that still holds.
func (s *paymentMatchingService) displacedResult(run *classifyRun, line *bankline.BankTransaction, result classifierResult, displaced *types.DisplacedBy) (classifierResult, *types.DisplacedBy) {
	found := lo.CoalesceOrEmpty(displaced, line.Evidence().DisplacedBy)
	if displaced == nil && found != nil && run.lines[found.BankTransactionID] != nil {
		// The line that paid the invoices was undone: it no longer displaces this one.
		found = nil
	}
	if found == nil || len(result.candidates) > 0 || result.customerID == "" {
		return result, nil
	}
	displaced = &types.DisplacedBy{BankTransactionID: found.BankTransactionID, ValueDate: found.ValueDate, InvoiceIDs: found.InvoiceIDs}
	numbers := map[string]string{}
	for _, inv := range append(append([]*invoice.Invoice(nil), run.open...), run.paid...) {
		numbers[inv.ID] = lo.FromPtr(inv.InvoiceNumber)
	}
	invoiceNumbers := lo.Map(displaced.InvoiceIDs, func(id string, _ int) string { return lo.CoalesceOrEmpty(numbers[id], id) })
	result.classification, result.rule = types.MatchClassificationDoublePayment, types.MatchRuleNone
	result.reasons = append([]string{fmt.Sprintf("%s already paid by the bank line of %s; check whether this is a second payment",
		strings.Join(invoiceNumbers, ", "), displaced.ValueDate.Format("2 Jan 2006"))}, result.reasons...)
	return result, displaced
}

func (s *paymentMatchingService) classifierInvoices(ctx context.Context, customerIDs []string) ([]*invoice.Invoice, []*invoice.Invoice, error) {
	scopes := lo.Ternary(len(customerIDs) == 0, []string{""}, customerIDs)
	var open, paid []*invoice.Invoice
	paidSince := clock.Now().Add(-classifierPaidLookback)
	for _, customerID := range scopes {
		owing, err := s.openInvoices(ctx, customerID)
		if err != nil {
			return nil, nil, err
		}
		open = append(open, owing...)

		paidFilter := types.NewNoLimitInvoiceFilter()
		paidFilter.CustomerID = customerID
		paidFilter.InvoiceStatus = []types.InvoiceStatus{types.InvoiceStatusFinalized}
		paidFilter.PaymentStatus = []types.PaymentStatus{types.PaymentStatusSucceeded, types.PaymentStatusOverpaid}
		paidFilter.UpdatedAtGTE = &paidSince
		paidFilter.SkipLineItems = true
		settled, err := s.InvoiceRepo.List(ctx, paidFilter)
		if err != nil {
			return nil, nil, err
		}
		paid = append(paid, settled...)
	}
	return open, paid, nil
}

// openInvoices are the invoices a bank line can pay: finalized, still owing, not marked paid and not for purchased
// credit; a customer's only when customerID is set.
func (s *paymentMatchingService) openInvoices(ctx context.Context, customerID string) ([]*invoice.Invoice, error) {
	filter := types.NewNoLimitInvoiceFilter()
	filter.CustomerID = customerID
	filter.InvoiceStatus = []types.InvoiceStatus{types.InvoiceStatusFinalized}
	filter.AmountRemainingGt = lo.ToPtr(decimal.Zero)
	filter.SkipLineItems = true
	owing, err := s.InvoiceRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	return lo.Filter(owing, func(inv *invoice.Invoice, _ int) bool {
		return inv.PaymentStatus != types.PaymentStatusSucceeded && !isPurchasedCredit(inv)
	}), nil
}

// pendingLines are the environment's PENDING lines, oldest value date first.
func (s *paymentMatchingService) pendingLines(ctx context.Context) ([]*bankline.BankTransaction, error) {
	filter := types.NewNoLimitBankTransactionFilter()
	filter.ReconciliationStatuses = []types.BankTransactionStatus{types.BankTransactionStatusPending}
	return s.BankTransactionRepo.List(ctx, filter)
}

// duplicates maps each line to an earlier PENDING one with the same amount, value date and narration.
func (s *paymentMatchingService) duplicates(open []*bankline.BankTransaction) map[string]string {
	firstByKey := map[string]string{}
	result := map[string]string{}
	for _, line := range open {
		// The bank's own transaction key tells two equal payments apart.
		key := strings.Join([]string{
			line.Currency, line.Amount.String(), line.ValueDate.Format("2006-01-02"),
			strings.ToUpper(strings.TrimSpace(lo.FromPtr(line.Narration))), lo.FromPtr(line.TransactionKey),
		}, "|")
		if first, ok := firstByKey[key]; ok {
			result[line.ID] = first
			continue
		}
		firstByKey[key] = line.ID
	}
	return result
}

// claim records the invoices a result proposes to settle in full, so a later line naming them is a double payment.
func (s *paymentMatchingService) claim(claimed map[string]string, line *bankline.BankTransaction, result classifierResult) {
	if !s.reservesInvoices(result) {
		return
	}
	for _, c := range result.candidates {
		if c.AmountToApply == c.RemainingSeen {
			claimed[c.InvoiceID] = line.ID
		}
	}
}

// reservesInvoices reports a result firm enough to hold its invoices against later lines: the narration names them,
// or the customer is recorded on the payment or learned. A guess from a payer name, the AI, digits only or an amount
// reserves nothing, so a later line that names the invoice is matched to it, not flagged a double payment.
func (s *paymentMatchingService) reservesInvoices(result classifierResult) bool {
	switch result.classification {
	case types.MatchClassificationExactMatch, types.MatchClassificationMultipleInvoices, types.MatchClassificationOverpayment,
		types.MatchClassificationLikelyMatch:
	default:
		return false
	}
	if result.customer.readByAI || result.weakReference {
		return false
	}
	if result.rule == types.MatchRuleReference {
		return true
	}
	switch result.customer.source {
	case customerSourcePayment, customerSourceReference, customerSourceAlias:
		return true
	}
	return false
}

func (s *paymentMatchingService) saveSuggestion(ctx context.Context, line *bankline.BankTransaction, result classifierResult, evidence *types.MatchEvidence, now time.Time) error {
	evidence.Confidence, evidence.RuleFired = lo.ToPtr(result.confidence()), result.rule
	evidence.Candidates = result.candidates
	evidence.SplitLeftToPerson = result.splitLeftToPerson
	suggestion := &bankline.BankTransaction{
		ID:                    line.ID,
		Classification:        &result.classification,
		ClassificationVersion: lo.ToPtr(paymentClassifierVersion),
		ClassifiedAt:          &now,
		SuggestedCustomerID:   lo.EmptyableToPtr(result.customerID),
		SuggestedSplit:        s.suggestedSplit(line, result),
		MatchEvidence:         evidence,
		BaseModel:             types.BaseModel{UpdatedAt: now},
	}
	return s.BankTransactionRepo.SaveSuggestion(ctx, suggestion)
}

// suggestedSplit turns a match into where the money would go: its invoices, and the rest left on the line not applied.
// Results that need a person's choice (ambiguous, unclear, unknown, double payment, currency mismatch) suggest none.
func (s *paymentMatchingService) suggestedSplit(line *bankline.BankTransaction, result classifierResult) *types.BankTransactionSplit {
	switch result.classification {
	case types.MatchClassificationExactMatch, types.MatchClassificationLikelyMatch, types.MatchClassificationMultipleInvoices,
		types.MatchClassificationPartialPayment, types.MatchClassificationOverpayment:
	default:
		return nil
	}
	split := &types.BankTransactionSplit{Lines: []types.BankTransactionSplitLine{}}
	placed := decimal.Zero
	for _, c := range result.candidates {
		amount, err := decimal.NewFromString(c.AmountToApply)
		if err != nil || !amount.IsPositive() {
			continue
		}
		split.Lines = append(split.Lines, types.BankTransactionSplitLine{InvoiceID: c.InvoiceID, Amount: amount})
		placed = placed.Add(amount)
	}
	if len(split.Lines) == 0 {
		return nil
	}
	split.WrittenOffAmount = decimal.Max(line.Amount.Sub(placed), decimal.Zero)
	return split
}

// customerResolver finds the customers a line's own details name: chosen by a person, a learned alias, a unique
// customer whose name the payer's name starts with.
type customerResolver struct {
	service   *paymentMatchingService
	aliases   map[types.CustomerAliasKind]map[string]string
	byName    map[string]string
	ambiguous map[string]bool
	// unreadPrefixes are payer first words whose namesakes were not all read (the lookup cap was reached): a name
	// starting with one may belong to a customer not read, so it never names a customer alone.
	unreadPrefixes map[string]bool
	// names are the readable customers' names, for the evidence; a suppressed customer is never among them.
	names map[string]string
}

// newCustomerResolver reads the aliases the lines' payers have, the names of the invoices' customers, and the customers
// whose name starts like a payer's (so one with no open invoice is still recognised), keeping only customers the
// repository lets us read (a suppressed one is not). A narrowed run also reads the environment's customers sharing the
// invoices' customers' names, so a name two customers share stays ambiguous there too.
func (s *paymentMatchingService) newCustomerResolver(ctx context.Context, lines []*bankline.BankTransaction, invoices []*invoice.Invoice, narrowed bool) (*customerResolver, error) {
	r := &customerResolver{service: s, aliases: map[types.CustomerAliasKind]map[string]string{}, byName: map[string]string{}, ambiguous: map[string]bool{}, unreadPrefixes: map[string]bool{}, names: map[string]string{}}

	values := map[types.CustomerAliasKind][]string{}
	for _, line := range lines {
		values[types.CustomerAliasKindName] = append(values[types.CustomerAliasKindName], customerdirectory.NormalizeName(lo.FromPtr(line.PayerName)))
		values[types.CustomerAliasKindAccount] = append(values[types.CustomerAliasKindAccount], strings.ToUpper(strings.TrimSpace(lo.FromPtr(line.PayerAccount))))
	}
	for kind, list := range values {
		found, err := s.CustomerAliasRepo.Find(ctx, kind, lo.Uniq(lo.Compact(list)))
		if err != nil {
			return nil, err
		}
		r.aliases[kind] = found
	}

	invoiceCustomers := lo.SliceToMap(invoices, func(inv *invoice.Invoice) (string, bool) { return inv.CustomerID, true })
	customerIDs := lo.Keys(invoiceCustomers)
	for _, found := range r.aliases {
		customerIDs = append(customerIDs, lo.Values(found)...)
	}
	// The customers a person chose and the AI named earlier are read too, so one suppressed since is never suggested.
	for _, line := range lines {
		customerIDs = append(customerIDs, lo.FromPtr(line.CustomerID))
		if ai := line.Evidence().AI; ai != nil {
			customerIDs = append(customerIDs, ai.CustomerID)
		}
	}
	customerIDs = lo.Compact(customerIDs)
	customerIDs = lo.Uniq(customerIDs)
	var readable []*customer.Customer
	// Chunked: one IN per query stays far below Postgres's 65,535 bind parameters.
	for _, chunk := range lo.Chunk(customerIDs, resolverLookupChunk) {
		filter := types.NewNoLimitCustomerFilter()
		filter.CustomerIDs = chunk
		found, err := s.CustomerRepo.List(ctx, filter)
		if err != nil {
			return nil, err
		}
		readable = append(readable, found...)
	}

	var customers []*customer.Customer
	for _, c := range readable {
		r.names[c.ID] = c.Name
		if invoiceCustomers[c.ID] {
			customers = append(customers, c)
			r.addName(c)
		}
	}
	for kind, found := range r.aliases {
		r.aliases[kind] = lo.PickBy(found, func(_ string, customerID string) bool { return r.readable(customerID) })
	}
	if err := r.addPayerNamesakes(ctx, lines); err != nil {
		return nil, err
	}
	if narrowed {
		if err := r.addNamesakes(ctx, customers); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// addPayerNamesakes reads the customers whose name starts with a payer's first word, in chunked queries capped at
// resolverPayerNamesakes customers, so a payer naming a customer without open invoices is still recognised and a name
// two customers share stays ambiguous.
func (r *customerResolver) addPayerNamesakes(ctx context.Context, lines []*bankline.BankTransaction) error {
	var prefixes []string
	for _, line := range lines {
		words := strings.Fields(customerdirectory.NormalizeName(lo.FromPtr(line.PayerName)))
		if len(words) > 0 && len(words[0]) >= resolverMinPrefix {
			prefixes = append(prefixes, words[0])
		}
	}
	read := 0
	for _, chunk := range lo.Chunk(lo.Uniq(prefixes), resolverLookupChunk) {
		if read >= resolverPayerNamesakes {
			r.markUnread(chunk)
			continue
		}
		limit := resolverPayerNamesakes - read
		filter := types.NewCustomerFilter()
		filter.NamePrefixes = chunk
		filter.Limit = lo.ToPtr(limit)
		customers, err := r.service.CustomerRepo.List(ctx, filter)
		if err != nil {
			return err
		}
		for _, c := range customers {
			r.addName(c)
		}
		if len(customers) >= limit {
			r.markUnread(chunk)
		}
		read += len(customers)
	}
	return nil
}

// markUnread records prefixes whose namesakes the lookup cap cut off.
func (r *customerResolver) markUnread(prefixes []string) {
	for _, prefix := range prefixes {
		r.unreadPrefixes[prefix] = true
	}
}

// readable reports a customer the repository returned, so one the classifier may name.
func (r *customerResolver) readable(customerID string) bool {
	_, ok := r.names[customerID]
	return ok
}

// addNamesakes marks the names of these customers ambiguous when another customer of the environment has the same.
func (r *customerResolver) addNamesakes(ctx context.Context, customers []*customer.Customer) error {
	for _, c := range customers[:min(len(customers), resolverNamesakeLookups)] {
		name := customerdirectory.NormalizeName(c.Name)
		if name == "" {
			continue
		}
		filter := types.NewCustomerFilter()
		filter.Search = strings.TrimSpace(c.Name)
		filter.Limit = lo.ToPtr(resolverNamesakeLookups)
		namesakes, err := r.service.CustomerRepo.List(ctx, filter)
		if err != nil {
			return err
		}
		for _, other := range namesakes {
			if other.ID != c.ID && customerdirectory.NormalizeName(other.Name) == name {
				r.ambiguous[name] = true
			}
		}
	}
	return nil
}

func (r *customerResolver) addName(c *customer.Customer) {
	r.names[c.ID] = c.Name
	name := customerdirectory.NormalizeName(c.Name)
	if name == "" {
		return
	}
	if existing, ok := r.byName[name]; ok && existing != c.ID {
		r.ambiguous[name] = true
		return
	}
	r.byName[name] = c.ID
}

// signals are the customers the line's own details name: the customer a person chose first, then a learned alias
// (account, then email, then name) and a customer whose name the payer's name equals, so a person's choice can be
// told apart from one the matcher also made.
func (r *customerResolver) signals(line *bankline.BankTransaction) []customerSignal {
	var signals []customerSignal
	if line.CustomerID != nil && *line.CustomerID != "" {
		if !r.readable(*line.CustomerID) {
			// The person's customer can no longer be read: no customer is suggested in its place; the person chooses again.
			return nil
		}
		signals = append(signals, customerSignal{source: customerSourcePayment, customerID: *line.CustomerID, detail: "chosen by a person"})
	}
	name := customerdirectory.NormalizeName(lo.FromPtr(line.PayerName))
	lookups := []struct {
		kind  types.CustomerAliasKind
		value string
	}{
		{types.CustomerAliasKindAccount, strings.ToUpper(strings.TrimSpace(lo.FromPtr(line.PayerAccount)))},
		{types.CustomerAliasKindName, name},
	}
	for _, l := range lookups {
		if l.value == "" {
			continue
		}
		if customerID := r.aliases[l.kind][l.value]; customerID != "" {
			signals = append(signals, customerSignal{source: customerSourceAlias, customerID: customerID, detail: strings.ToLower(string(l.kind)) + " " + l.value})
			break
		}
	}

	// The payer's name, or its first two words or more, equals one customer's name.
	words := strings.Fields(name)
	if len(words) > 0 && r.unreadPrefixes[words[0]] {
		return signals
	}
	for n := len(words); n >= 2 || (n == 1 && len(words) == 1); n-- {
		candidate := strings.Join(words[:n], " ")
		if r.ambiguous[candidate] {
			break
		}
		if customerID := r.byName[candidate]; customerID != "" {
			signals = append(signals, customerSignal{source: customerSourceName, customerID: customerID, detail: "payer name " + candidate})
			break
		}
	}
	return signals
}
