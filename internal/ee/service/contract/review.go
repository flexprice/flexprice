package contract

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/ee/agents/services/extraction"
	contractagent "github.com/flexprice/flexprice/internal/ee/agents/services/extraction/contract"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// reviewDoc is the stored review: only the reviewer's changes to the extraction. Values holds the
// edited term values by path; the reviewed terms are the extraction with Values applied.
// Charges are only appended (AddedCharges, by kind) or marked removed, so a charge keeps its path.
type reviewDoc struct {
	Values         map[string]string                    `json:"values,omitempty"`
	Confirmed      []string                             `json:"confirmed,omitempty"`
	Customer       *dto.ContractReviewCustomer          `json:"customer,omitempty"`
	Products       map[string]dto.ContractReviewProduct `json:"products,omitempty"`
	AddedCharges   []types.ContractChargeKind           `json:"added_charges,omitempty"`
	RemovedCharges []string                             `json:"removed_charges,omitempty"`
	// Promises are the saved performance obligations; nil means one per charge.
	Promises *[]dto.ContractReviewPromise `json:"promises,omitempty"`
	// Revenue holds the revenue lines the reviewer changed, by charge path. A line with no Kind keeps the product's
	// amount, and one with no Recognition its timing.
	Revenue map[string]dto.ContractReviewPromise `json:"revenue,omitempty"`
}

// GetReview returns the working copy of the contract terms; before the first save it is the extraction.
func (c *contractIngestService) GetReview(ctx context.Context, contractID string) (*dto.ContractReviewResponse, error) {
	contract, out, doc, err := c.loadReview(ctx, contractID)
	if err != nil {
		return nil, err
	}
	return c.reviewView(ctx, contract, out, doc)
}

// SaveReviewStep applies one step's edits, confirmations and customer decision to the review.
func (c *contractIngestService) SaveReviewStep(ctx context.Context, contractID string, step types.ContractReviewStep, req *dto.SaveContractReviewRequest) (*dto.ContractReviewResponse, error) {
	if err := step.Validate(); err != nil {
		return nil, err
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	ctx = types.WithForceWriter(ctx)
	contract, out, doc, err := c.loadReview(ctx, contractID)
	if err != nil {
		return nil, err
	}
	created, err := c.isCreated(ctx, contract)
	if err != nil {
		return nil, err
	}
	if created {
		return nil, ierr.NewError("contract is already created").
			WithHint("The review can't change after its contract is created").
			WithReportableDetails(map[string]any{"contract_status": contract.ContractStatus()}).
			Mark(ierr.ErrInvalidOperation)
	}
	if err := c.applyChargeChanges(step, doc, len(out.Result.Charges), req); err != nil {
		return nil, err
	}

	// The extracted values with the added charges: a value set back to one of these undoes its edit.
	current, err := c.reviewed(out.Result, &reviewDoc{AddedCharges: doc.AddedCharges})
	if err != nil {
		return nil, err
	}
	if err := c.applyTerms(step, doc, c.termsByPath(current), req); err != nil {
		return nil, err
	}
	c.startOnSignedDate(&out.Result.Term, doc)
	if req.Customer != nil {
		if err := c.applyCustomerChoice(ctx, step, doc, req.Customer); err != nil {
			return nil, err
		}
	}
	if req.Products != nil {
		if err := c.applyProductChoices(ctx, step, doc, len(current.Charges), req.Products); err != nil {
			return nil, err
		}
	}
	if req.Promises != nil {
		if step == types.ContractReviewStepRevenue {
			err = c.applyRevenue(out.Result, doc, req.Promises)
		} else {
			err = c.applyPromises(ctx, step, doc, len(current.Charges), req.Promises)
		}
		if err != nil {
			return nil, err
		}
	}

	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to save the contract review").
			Mark(ierr.ErrInternal)
	}
	reviewed, err := c.reviewed(out.Result, doc)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(doc.Values[contractNamePath])
	if name == "" {
		name = suggestedContractName(reviewed)
	}
	saved := domainContract.NewBuilder(contract).WithReview(raw).WithName(name).Build()
	if err := c.contracts.UpdateReview(ctx, saved); err != nil {
		return nil, err
	}
	return c.reviewView(ctx, saved, out, doc)
}

// applyTerms saves the step's edited values and confirmed terms. terms are the extracted ones, by path.
func (c *contractIngestService) applyTerms(step types.ContractReviewStep, doc *reviewDoc, terms map[string]*extraction.Term, req *dto.SaveContractReviewRequest) error {
	for path, value := range req.Values {
		t, err := c.stepTerm(terms, step, path)
		if err != nil {
			return err
		}
		current, edited := doc.Values[path]
		unchanged := value == t.Value || (edited && value == current)
		if value != "" && !unchanged && !c.validValue(path, value) {
			return c.invalidValue(path, value)
		}
		if value == t.Value && !t.Derived {
			delete(doc.Values, path)
			continue
		}
		doc.Values[path] = value
	}
	for _, path := range req.Confirmed {
		t, err := c.stepTerm(terms, step, path)
		if err != nil {
			return err
		}
		// A confirmed default is saved, so it no longer follows the value it came from.
		if _, edited := doc.Values[path]; t.Derived && !edited {
			doc.Values[path] = t.Value
		}
	}
	doc.Confirmed = lo.Uniq(append(doc.Confirmed, req.Confirmed...))
	sort.Strings(doc.Confirmed)
	return nil
}

// loadReview reads the contract, its extraction and the reviewer's saved changes.
func (c *contractIngestService) loadReview(ctx context.Context, contractID string) (*domainContract.Contract, *extraction.Extraction, *reviewDoc, error) {
	contract, out, err := c.loadExtraction(ctx, contractID)
	if err != nil {
		return nil, nil, nil, err
	}
	if out == nil {
		return nil, nil, nil, ierr.NewError("contract terms are not extracted yet").
			WithHint("Wait until extraction_status is completed").
			Mark(ierr.ErrInvalidOperation)
	}

	var doc reviewDoc
	if raw := contract.Review(); len(raw) > 0 {
		if err := json.Unmarshal(raw, &doc); err != nil {
			return nil, nil, nil, ierr.WithError(err).
				WithHint("The saved contract review could not be read").
				Mark(ierr.ErrInternal)
		}
	}
	if doc.Values == nil {
		doc.Values = map[string]string{}
	}
	if doc.Confirmed == nil {
		doc.Confirmed = []string{}
	}
	if doc.Products == nil {
		doc.Products = map[string]dto.ContractReviewProduct{}
	}
	c.startOnSignedDate(&out.Result.Term, &doc)
	return contract, out, &doc, nil
}

// startOnSignedDate starts a contract that doesn't say when it starts on its signed date, as the reviewer left it.
func (c *contractIngestService) startOnSignedDate(term *extraction.ContractTerm, doc *reviewDoc) {
	stated := term.EffectiveDate.IsSet() && !term.EffectiveDate.Derived
	if stated || len(term.EffectiveDate.Options) > 0 {
		return
	}
	signed := term.SignedDate
	if value, ok := doc.Values[signedDatePath]; ok {
		signed.Value = value
	}
	if !signed.IsSet() {
		term.EffectiveDate.Value, term.EffectiveDate.Derived = "", false
		return
	}
	term.EffectiveDate = c.derivedTerm(signed.Value, signed.Confidence)
}

// reviewed returns a copy of the extracted terms with the reviewer's charges added and removed and
// values applied. A saved value for a term the result does not have is ignored.
func (c *contractIngestService) reviewed(extracted *extraction.Result, doc *reviewDoc) (*extraction.Result, error) {
	raw, err := json.Marshal(extracted)
	if err != nil {
		return nil, ierr.WithError(err).Mark(ierr.ErrInternal)
	}
	var r extraction.Result
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, ierr.WithError(err).Mark(ierr.ErrInternal)
	}
	r.CustomerMatch, r.Derived = nil, nil
	for _, kind := range doc.AddedCharges {
		r.Charges = append(r.Charges, c.blankCharge(kind))
	}
	terms := c.termsByPath(&r)
	for path, value := range doc.Values {
		if t, ok := terms[path]; ok {
			t.Value = value
		}
	}
	// A price set on the review ends the waiver; set back to zero, the charge is waived again.
	for i := range r.Charges {
		amount, err := decimal.NewFromString(r.Charges[i].Amount.Value)
		r.Charges[i].Waived = r.Charges[i].Waived && err == nil && amount.IsZero()
	}
	for _, path := range doc.RemovedCharges {
		if i, ok := c.chargeIndex(path, len(r.Charges)); ok {
			r.Charges[i].Removed = true
		}
	}
	return &r, nil
}

func (c *contractIngestService) blankCharge(kind types.ContractChargeKind) extraction.Charge {
	empty := extraction.Term{Options: []string{}}
	return extraction.Charge{
		Kind: kind, Name: empty, Amount: empty, ListAmount: empty, AmountPeriod: empty, BillingPeriod: empty, BillingTiming: empty,
		IncludedQuantity: empty, Unit: empty, Tiers: []extraction.Tier{}, Trigger: empty, RevenueRecognition: empty,
		PromiseName: empty, ServiceStart: empty, ServiceEnd: empty, ServiceMonths: empty, DeliveryDate: empty,
		Added: true,
	}
}

// applyChargeChanges appends the charges asked for and replaces the removed ones; products step only.
func (c *contractIngestService) applyChargeChanges(step types.ContractReviewStep, doc *reviewDoc, extracted int, req *dto.SaveContractReviewRequest) error {
	if len(req.AddCharges) == 0 && req.RemovedCharges == nil {
		return nil
	}
	if step != types.ContractReviewStepCharges && step != types.ContractReviewStepProducts {
		return ierr.NewError("charges changed on the wrong step").
			WithHint("Add and remove charges on the products step").
			Mark(ierr.ErrValidation)
	}
	doc.AddedCharges = append(doc.AddedCharges, req.AddCharges...)
	if req.RemovedCharges == nil {
		return nil
	}
	total := extracted + len(doc.AddedCharges)
	for _, path := range req.RemovedCharges {
		if _, ok := c.chargeIndex(path, total); !ok {
			return ierr.NewError("unknown charge to remove").
				WithHintf("%s is not a charge of this contract", path).
				WithReportableDetails(map[string]any{"path": path}).
				Mark(ierr.ErrValidation)
		}
	}
	doc.RemovedCharges = lo.Uniq(req.RemovedCharges)
	sort.Strings(doc.RemovedCharges)
	return nil
}

// applyMatches fills the customer and product choices the reviewer hasn't made; an uncertain product stays unchosen.
// It is applied on every read, never saved.
func (c *contractIngestService) applyMatches(extracted *extraction.Result, doc *reviewDoc, matches map[string]*dto.ContractProductMatch) {
	if match := extracted.CustomerMatch; doc.Customer == nil && match != nil {
		switch match.Status {
		case types.ContractCustomerMatchExisting:
			doc.Customer = &dto.ContractReviewCustomer{Choice: types.ContractReviewChoiceExisting, CustomerID: match.CustomerID}
		case types.ContractCustomerMatchPossible:
			// Candidates are stored best first.
			doc.Customer = &dto.ContractReviewCustomer{Choice: types.ContractReviewChoiceExisting, CustomerID: match.Candidates[0].CustomerID}
		case types.ContractCustomerMatchNew:
			doc.Customer = &dto.ContractReviewCustomer{Choice: types.ContractReviewChoiceNew}
		}
	}

	for i := range extracted.Charges {
		path := c.catalog.chargePath(i)
		_, decided := doc.Products[path]
		_, renamed := doc.Values[path+"."+nameField]
		if decided || renamed || c.isRemoved(doc, path) {
			continue
		}
		switch match := matches[path]; match.Status {
		case types.ContractProductMatchMatched:
			doc.Products[path] = dto.ContractReviewProduct{Choice: types.ContractReviewChoiceExisting, ProductID: match.ProductID}
		case types.ContractProductMatchNew:
			doc.Products[path] = dto.ContractReviewProduct{Choice: types.ContractReviewChoiceNew}
		}
	}
}

// isRemoved reports whether a term or charge path belongs to a removed charge.
func (c *contractIngestService) isRemoved(doc *reviewDoc, path string) bool {
	return lo.SomeBy(doc.RemovedCharges, func(charge string) bool { return path == charge || strings.HasPrefix(path, charge+".") })
}

// reviewView adds the current customer and product matches, the derived values and the revenue lines.
func (c *contractIngestService) reviewView(ctx context.Context, contract *domainContract.Contract, out *extraction.Extraction, doc *reviewDoc) (*dto.ContractReviewResponse, error) {
	reviewed, err := c.reviewed(out.Result, doc)
	if err != nil {
		return nil, err
	}
	extracted, err := c.reviewed(out.Result, &reviewDoc{AddedCharges: doc.AddedCharges})
	if err != nil {
		return nil, err
	}
	edited := c.editedPaths(extracted, reviewed)

	result := *reviewed
	// The name is built from the customer, type and start, until the reviewer names the contract themselves.
	if strings.TrimSpace(doc.Values[contractNamePath]) == "" {
		result.ContractName = extraction.Term{Value: suggestedContractName(&result), Confidence: 100}
	}
	result.CustomerMatch = out.Result.CustomerMatch
	result.Derived = c.derive(&result)
	matches := c.productMatches(ctx, contract.ID(), result.Charges)
	c.applyMatches(out.Result, doc, matches)
	for path := range matches {
		if c.isRemoved(doc, path) {
			delete(matches, path)
		}
	}
	suggested := c.chargePromises(&result, matches, doc.Products, c.productNames(ctx, matches, doc.Products))
	revenue := c.revenueLines(&result, doc, suggested)
	termStart, hasStart := c.parseDate(result.Term.EffectiveDate.Value)
	for i, line := range revenue {
		first, last, ok := c.promisePeriod(line, termStart)
		if ok && (hasStart || line.ServiceDurationUnit == "") {
			revenue[i].FirstDay, revenue[i].LastDay = first.Format(dateLayout), last.Format(dateLayout)
		}
	}
	promises := suggested
	if doc.Promises != nil {
		promises = *doc.Promises
	}

	return &dto.ContractReviewResponse{
		ContractID:        contract.ID(),
		Result:            &result,
		Confirmed:         doc.Confirmed,
		Edited:            edited,
		Customer:          doc.Customer,
		Products:          doc.Products,
		ProductMatches:    matches,
		Promises:          promises,
		SuggestedPromises: suggested,
		Revenue:           revenue,
		Checks:            c.reviewChecks(&result, promises),
	}, nil
}

// reviewChecks lists what does not add up across the reviewed contract: charges that miss the contract value, a
// charge invoiced at a cadence the term does not divide into, a promise outside the term, and a stated end date the
// term length contradicts. Each needs the values it compares; a missing one skips the check.
// TODO(FLE-3155): remove with the response's checks once the portal shows the validations instead.
func (c *contractIngestService) reviewChecks(r *extraction.Result, promises []dto.ContractReviewPromise) []dto.ContractReviewCheck {
	checks := []dto.ContractReviewCheck{}
	termMonths, monthsOK := c.parseInt(r.Term.TermMonths.Value)
	monthsOK = monthsOK && termMonths > 0
	termStart, startOK := c.parseDate(r.Term.EffectiveDate.Value)
	termEnd, endOK := c.parseDate(r.Derived.EndDate.Value)

	if want, err := decimal.NewFromString(r.ContractValue.Value); err == nil && monthsOK {
		total, priced := decimal.Zero, true
		for _, ch := range r.Charges {
			if ch.Removed {
				continue
			}
			v, err := decimal.NewFromString(c.chargeValue(ch, termMonths, r.Billing.Currency.Value))
			if err != nil {
				priced = false
				break
			}
			total = total.Add(v)
		}
		if priced && !total.Equal(want) {
			checks = append(checks, dto.ContractReviewCheck{Step: types.ContractReviewStepCharges, Path: contractValuePath,
				Message: fmt.Sprintf("The charges come to %s over the term, not the contract value of %s.", total, want)})
		}
	}

	for i, ch := range r.Charges {
		if ch.Removed || ch.Kind != types.ContractChargeKindRecurringFixed || !monthsOK {
			continue
		}
		every := types.MonthsPerPeriod(types.BillingPeriod(lo.CoalesceOrEmpty(ch.BillingPeriod.Value, ch.AmountPeriod.Value)))
		if every > 0 && termMonths%every != 0 {
			checks = append(checks, dto.ContractReviewCheck{Step: types.ContractReviewStepCharges, Path: c.catalog.chargePath(i) + "." + billingPeriodField,
				Message: fmt.Sprintf("“%s” is invoiced every %d months, which does not divide the %d-month term.", ch.Name.Value, every, termMonths)})
		}
	}

	if startOK && endOK {
		for i, p := range promises {
			from, to, ok := c.promisePeriod(p, termStart)
			if ok && (from.Before(termStart) || to.After(termEnd)) {
				checks = append(checks, dto.ContractReviewCheck{Step: types.ContractReviewStepPromises, Path: fmt.Sprintf("promises[%d]", i),
					Message: fmt.Sprintf("“%s” falls outside the contract term, %s to %s.", lo.CoalesceOrEmpty(p.Name, p.ProductName), termStart.Format(dateLayout), termEnd.Format(dateLayout))})
			}
		}
	}

	if stated, ok := c.parseDate(r.Term.EndDate.Value); ok && endOK && !stated.Equal(termEnd) {
		checks = append(checks, dto.ContractReviewCheck{Step: types.ContractReviewStepTerms, Path: termMonthsPath,
			Message: fmt.Sprintf("The contract states an end date of %s, but a %d-month term from %s ends on %s.", stated.Format(dateLayout), termMonths, termStart.Format(dateLayout), termEnd.Format(dateLayout))})
	}
	return checks
}

// promisePeriod is when a promise is delivered: its delivery date, its service period, or its duration from the term
// start, e.g. 6 months from 2026-11-01 is 2026-11-01 to 2027-04-30.
func (c *contractIngestService) promisePeriod(p dto.ContractReviewPromise, termStart time.Time) (time.Time, time.Time, bool) {
	if delivered, ok := c.parseDate(p.DeliveryDate); ok {
		return delivered, delivered, true
	}
	switch p.ServiceDurationUnit {
	case types.ContractServiceDurationDay:
		return termStart, termStart.AddDate(0, 0, p.ServiceDuration-1), p.ServiceDuration > 0
	case types.ContractServiceDurationMonth:
		return termStart, types.AddMonthsClamped(termStart, p.ServiceDuration).AddDate(0, 0, -1), p.ServiceDuration > 0
	case types.ContractServiceDurationYear:
		return termStart, types.AddMonthsClamped(termStart, 12*p.ServiceDuration).AddDate(0, 0, -1), p.ServiceDuration > 0
	}
	from, fromOK := c.parseDate(p.ServiceStart)
	to, toOK := c.parseDate(p.ServiceEnd)
	return from, to, fromOK && toOK
}

func (c *contractIngestService) productMatches(ctx context.Context, contractID string, charges []extraction.Charge) map[string]*dto.ContractProductMatch {
	matches, err := c.catalog.Match(ctx, charges)
	if err != nil {
		c.logger.Error(ctx, "contract product match failed", "error", err, "contract_id", contractID)
		return c.catalog.Unavailable(charges)
	}
	return matches
}

// applyProductChoices replaces the product decisions; every key must be a charge of this contract.
func (c *contractIngestService) applyProductChoices(ctx context.Context, step types.ContractReviewStep, doc *reviewDoc, charges int, choices map[string]dto.ContractReviewProduct) error {
	if step != types.ContractReviewStepCharges && step != types.ContractReviewStepProducts {
		return ierr.NewError("products saved on the wrong step").
			WithHint("Save product decisions on the products step").
			Mark(ierr.ErrValidation)
	}
	paths := lo.Keys(choices)
	sort.Strings(paths)
	for _, path := range paths {
		if !c.isChargePath(path, charges) {
			return ierr.NewError("unknown charge for a product decision").
				WithHintf("%s is not a charge of this contract", path).
				WithReportableDetails(map[string]any{"path": path}).
				Mark(ierr.ErrValidation)
		}
		if err := c.validProductChoice(ctx, path, choices[path]); err != nil {
			return err
		}
	}
	doc.Products = lo.Assign(choices)
	return nil
}

// applyPromises replaces the performance obligations; the old promises step only.
// TODO(FLE-3155): remove with validPromiseDates, reviewDoc.Promises and the response's promises once the portal saves
// the revenue step.
func (c *contractIngestService) applyPromises(ctx context.Context, step types.ContractReviewStep, doc *reviewDoc, charges int, promises []dto.ContractReviewPromise) error {
	if step != types.ContractReviewStepPromises {
		return ierr.NewError("promises saved on the wrong step").
			WithHint("Save promises on the revenue step").
			Mark(ierr.ErrValidation)
	}
	for i, p := range promises {
		promises[i].FirstDay, promises[i].LastDay = "", ""
		path := "promises[" + strconv.Itoa(i) + "]"
		if !c.validAmount(p.Value) {
			return c.invalidValue(path+".value", p.Value)
		}
		if p.Kind == "" {
			return c.invalidValue(path+".kind", string(p.Kind))
		}
		if p.Recognition == "" {
			return c.invalidValue(path+".recognition", string(p.Recognition))
		}
		if err := c.validPromiseDates(path, p); err != nil {
			return err
		}
		if _, ok := c.chargeIndex(p.Source, charges); p.Source != "" && !ok {
			return c.invalidValue(path+".source", p.Source)
		}
		if p.ProductID != "" {
			if err := c.validProductChoice(ctx, path, dto.ContractReviewProduct{Choice: types.ContractReviewChoiceExisting, ProductID: p.ProductID}); err != nil {
				return err
			}
			continue
		}
		if strings.TrimSpace(p.ProductName) == "" {
			return ierr.NewError("promise has no product").
				WithHintf("Choose a product or name a new one for %s", path).
				WithReportableDetails(map[string]any{"path": path}).
				Mark(ierr.ErrValidation)
		}
	}
	doc.Promises = &promises
	return nil
}

// applyRevenue replaces the reviewer's changes to the revenue lines, keeping only what differs from the product: a
// changed amount, or a changed timing. An incomplete line is saved, and reported by the validations.
func (c *contractIngestService) applyRevenue(extracted *extraction.Result, doc *reviewDoc, lines []dto.ContractReviewPromise) error {
	r, err := c.reviewed(extracted, doc)
	if err != nil {
		return err
	}
	r.Derived = c.derive(r)
	suggested := map[string]dto.ContractReviewPromise{}
	for _, line := range c.chargePromises(r, nil, nil, nil) {
		suggested[line.Source] = line
	}

	changes := map[string]dto.ContractReviewPromise{}
	for i, line := range lines {
		path := fmt.Sprintf("promises[%d]", i)
		product, ok := suggested[line.Source]
		if !ok {
			return c.invalidValue(path+".source", line.Source)
		}
		if line.Value != "" && !c.validAmount(line.Value) {
			return c.invalidValue(path+".value", line.Value)
		}
		change := dto.ContractReviewPromise{}
		timing := c.revenueTiming(line)
		if line.Recognition != "" && timing != c.revenueTiming(product) {
			if err := c.validRevenueTiming(path, timing); err != nil {
				return err
			}
			change = timing
		}
		change.Source = line.Source
		value, _ := decimal.NewFromString(line.Value)
		price, priceErr := decimal.NewFromString(product.Value)
		sameAmount := line.Value == product.Value || (line.Value != "" && priceErr == nil && value.Equal(price))
		// An as-invoiced line earns what is invoiced, so its amount always follows the product.
		if (line.Value != "" || line.Kind != "") && !sameAmount && line.Recognition != types.RecognitionMethodAsInvoiced {
			change.Kind, change.Value = types.ContractPromiseKindFixed, line.Value
		}
		if change.Kind != "" || change.Recognition != "" {
			changes[line.Source] = change
		}
	}
	doc.Revenue = changes
	return nil
}

// revenueTiming is only the timing of a line: a delivery date, a duration, a service period, or none when as-invoiced.
func (c *contractIngestService) revenueTiming(line dto.ContractReviewPromise) dto.ContractReviewPromise {
	timing := dto.ContractReviewPromise{Recognition: line.Recognition}
	switch {
	case line.Recognition == types.RecognitionMethodAsInvoiced:
	case line.Recognition == types.RecognitionMethodPointInTime:
		timing.DeliveryDate = line.DeliveryDate
	case line.ServiceDurationUnit != "":
		timing.ServiceDuration, timing.ServiceDurationUnit = line.ServiceDuration, line.ServiceDurationUnit
	default:
		timing.ServiceStart, timing.ServiceEnd = line.ServiceStart, line.ServiceEnd
	}
	return timing
}

// validRevenueTiming refuses a malformed date or duration; a blank one is left for the validations to report.
func (c *contractIngestService) validRevenueTiming(path string, timing dto.ContractReviewPromise) error {
	dates := map[string]string{deliveryDateField: timing.DeliveryDate, serviceStartField: timing.ServiceStart, serviceEndField: timing.ServiceEnd}
	for field, date := range dates {
		if date != "" && !c.validDate(date) {
			return c.invalidValue(path+"."+field, date)
		}
	}
	if timing.ServiceDuration < 0 || timing.ServiceDuration > maxDuration[timing.ServiceDurationUnit] {
		return c.invalidValue(path+".service_duration", strconv.Itoa(timing.ServiceDuration))
	}
	return nil
}

// validPromiseDates checks a point-in-time promise has only a delivery date, and a straight-line one either
// a duration in months or a start and an end on or after it, never both. An as-invoiced one needs no dates.
func (c *contractIngestService) validPromiseDates(path string, p dto.ContractReviewPromise) error {
	if p.Recognition == types.RecognitionMethodAsInvoiced {
		return nil
	}
	if p.Recognition != types.RecognitionMethodStraightLine {
		if _, ok := c.parseDate(p.DeliveryDate); !ok {
			return c.invalidValue(path+"."+deliveryDateField, p.DeliveryDate)
		}
		if p.ServiceStart != "" {
			return c.invalidValue(path+"."+serviceStartField, p.ServiceStart)
		}
		if p.ServiceEnd != "" {
			return c.invalidValue(path+"."+serviceEndField, p.ServiceEnd)
		}
		if p.ServiceDuration != 0 || p.ServiceDurationUnit != "" {
			return c.invalidValue(path+".service_duration", strconv.Itoa(p.ServiceDuration))
		}
		return nil
	}
	if p.DeliveryDate != "" {
		return c.invalidValue(path+"."+deliveryDateField, p.DeliveryDate)
	}
	if p.ServiceDuration != 0 || p.ServiceDurationUnit != "" {
		if longest, ok := maxDuration[p.ServiceDurationUnit]; !ok || p.ServiceDuration <= 0 || p.ServiceDuration > longest {
			return c.invalidValue(path+".service_duration", strconv.Itoa(p.ServiceDuration))
		}
		if p.ServiceStart != "" {
			return c.invalidValue(path+"."+serviceStartField, p.ServiceStart)
		}
		if p.ServiceEnd != "" {
			return c.invalidValue(path+"."+serviceEndField, p.ServiceEnd)
		}
		return nil
	}
	start, ok := c.parseDate(p.ServiceStart)
	if !ok {
		return c.invalidValue(path+"."+serviceStartField, p.ServiceStart)
	}
	if end, ok := c.parseDate(p.ServiceEnd); !ok || end.Before(start) {
		return c.invalidValue(path+"."+serviceEndField, p.ServiceEnd)
	}
	return nil
}

// maxDuration is the longest promise duration accepted per unit: ten years.
var maxDuration = map[types.ContractServiceDurationUnit]int{types.ContractServiceDurationDay: 3660, types.ContractServiceDurationMonth: maxTermMonths, types.ContractServiceDurationYear: maxTermMonths / 12}

// revenueLines are the billed products' suggested promises with the reviewer's changes, in charge order.
func (c *contractIngestService) revenueLines(r *extraction.Result, doc *reviewDoc, suggested []dto.ContractReviewPromise) []dto.ContractReviewPromise {
	lines := []dto.ContractReviewPromise{}
	for _, line := range suggested {
		i, ok := c.chargeIndex(line.Source, len(r.Charges))
		if !ok || !c.isBillable(r.Charges[i]) {
			continue
		}
		change := doc.Revenue[line.Source]
		if change.Kind != "" {
			line.Value = change.Value
		}
		if change.Recognition != "" {
			line.Recognition, line.DeliveryDate = change.Recognition, change.DeliveryDate
			line.ServiceDuration, line.ServiceDurationUnit = change.ServiceDuration, change.ServiceDurationUnit
			line.ServiceStart, line.ServiceEnd = change.ServiceStart, change.ServiceEnd
		}
		lines = append(lines, line)
	}
	return lines
}

// chargePromises proposes one fixed promise per charge, for the charge's product and its value over the term:
// a charge billed once on its delivery date (else the contract start), any other straight-line over the period it
// states (a start with an end or months, or up to the contract's end), else over the months it states or the term,
// counted from the contract start. Each is named for what the charge promises, else its product.
func (c *contractIngestService) chargePromises(r *extraction.Result, matches map[string]*dto.ContractProductMatch, decisions map[string]dto.ContractReviewProduct, productNames map[string]string) []dto.ContractReviewPromise {
	months, _ := c.parseInt(r.Term.TermMonths.Value)
	contractStart, contractEnd := r.Term.EffectiveDate.Value, ""
	if r.Derived != nil {
		contractEnd = r.Derived.EndDate.Value
	}
	validMonths := func(v string) (int, bool) {
		n, ok := c.parseInt(v)
		return n, ok && n > 0 && n <= maxTermMonths
	}
	date := func(t extraction.Term, fallback string) string {
		if _, ok := c.parseDate(t.Value); ok {
			return t.Value
		}
		return fallback
	}
	promises := []dto.ContractReviewPromise{}
	for i, ch := range r.Charges {
		if ch.Removed {
			continue
		}
		path := c.catalog.chargePath(i)
		p := dto.ContractReviewPromise{Source: path, ProductName: ch.Name.Value, Value: c.chargeValue(ch, months, r.Billing.Currency.Value), Kind: types.ContractPromiseKindFixed,
			Recognition: types.RecognitionMethodPointInTime, DeliveryDate: date(ch.DeliveryDate, contractStart)}
		if !c.billsOnce(ch) {
			p.Recognition, p.DeliveryDate = types.RecognitionMethodStraightLine, ""
			start, startOK := c.parseDate(ch.ServiceStart.Value)
			n, monthsOK := validMonths(ch.ServiceMonths.Value)
			termMonths, termOK := validMonths(r.Term.TermMonths.Value)
			switch {
			case startOK && date(ch.ServiceEnd, "") != "":
				p.ServiceStart, p.ServiceEnd = ch.ServiceStart.Value, ch.ServiceEnd.Value
			case startOK && monthsOK:
				p.ServiceStart, p.ServiceEnd = ch.ServiceStart.Value, types.AddMonthsClamped(start, n).AddDate(0, 0, -1).Format(dateLayout)
			case startOK && contractEnd != "" && ch.ServiceStart.Value != contractStart:
				p.ServiceStart, p.ServiceEnd = ch.ServiceStart.Value, contractEnd
			case monthsOK:
				p.ServiceDuration, p.ServiceDurationUnit = c.duration(n)
			case termOK:
				p.ServiceDuration, p.ServiceDurationUnit = c.duration(termMonths)
			default:
				p.ServiceStart, p.ServiceEnd = date(ch.ServiceStart, contractStart), date(ch.ServiceEnd, contractEnd)
			}
		}
		match := matches[path]
		decision, decided := decisions[path]
		switch {
		case decided && decision.Choice == types.ContractReviewChoiceExisting:
			p.ProductID = decision.ProductID
		case decided && strings.TrimSpace(decision.Name) != "":
			p.ProductName = strings.TrimSpace(decision.Name)
		case !decided && match != nil && match.Status == types.ContractProductMatchMatched:
			p.ProductID = match.ProductID
		}
		if name, ok := productNames[p.ProductID]; ok {
			p.ProductName = name
		}
		p.Name = lo.CoalesceOrEmpty(strings.TrimSpace(ch.PromiseName.Value), p.ProductName)
		promises = append(promises, p)
	}
	return promises
}

func (c *contractIngestService) productNames(ctx context.Context, matches map[string]*dto.ContractProductMatch, decisions map[string]dto.ContractReviewProduct) map[string]string {
	names := map[string]string{}
	for _, m := range matches {
		for _, candidate := range m.Candidates {
			names[candidate.ProductID] = candidate.Name
		}
	}
	for _, d := range decisions {
		if d.Choice != types.ContractReviewChoiceExisting {
			continue
		}
		if _, known := names[d.ProductID]; known {
			continue
		}
		prod, err := c.catalog.Get(ctx, d.ProductID)
		if err != nil {
			continue
		}
		names[d.ProductID] = prod.Name
	}
	return names
}

// duration states months in whole years when it can, e.g. 24 months as 2 years.
func (c *contractIngestService) duration(months int) (int, types.ContractServiceDurationUnit) {
	if months%12 == 0 {
		return months / 12, types.ContractServiceDurationYear
	}
	return months, types.ContractServiceDurationMonth
}

// chargeValue is what a charge comes to over the term: a recurring fee for every period, a one-time fee once.
func (c *contractIngestService) chargeValue(ch extraction.Charge, termMonths int, currency string) string {
	amount, err := decimal.NewFromString(ch.Amount.Value)
	if err != nil {
		return ""
	}
	quotedOver := types.MonthsPerPeriod(types.BillingPeriod(ch.AmountPeriod.Value))
	if ch.Kind == types.ContractChargeKindRecurringFixed && quotedOver > 0 && termMonths > 0 {
		amount = amount.Mul(decimal.NewFromInt(int64(termMonths))).Div(decimal.NewFromInt(int64(quotedOver)))
	}
	return types.RoundToCurrencyPrecision(amount, currency).String()
}

func (c *contractIngestService) validProductChoice(ctx context.Context, path string, choice dto.ContractReviewProduct) error {
	switch choice.Choice {
	case types.ContractReviewChoiceNew:
		if choice.ProductID != "" {
			return ierr.NewError("product_id set for a new product").
				WithHintf("Leave product_id empty for %s when creating a new product", path).
				WithReportableDetails(map[string]any{"path": path}).
				Mark(ierr.ErrValidation)
		}
	case types.ContractReviewChoiceExisting:
		if choice.ProductID == "" {
			return ierr.NewError("product_id is required").
				WithHintf("Choose the existing product for %s", path).
				WithReportableDetails(map[string]any{"path": path}).
				Mark(ierr.ErrValidation)
		}
		_, err := c.catalog.Get(ctx, choice.ProductID)
		if ierr.IsNotFound(err) {
			return ierr.WithError(err).
				WithHint("The chosen product was not found").
				WithReportableDetails(map[string]any{"path": path, "product_id": choice.ProductID}).
				Mark(ierr.ErrValidation)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (c *contractIngestService) isChargePath(path string, charges int) bool {
	_, ok := c.chargeIndex(path, charges)
	return ok
}

// chargeIndex reads i from "charges[i]" when it is one of the first `charges` charges.
func (c *contractIngestService) chargeIndex(path string, charges int) (int, bool) {
	index, ok := strings.CutPrefix(path, "charges[")
	if !ok {
		return 0, false
	}
	index, ok = strings.CutSuffix(index, "]")
	if !ok {
		return 0, false
	}
	i, err := strconv.Atoi(index)
	return i, err == nil && i >= 0 && i < charges && strconv.Itoa(i) == index
}

func (c *contractIngestService) applyCustomerChoice(ctx context.Context, step types.ContractReviewStep, doc *reviewDoc, choice *dto.ContractReviewCustomer) error {
	if step != types.ContractReviewStepCustomer && step != types.ContractReviewStepOverview {
		return ierr.NewError("customer saved on the wrong step").
			WithHint("Save the customer decision on the overview step").
			Mark(ierr.ErrValidation)
	}
	switch choice.Choice {
	case types.ContractReviewChoiceNew:
		if choice.CustomerID != "" {
			return ierr.NewError("customer_id set for a new customer").
				WithHint("Leave customer_id empty when creating a new customer").
				Mark(ierr.ErrValidation)
		}
	case types.ContractReviewChoiceExisting:
		if choice.CustomerID == "" {
			return ierr.NewError("customer_id is required").
				WithHint("Choose the existing customer this contract is for").
				Mark(ierr.ErrValidation)
		}
		_, err := c.publishedCustomer(ctx, choice.CustomerID)
		if ierr.IsNotFound(err) {
			return ierr.WithError(err).
				WithHint("The chosen customer was not found").
				WithReportableDetails(map[string]any{"customer_id": choice.CustomerID}).
				Mark(ierr.ErrValidation)
		}
		if err != nil {
			return err
		}
	}
	doc.Customer = &dto.ContractReviewCustomer{Choice: choice.Choice, CustomerID: choice.CustomerID}
	return nil
}

func (c *contractIngestService) termsByPath(r *extraction.Result) map[string]*extraction.Term {
	terms := map[string]*extraction.Term{}
	c.eachTerm(r, func(path string, t *extraction.Term) { terms[path] = t })
	return terms
}

func (c *contractIngestService) stepTerm(terms map[string]*extraction.Term, step types.ContractReviewStep, path string) (*extraction.Term, error) {
	t, ok := terms[path]
	if !ok || (c.stepFor(path) != step && c.oldStepFor(path) != step) {
		return nil, ierr.NewError("unknown term for this step").
			WithHintf("%s is not a term of the %s step", path, step).
			WithReportableDetails(map[string]any{"path": path, "step": step}).
			Mark(ierr.ErrValidation)
	}
	return t, nil
}

// editedPaths lists the terms whose reviewed value differs from the extracted one.
func (c *contractIngestService) editedPaths(extracted, reviewed *extraction.Result) []string {
	before := c.termsByPath(extracted)
	edited := []string{}
	c.eachTerm(reviewed, func(path string, t *extraction.Term) {
		if orig, ok := before[path]; ok && orig.Value != t.Value {
			edited = append(edited, path)
		}
	})
	sort.Strings(edited)
	return edited
}

// validValue checks a term value against the format the extraction uses for that field.
func (c *contractIngestService) validValue(path, value string) bool {
	switch path[strings.LastIndex(path, ".")+1:] {
	case "signed_date", "effective_date", "end_date", "expiry":
		return c.validDate(value)
	case "term_months", "renewal_term_months", "notice_days":
		return c.validCount(value)
	case "auto_renew":
		return value == "true" || value == "false"
	case "amount", "list_amount", "included_quantity", "contract_value":
		return c.validAmount(value)
	case "amount_period", "billing_period", "period":
		return c.validPeriod(value)
	case "billing_timing":
		return c.validTiming(value)
	case "contract_type":
		return value == contractagent.ContractTypeNew || value == contractagent.ContractTypeAmendment || value == contractagent.ContractTypeRenewal
	case "address_country":
		return validator.GetValidator().Var(value, "iso3166_1_alpha2") == nil
	case "currency":
		return len(value) == 3 && strings.Trim(value, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") == ""
	}
	return true
}

func (c *contractIngestService) invalidValue(path, value string) error {
	return ierr.NewError("invalid term value").
		WithHintf("%s has an invalid value", path).
		WithReportableDetails(map[string]any{"field": path, "value": value}).
		Mark(ierr.ErrValidation)
}

func (c *contractIngestService) validDate(v string) bool {
	_, ok := c.parseDate(v)
	return ok
}

func (c *contractIngestService) validCount(v string) bool {
	n, ok := c.parseInt(v)
	return ok && n >= 0
}

func (c *contractIngestService) validAmount(v string) bool {
	d, err := decimal.NewFromString(v)
	return err == nil && !d.IsNegative()
}

func (c *contractIngestService) validPeriod(v string) bool {
	return lo.Contains([]string{
		contractagent.BillingPeriodMonthly, contractagent.BillingPeriodQuarterly, contractagent.BillingPeriodHalfYearly,
		contractagent.BillingPeriodAnnual, contractagent.BillingPeriodWeekly, contractagent.BillingPeriodDaily,
		contractagent.BillingPeriodOneTime,
	}, v)
}

func (c *contractIngestService) validTiming(v string) bool {
	return v == contractagent.BillingTimingAdvance || v == contractagent.BillingTimingArrears
}
