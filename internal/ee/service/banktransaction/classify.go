package banktransaction

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/ee/agents/services/customermatch"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/ee/service/customerdirectory"
	ierr "github.com/flexprice/flexprice/internal/errors"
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
	// maxLines, when set, refuses an unscoped run over more pending lines than this.
	maxLines int
	// displaced are lines whose suggested invoices a confirmation just paid, by line.
	displaced map[string]*types.DisplacedBy
	// autoApply confirms the lines just classified whose match is certain, when the environment turned it on.
	autoApply bool
}

func (s *paymentMatchingService) Classify(ctx context.Context, req dto.ClassifyBankTransactionsRequest) (*dto.ClassifyBankTransactionsResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	resp, err := s.classify(ctx, classifyScope{lineIDs: req.IDs, maxLines: classifyMaxLines, autoApply: true})
	if err != nil {
		return nil, err
	}
	// Lines the AI never read and the rules could not place are read in the background, never in the request.
	s.reclassifier.EnqueueLines(ctx, s, resp.unresolved)
	return resp.ClassifyBankTransactionsResponse, nil
}

// classifyResult is a classification run's answer and the lines whose customer stayed unknown.
type classifyResult struct {
	*dto.ClassifyBankTransactionsResponse
	unresolved []string
}

// classify matches the PENDING lines and stores a suggestion for each line in scope: first whose money it is, then
// which of that customer's open invoices it pays. Every PENDING line is walked in value-date order, so one invoice is
// never proposed to two lines; a customer-scoped run reads only those customers' invoices. It writes only the
// suggestion fields. With useAI, the AI reads every line in scope first; without it, an answer stored earlier is reused.
func (s *paymentMatchingService) classify(ctx context.Context, scope classifyScope) (*classifyResult, error) {
	ctx = types.WithForceWriter(ctx)
	open, err := s.pendingLines(ctx)
	if err != nil {
		return nil, err
	}
	if len(open) == 0 {
		// Nothing to match: no customers or invoices are read (invoice finalize and void ask for every customer).
		return &classifyResult{ClassifyBankTransactionsResponse: &dto.ClassifyBankTransactionsResponse{Counts: map[types.MatchClassification]int{}, Version: paymentClassifierVersion}}, nil
	}
	if scope.maxLines > 0 && len(scope.lineIDs) == 0 && len(scope.customerIDs) == 0 && len(open) > scope.maxLines {
		return nil, ierr.NewErrorf("%d pending lines is more than one request classifies", len(open)).
			WithHintf("Classify at most %d lines per request, passing their ids", scope.maxLines).
			WithReportableDetails(map[string]any{"pending_lines": len(open), "max_lines": scope.maxLines}).
			Mark(ierr.ErrValidation)
	}
	run, err := s.newClassifyRun(ctx, open, scope.customerIDs)
	if err != nil {
		return nil, err
	}

	wantedLines := lo.SliceToMap(scope.lineIDs, func(id string) (string, bool) { return id, true })
	wantedCustomers := lo.SliceToMap(scope.customerIDs, func(id string) (string, bool) { return id, true })
	inScope := func(line *bankline.BankTransaction) bool { return len(wantedLines) == 0 || wantedLines[line.ID] }
	if scope.useAI {
		if err := s.identifyWithAI(ctx, run, lo.Filter(open, func(l *bankline.BankTransaction, _ int) bool { return inScope(l) }), scope.storeCustomerStage); err != nil {
			return nil, err
		}
	}

	resp := &classifyResult{ClassifyBankTransactionsResponse: &dto.ClassifyBankTransactionsResponse{Counts: map[types.MatchClassification]int{}, Version: paymentClassifierVersion}}
	var classified []string
	for _, line := range open {
		answer := run.answer(line.ID)
		result := s.classifier.classify(s.classifierInput(run, line, answer))
		if len(wantedCustomers) > 0 && !wantedCustomers[result.customerID] {
			continue
		}
		s.claim(run.claimed, line, result)
		if !inScope(line) {
			continue
		}
		evidence := s.evidence(run, line, result, answer)
		suggested, displaced := s.displacedResult(run, line, result, scope.displaced[line.ID])
		evidence.DisplacedBy = displaced
		if displaced != nil {
			evidence.Reasons = suggested.reasons
		}
		if err := s.saveSuggestion(ctx, line, suggested, evidence, run.now); err != nil {
			return nil, err
		}
		resp.Classified++
		resp.Counts[suggested.classification]++
		classified = append(classified, line.ID)
		if answer.evidence == nil && answer.status == "" && s.needsAI(suggested) {
			resp.unresolved = append(resp.unresolved, line.ID)
		}
	}
	if scope.autoApply {
		s.autoApply(ctx, classified)
	}
	return resp, nil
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
		return aiAnswer{evidence: line.MatchEvidence.AI, status: line.MatchEvidence.AIStatus}
	}
	return aiAnswer{}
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
				if recovered := recover(); recovered != nil {
					s.Logger.Error(ctx, "panic while asking the AI about a bank transaction", "error", fmt.Sprintf("%v", recovered), "bank_transaction_id", line.ID)
					run.setAnswer(line.ID, aiAnswer{status: types.AIStatusFailed})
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
	if found == nil || len(result.candidates) > 0 || result.customerID == "" {
		return result, nil
	}
	displaced = &types.DisplacedBy{BankTransactionID: found.BankTransactionID, ValueDate: found.ValueDate, InvoiceIDs: found.InvoiceIDs}
	numbers := map[string]string{}
	for _, inv := range append(append([]*invoice.Invoice(nil), run.open...), run.paid...) {
		numbers[inv.ID] = lo.FromPtr(inv.InvoiceNumber)
	}
	displaced.InvoiceNumbers = lo.Map(displaced.InvoiceIDs, func(id string, _ int) string { return lo.CoalesceOrEmpty(numbers[id], id) })
	result.classification, result.rule = types.MatchClassificationDoublePayment, types.MatchRuleNone
	result.reasons = append([]string{fmt.Sprintf("%s already paid by the bank line of %s; check whether this is a second payment",
		strings.Join(displaced.InvoiceNumbers, ", "), displaced.ValueDate.Format("2 Jan 2006"))}, result.reasons...)
	return result, displaced
}

// needsAI reports a result whose customer the rules could not settle, which an AI reading may help with.
func (s *paymentMatchingService) needsAI(result classifierResult) bool {
	return result.classification == types.MatchClassificationUnknownCustomer || result.classification == types.MatchClassificationCustomerUnclear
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
		key := strings.Join([]string{
			line.Currency, line.Amount.String(), line.ValueDate.Format("2006-01-02"),
			strings.ToUpper(strings.TrimSpace(lo.FromPtr(line.Narration))),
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
	switch result.classification {
	case types.MatchClassificationExactMatch, types.MatchClassificationMultipleInvoices, types.MatchClassificationOverpayment,
		types.MatchClassificationLikelyMatch:
	default:
		return
	}
	for _, c := range result.candidates {
		if c.AmountToApply == c.RemainingSeen {
			claimed[c.InvoiceID] = line.ID
		}
	}
}

func (s *paymentMatchingService) saveSuggestion(ctx context.Context, line *bankline.BankTransaction, result classifierResult, evidence *types.MatchEvidence, now time.Time) error {
	evidence.Confidence, evidence.RuleFired = lo.ToPtr(ruleConfidence[result.rule]), result.rule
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

// suggestedSplit turns a match into where the money would go: its invoices, and what is left as the customer's credit.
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
	split.CreditAmount = decimal.Max(line.Amount.Sub(placed), decimal.Zero)
	return split
}

// customerResolver finds the customers a line's own details name: chosen by a person, a learned alias, a unique
// customer whose name the payer's name starts with.
type customerResolver struct {
	service   *paymentMatchingService
	aliases   map[types.CustomerAliasKind]map[string]string
	byName    map[string]string
	ambiguous map[string]bool
	// names are the readable customers' names, for the evidence; a suppressed customer is never among them.
	names map[string]string
}

// newCustomerResolver reads the aliases the lines' payers have, the names of the invoices' customers, and the customers
// whose name starts like a payer's (so one with no open invoice is still recognised), keeping only customers the
// repository lets us read (a suppressed one is not). A narrowed run also reads the environment's customers sharing the
// invoices' customers' names, so a name two customers share stays ambiguous there too.
func (s *paymentMatchingService) newCustomerResolver(ctx context.Context, lines []*bankline.BankTransaction, invoices []*invoice.Invoice, narrowed bool) (*customerResolver, error) {
	r := &customerResolver{service: s, aliases: map[types.CustomerAliasKind]map[string]string{}, byName: map[string]string{}, ambiguous: map[string]bool{}, names: map[string]string{}}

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
			break
		}
		filter := types.NewCustomerFilter()
		filter.NamePrefixes = chunk
		filter.Limit = lo.ToPtr(resolverPayerNamesakes - read)
		customers, err := r.service.CustomerRepo.List(ctx, filter)
		if err != nil {
			return err
		}
		for _, c := range customers {
			r.addName(c)
		}
		read += len(customers)
	}
	return nil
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
		filter.Q = strings.TrimSpace(c.Name)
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
