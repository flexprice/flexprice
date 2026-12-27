package contract

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/ee/agents/services/extraction"
	contractagent "github.com/flexprice/flexprice/internal/ee/agents/services/extraction/contract"
	ierr "github.com/flexprice/flexprice/internal/errors"
	productRepo "github.com/flexprice/flexprice/internal/repository/product"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

const messageDateLayout = "Jan 2, 2006"

// termLabels name the terms, by path or charge field, that do not read as what the review calls them.
var termLabels = map[string]string{
	effectiveDatePath:  "start date",
	termMonthsPath:     "duration",
	legalNamePath:      "customer name",
	addressLine1Path:   "address",
	addressLine2Path:   "second address line",
	amountField:        "price",
	listAmountField:    "list price",
	amountPeriodField:  "price period",
	billingPeriodField: "invoice frequency",
	billingTimingField: "invoice timing",
	serviceMonthsField: "months of service",
}

// GetReviewValidations lists what stops the reviewed contract from being created, in stage order. A created
// contract has none.
func (c *contractIngestService) GetReviewValidations(ctx context.Context, contractID string) (*dto.ContractValidationsResponse, error) {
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
		return &dto.ContractValidationsResponse{Validations: []dto.ContractValidation{}}, nil
	}

	_, validations, err := c.buildDraft(ctx, contract, out, doc)
	if err != nil {
		return nil, err
	}
	return &dto.ContractValidationsResponse{Validations: validations}, nil
}

func (c *contractIngestService) CompleteReview(ctx context.Context, contractID string) (*dto.ContractResponse, error) {
	ctx = types.WithForceWriter(ctx)
	contract, out, doc, err := c.loadReview(ctx, contractID)
	if err != nil {
		return nil, err
	}
	req, validations, err := c.buildDraft(ctx, contract, out, doc)
	if err != nil {
		return nil, err
	}
	if err := c.canCompleteDraft(ctx, contract, req); err != nil {
		return nil, err
	}
	if len(validations) > 0 {
		return nil, ierr.NewError("contract review is not finished").
			WithHint("Fix what is left on the review before creating the contract").
			WithReportableDetails(map[string]any{"validations": validations}).
			Mark(ierr.ErrValidation)
	}
	return c.CompleteDraft(ctx, contractID, req)
}

// buildDraft turns the saved review into the request that creates its contract, and lists what stops it. The request
// is complete only when the list is empty.
func (c *contractIngestService) buildDraft(ctx context.Context, contract *domainContract.Contract, out *extraction.Extraction, doc *reviewDoc) (*dto.CompleteDraftRequest, []dto.ContractValidation, error) {
	c.applyMatches(out.Result, doc, c.productMatches(ctx, contract.ID(), out.Result.Charges))
	r, err := c.reviewed(out.Result, doc)
	if err != nil {
		return nil, nil, err
	}
	r.Derived = c.derive(r)
	settled := append(lo.Keys(doc.Values), doc.Confirmed...)
	req := &dto.CompleteDraftRequest{Activate: true}

	validations, err := c.draftCustomer(ctx, contract.ID(), r, doc, req)
	if err != nil {
		return nil, nil, err
	}
	validations = append(validations, c.draftTerm(r, settled, req)...)
	productNames, productValidations, err := c.draftProducts(ctx, r, doc, req)
	if err != nil {
		return nil, nil, err
	}
	validations = append(validations, productValidations...)
	validations = append(validations, c.draftInvoicing(r, doc, req)...)
	validations = append(validations, c.draftRevenue(r, doc, productNames, req)...)
	validations = append(validations, c.unsureValues(r, doc, settled, validations)...)

	sort.SliceStable(validations, func(i, j int) bool {
		return lo.IndexOf(types.ContractReviewStages, validations[i].Stage) < lo.IndexOf(types.ContractReviewStages, validations[j].Stage)
	})
	return req, validations, nil
}

func (c *contractIngestService) draftCustomer(ctx context.Context, contractID string, r *extraction.Result, doc *reviewDoc, req *dto.CompleteDraftRequest) ([]dto.ContractValidation, error) {
	validations := []dto.ContractValidation{}
	flag := func(path, message string) {
		validations = append(validations, dto.ContractValidation{Stage: types.ContractReviewStepOverview, Type: types.ContractValidationInvalid, Path: path, Message: message})
	}

	req.Timezone = types.DefaultTimezone
	if doc.Customer == nil {
		flag(customerMatchPath, "Choose the customer.")
		return validations, nil
	}
	if doc.Customer.Choice == types.ContractReviewChoiceExisting {
		customer, err := c.publishedCustomer(ctx, doc.Customer.CustomerID)
		if ierr.IsNotFound(err) {
			flag(customerMatchPath, "The chosen customer no longer exists. Choose another one.")
			return validations, nil
		}
		if err != nil {
			return nil, err
		}
		req.CustomerID = customer.ID
		req.Timezone = lo.CoalesceOrEmpty(customer.Timezone, types.DefaultTimezone)
		return validations, nil
	}

	req.Customer = &dto.CreateCustomerRequest{
		// The contract ID keeps it from clashing with a customer of the same name.
		ExternalID:        "cust-" + contractID,
		Name:              strings.TrimSpace(r.Customer.LegalName.Value),
		Email:             strings.TrimSpace(r.Customer.BillingEmail.Value),
		AddressLine1:      r.Customer.Line1.Value,
		AddressLine2:      r.Customer.Line2.Value,
		AddressCity:       r.Customer.City.Value,
		AddressState:      r.Customer.State.Value,
		AddressPostalCode: r.Customer.PostalCode.Value,
		AddressCountry:    r.Customer.Country.Value,
		Timezone:          req.Timezone,
	}
	broken := ierr.ReportableDetails(req.Customer.Validate())
	if _, ok := broken["Name"]; ok {
		flag(legalNamePath, "Enter the new customer's name, up to 255 characters.")
	}
	if _, ok := broken["Email"]; ok {
		flag(billingEmailPath, "Enter a valid billing email, or leave it empty.")
	}

	// Creation counts bytes, not letters.
	address := []struct {
		path, value, label string
		longest            int
	}{
		{addressLine1Path, req.Customer.AddressLine1, "address", 255},
		{addressLine2Path, req.Customer.AddressLine2, "second address line", 255},
		{addressCityPath, req.Customer.AddressCity, "city", 100},
		{addressStatePath, req.Customer.AddressState, "state", 100},
		{addressPostalCodePath, req.Customer.AddressPostalCode, "postal code", 20},
	}
	for _, field := range address {
		if len(field.value) > field.longest {
			flag(field.path, fmt.Sprintf("The %s is too long. Shorten it to %d characters.", field.label, field.longest))
		}
	}
	if _, ok := broken["AddressCountry"]; ok {
		flag(addressCountryPath, "Choose the country.")
	}
	return validations, nil
}

// draftTerm sets the contract's value, currency and dates: midnight in the customer's timezone, ending the day after
// the last day of the term.
func (c *contractIngestService) draftTerm(r *extraction.Result, settled []string, req *dto.CompleteDraftRequest) []dto.ContractValidation {
	validations := []dto.ContractValidation{}
	flag := func(path, message string) {
		validations = append(validations, dto.ContractValidation{Stage: types.ContractReviewStepOverview, Type: types.ContractValidationInvalid, Path: path, Message: message})
	}

	value, err := decimal.NewFromString(r.ContractValue.Value)
	if err != nil {
		flag(contractValuePath, "Enter the contract value.")
	}
	req.ContractValue = value
	req.Currency = strings.ToLower(r.Billing.Currency.Value)
	if req.Currency == "" {
		flag(currencyPath, "Choose the currency.")
	}
	start, startOK := c.parseDate(r.Term.EffectiveDate.Value)
	if !startOK {
		flag(effectiveDatePath, "Enter the start date.")
	}
	months, _ := c.parseInt(r.Term.TermMonths.Value)
	monthsOK := months > 0 && months <= maxTermMonths
	if !monthsOK {
		flag(termMonthsPath, fmt.Sprintf("Enter a duration from 1 to %d months.", maxTermMonths))
	}
	if !startOK || !monthsOK {
		return validations
	}

	req.TermStart = lo.ToPtr(c.midnight(start, req.Timezone))
	req.TermEnd = types.AddMonthsClamped(*req.TermStart, months)

	lastDay := types.AddMonthsClamped(start, months).AddDate(0, 0, -1)
	stated, ok := c.parseDate(r.Term.EndDate.Value)
	if ok && !stated.Equal(lastDay) && !lo.Contains(settled, termMonthsPath) {
		validations = append(validations, dto.ContractValidation{Stage: types.ContractReviewStepOverview, Type: types.ContractValidationNeedsReview, Path: termMonthsPath,
			Message: fmt.Sprintf("The contract states an end date of %s, but its duration ends on %s. Confirm the duration, or change it.",
				stated.Format(messageDateLayout), lastDay.Format(messageDateLayout))})
	}
	return validations
}

// midnight is the start of a day in a timezone.
func (c *contractIngestService) midnight(day time.Time, timezone string) time.Time {
	return time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, types.LoadTimezone(timezone))
}

// isBillable reports whether creation bills the charge: a fixed one that is neither removed nor waived.
func (c *contractIngestService) isBillable(ch extraction.Charge) bool {
	fixed := ch.Kind == types.ContractChargeKindRecurringFixed || ch.Kind == types.ContractChargeKindOneTime
	return fixed && !ch.Removed && !ch.Waived
}

// monthsLabel is a number of months in words, e.g. "month", "3 months".
func (c *contractIngestService) monthsLabel(months int) string {
	if months == 1 {
		return "month"
	}
	return fmt.Sprintf("%d months", months)
}

// billsOnce reports whether a billable charge is billed one time: a one-time fee, or a recurring one priced for one time.
func (c *contractIngestService) billsOnce(ch extraction.Charge) bool {
	return ch.Kind == types.ContractChargeKindOneTime || ch.AmountPeriod.Value == contractagent.BillingPeriodOneTime
}

// draftProducts adds a charge for every billable product with its total over the term, and the products to create. It
// returns the names of the existing products, by ID.
func (c *contractIngestService) draftProducts(ctx context.Context, r *extraction.Result, doc *reviewDoc, req *dto.CompleteDraftRequest) (map[string]string, []dto.ContractValidation, error) {
	validations := []dto.ContractValidation{}
	flag := func(path, message string, args ...any) {
		validations = append(validations, dto.ContractValidation{Stage: types.ContractReviewStepProducts, Type: types.ContractValidationInvalid, Path: path, Message: fmt.Sprintf(message, args...)})
	}

	months, _ := c.parseInt(r.Term.TermMonths.Value)
	total, summable := decimal.Zero, months > 0
	paths := []string{}
	for i, ch := range r.Charges {
		if !c.isBillable(ch) {
			continue
		}
		path := c.catalog.chargePath(i)
		paths = append(paths, path)
		charge := dto.CreateContractChargeRequest{DisplayName: c.chargeLabel(i, ch)}

		switch choice := doc.Products[path]; choice.Choice {
		case types.ContractReviewChoiceExisting:
			charge.ProductID = choice.ProductID
		case types.ContractReviewChoiceNew:
			name := lo.CoalesceOrEmpty(strings.TrimSpace(choice.Name), strings.TrimSpace(ch.Name.Value))
			charge.ProductLookupKey = strings.ReplaceAll(c.catalog.normalize(name), " ", "_")
			req.Products = append(req.Products, dto.CreateProductRequest{Name: name, LookupKey: charge.ProductLookupKey})
			if charge.ProductLookupKey == "" {
				flag(path+"."+nameField, "Enter a name for the new product.")
			}
		default:
			flag(path, "Choose a product for “%s”.", charge.DisplayName)
		}

		value, err := decimal.NewFromString(c.chargeValue(ch, months, req.Currency))
		if err != nil {
			flag(path+"."+amountField, "Enter a price for “%s”.", charge.DisplayName)
		} else if !value.IsPositive() {
			flag(path+"."+amountField, "The price of “%s” is 0. Enter a price, or remove the product.", charge.DisplayName)
		}
		regular := c.billsOnce(ch) || types.MonthsPerPeriod(types.BillingPeriod(ch.AmountPeriod.Value)) > 0
		if !regular {
			flag(path+"."+amountPeriodField, "Choose what the price of “%s” covers: a month, a quarter, half a year, a year or one time.", charge.DisplayName)
		}
		summable = summable && value.IsPositive() && regular
		total = total.Add(value)
		charge.TotalAmount = value
		req.Charges = append(req.Charges, charge)
	}

	if len(req.Charges) == 0 {
		flag(chargesPath, "There is nothing to bill. Add a product with a price.")
		return nil, validations, nil
	}
	want, err := decimal.NewFromString(r.ContractValue.Value)
	if err == nil && summable && !total.Equal(want) {
		flag(contractValuePath, "The products come to %s over the term, not the contract value of %s.",
			types.FormatMoneyShort(total, req.Currency), types.FormatMoneyShort(want, req.Currency))
	}

	productNames, catalogValidations, err := c.checkDraftCatalog(ctx, paths, req)
	return productNames, append(validations, catalogValidations...), err
}

// draftInvoicing sets the payment terms and how each charge is billed. A frequency the contract doesn't state is the
// price period, once confirmed.
func (c *contractIngestService) draftInvoicing(r *extraction.Result, doc *reviewDoc, req *dto.CompleteDraftRequest) []dto.ContractValidation {
	validations := []dto.ContractValidation{}
	flag := func(kind types.ContractValidationType, path, message string, args ...any) {
		validations = append(validations, dto.ContractValidation{Stage: types.ContractReviewStepInvoicing, Type: kind, Path: path, Message: fmt.Sprintf(message, args...)})
	}

	terms := types.PaymentTerms(strings.ToUpper(strings.TrimSpace(r.Billing.PaymentTerms.Value)))
	req.PaymentTermsType, req.PaymentTermsDays = terms.Parts()
	if req.PaymentTermsType == nil {
		flag(types.ContractValidationInvalid, paymentTermsPath, "Set payment terms: 1 to 365 days, due on receipt, end of month or end of next month.")
	}

	billed := -1
	for i, ch := range r.Charges {
		if !c.isBillable(ch) {
			continue
		}
		billed++
		charge := &req.Charges[billed]
		if c.billsOnce(ch) {
			charge.BillingTerms = []dto.BillingTermInput{{Kind: types.BillingTermKindOnce, ValueType: types.BillingTermValueFixed, Value: lo.ToPtr(charge.TotalAmount)}}
			continue
		}

		path := c.catalog.chargePath(i) + "." + billingPeriodField
		period := types.BillingPeriod(ch.BillingPeriod.Value)
		_, edited := doc.Values[path]
		assumed := period == "" && !edited
		if assumed {
			period = types.BillingPeriod(ch.AmountPeriod.Value)
		}
		every := types.MonthsPerPeriod(period)
		if every == 0 {
			flag(types.ContractValidationInvalid, path, "Choose how often “%s” is invoiced: every month, quarter, half year or year.", charge.DisplayName)
			continue
		}

		cadence := types.InvoiceCadenceAdvance
		if ch.BillingTiming.Value == contractagent.BillingTimingArrears {
			cadence = types.InvoiceCadenceArrear
		}
		charge.BillingPeriod, charge.BillingPeriodCount = period, 1
		charge.BillingTerms = []dto.BillingTermInput{{Kind: types.BillingTermKindRecurring, ValueType: types.BillingTermValueRemainder, InvoiceCadence: &cadence}}

		if req.TermStart != nil && charge.TotalAmount.IsPositive() {
			if _, err := chargeLineItems(req, billed, *charge, ""); err != nil {
				flag(types.ContractValidationInvalid, path, "“%s” is invoiced every %s, which does not divide the %s-month term.",
					charge.DisplayName, c.monthsLabel(every), strings.TrimSpace(r.Term.TermMonths.Value))
				continue
			}
		}
		if assumed && !lo.Contains(doc.Confirmed, path) {
			flag(types.ContractValidationNeedsReview, path, "The contract doesn't say how often “%s” is invoiced. Confirm every %s, as it is priced, or change it.",
				charge.DisplayName, c.monthsLabel(every))
		}
	}
	return validations
}

// draftRevenue adds a performance obligation for every charge from its revenue line. The review holds the last day of
// service and the request takes the day after.
func (c *contractIngestService) draftRevenue(r *extraction.Result, doc *reviewDoc, productNames map[string]string, req *dto.CompleteDraftRequest) []dto.ContractValidation {
	validations := []dto.ContractValidation{}
	flag := func(path, message string, args ...any) {
		validations = append(validations, dto.ContractValidation{Stage: types.ContractReviewStepRevenue, Type: types.ContractValidationInvalid, Path: path, Message: fmt.Sprintf(message, args...)})
	}

	termStart, _ := c.parseDate(r.Term.EffectiveDate.Value)
	termEnd, termOK := c.parseDate(r.Derived.EndDate.Value)
	total, products, priced := decimal.Zero, decimal.Zero, true
	for i, line := range c.revenueLines(r, doc, c.chargePromises(r, nil, doc.Products, productNames)) {
		charge := req.Charges[i]
		value, err := decimal.NewFromString(line.Value)
		if err != nil {
			priced = false
			// An amount that follows a missing price is reported on Products.
			if doc.Revenue[line.Source].Kind != "" {
				flag(line.Source, "Enter the revenue amount of “%s”.", charge.DisplayName)
			}
		}
		if !value.Equal(value.Truncate(8)) {
			flag(line.Source, "The revenue amount of “%s” has more than 8 decimal places. Round it.", charge.DisplayName)
		}
		total = total.Add(value)
		products = products.Add(charge.TotalAmount)

		pob := dto.CreatePOBRequest{
			Name:              lo.CoalesceOrEmpty(line.Name, charge.DisplayName),
			ProductID:         charge.ProductID,
			ProductLookupKey:  charge.ProductLookupKey,
			RecognitionMethod: line.Recognition,
			AllocatedAmount:   value,
		}
		if termOK {
			first, last, ok := c.promisePeriod(line, termStart)
			switch {
			case !ok:
				flag(line.Source, "Set when “%s” is delivered.", charge.DisplayName)
			case last.Before(first):
				flag(line.Source, "The service of “%s” ends before it starts.", charge.DisplayName)
			case first.Before(termStart) || last.After(termEnd):
				flag(line.Source, "“%s” is delivered outside the contract term, %s to %s.", charge.DisplayName, termStart.Format(messageDateLayout), termEnd.Format(messageDateLayout))
			}
			if pob.RecognitionMethod == types.RecognitionMethodStraightLine {
				last = last.AddDate(0, 0, 1)
			}
			pob.ServiceStart, pob.ServiceEnd = c.midnight(first, req.Timezone), c.midnight(last, req.Timezone)
		}
		req.PerformanceObligations = append(req.PerformanceObligations, pob)
	}

	// Lines that only repeat what the products come to are reported on Products.
	want, err := decimal.NewFromString(r.ContractValue.Value)
	if err == nil && priced && !total.Equal(want) && !total.Equal(products) {
		flag(contractValuePath, "Revenue comes to %s, not the contract value of %s.",
			types.FormatMoneyShort(total, req.Currency), types.FormatMoneyShort(want, req.Currency))
	}
	return validations
}

// chargeLabel is what messages and invoices call a charge.
func (c *contractIngestService) chargeLabel(index int, ch extraction.Charge) string {
	return lo.CoalesceOrEmpty(strings.TrimSpace(ch.Name.Value), fmt.Sprintf("Product %d", index+1))
}

// checkDraftCatalog checks the request's products against the catalog and each other, and returns the names of the
// existing ones by ID. paths holds each charge's path.
func (c *contractIngestService) checkDraftCatalog(ctx context.Context, paths []string, req *dto.CompleteDraftRequest) (map[string]string, []dto.ContractValidation, error) {
	chosen, newKeys, newNames := []string{}, []string{}, []string{}
	namesByKey := map[string]string{}
	for _, charge := range req.Charges {
		if charge.ProductID != "" {
			chosen = append(chosen, charge.ProductID)
		}
	}
	for _, product := range req.Products {
		if product.LookupKey == "" {
			continue
		}
		newKeys = append(newKeys, product.LookupKey)
		newNames = append(newNames, product.Name)
		namesByKey[product.LookupKey] = product.Name
	}

	namesByID, takenKeys, takenNames := map[string]string{}, map[string]bool{}, map[string]bool{}
	filters := []*productRepo.Filter{}
	if len(chosen) > 0 {
		filters = append(filters, &productRepo.Filter{ProductIDs: chosen})
	}
	if len(newKeys) > 0 {
		byName := &types.FilterCondition{Field: lo.ToPtr("name"), Operator: lo.ToPtr(types.IN), DataType: lo.ToPtr(types.DataTypeArray), Value: &types.Value{Array: newNames}}
		filters = append(filters, &productRepo.Filter{LookupKeys: newKeys}, &productRepo.Filter{Filters: []*types.FilterCondition{byName}})
	}
	for _, filter := range filters {
		filter.QueryFilter = types.NewNoLimitPublishedQueryFilter()
		found, err := c.products.GetProducts(ctx, filter)
		if err != nil {
			return nil, nil, err
		}
		for _, product := range found.Items {
			namesByID[product.ID] = product.Name
			takenKeys[product.LookupKey], takenNames[product.Name] = true, true
		}
	}

	validations := []dto.ContractValidation{}
	flag := func(path, message string, args ...any) {
		validations = append(validations, dto.ContractValidation{Stage: types.ContractReviewStepProducts, Type: types.ContractValidationInvalid, Path: path, Message: fmt.Sprintf(message, args...)})
	}
	usedBy := map[string]string{}
	for i, charge := range req.Charges {
		product := charge.ProductID + charge.ProductLookupKey
		name := namesByKey[charge.ProductLookupKey]
		_, found := namesByID[charge.ProductID]
		switch {
		case product == "":
			continue
		case charge.ProductID != "" && !found:
			flag(paths[i], "The product chosen for “%s” no longer exists. Choose another one.", charge.DisplayName)
		case charge.ProductID == "" && (takenKeys[charge.ProductLookupKey] || takenNames[name]):
			flag(paths[i]+"."+nameField, "“%s” is already in the catalog. Choose the existing product, or enter another name.", name)
		case usedBy[product] != "":
			flag(paths[i], "“%s” uses the same product as another line, “%s”. Choose another product, or remove one of them.", charge.DisplayName, usedBy[product])
		}
		usedBy[product] = charge.DisplayName
	}
	return namesByID, validations, nil
}

// unsureValues asks to confirm each value Ferry is unsure of, unless the reviewer settled it or its path already has
// an entry in found.
func (c *contractIngestService) unsureValues(r *extraction.Result, doc *reviewDoc, settled []string, found []dto.ContractValidation) []dto.ContractValidation {
	newCustomer := doc.Customer != nil && doc.Customer.Choice == types.ContractReviewChoiceNew
	validations := []dto.ContractValidation{}
	c.eachTerm(r, func(path string, t *extraction.Term) {
		stage := c.stepFor(path)
		if stage == "" || lo.Contains(settled, path) || !c.needsCheck(*t, c.reviewThreshold) {
			return
		}
		if strings.HasPrefix(path, customerPrefix) && !newCustomer {
			return
		}
		listed := lo.SomeBy(found, func(v dto.ContractValidation) bool { return v.Stage == stage && v.Path == path })
		if listed {
			return
		}

		owner, field, _ := strings.Cut(path, ".")
		label := lo.CoalesceOrEmpty(termLabels[path], termLabels[field], strings.ReplaceAll(lo.CoalesceOrEmpty(field, owner), "_", " "))
		if i, ok := c.chargeIndex(owner, len(r.Charges)); ok {
			ch := r.Charges[i]
			// An unsure 0 decides whether the charge is waived at all.
			unsureWaiver := ch.Waived && !ch.Removed && field == amountField
			if !c.isBillable(ch) && !unsureWaiver {
				return
			}
			// Not asked: a frequency for a charge billed once, dates its revenue line doesn't use, or ones it changed.
			unusedDate := (field == deliveryDateField) != c.billsOnce(ch)
			if stage == types.ContractReviewStepInvoicing && c.billsOnce(ch) {
				return
			}
			if stage == types.ContractReviewStepRevenue && (unusedDate || doc.Revenue[owner].Recognition != "") {
				return
			}
			label += " of “" + c.chargeLabel(i, ch) + "”"
		}
		if date, ok := c.parseDate(t.Value); ok {
			label += ", " + date.Format(messageDateLayout)
		}
		validations = append(validations, dto.ContractValidation{Stage: stage, Type: types.ContractValidationNeedsReview, Path: path,
			Message: "Confirm the " + label + ", or change it."})
	})
	return validations
}
