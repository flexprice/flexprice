package contract

import (
	"strconv"
	"strings"

	"github.com/flexprice/flexprice/internal/ee/agents/services/extraction"
	"github.com/flexprice/flexprice/internal/types"
)

// Paths of the terms the review names. A charge's term is its path and a field, e.g. "charges[0].amount".
const (
	contractTypePath      = "contract_type"
	contractValuePath     = "contract_value"
	currencyPath          = "billing.currency"
	paymentTermsPath      = "billing.payment_terms"
	signedDatePath        = "term.signed_date"
	effectiveDatePath     = "term.effective_date"
	termMonthsPath        = "term.term_months"
	customerPrefix        = "customer."
	legalNamePath         = customerPrefix + "legal_name"
	addressLine1Path      = customerPrefix + "address_line1"
	addressLine2Path      = customerPrefix + "address_line2"
	addressCityPath       = customerPrefix + "address_city"
	addressStatePath      = customerPrefix + "address_state"
	addressPostalCodePath = customerPrefix + "address_postal_code"
	addressCountryPath    = customerPrefix + "address_country"
	billingAddressPath    = customerPrefix + "billing_address"
	primaryContactPath    = customerPrefix + "primary_contact"
	billingEmailPath      = customerPrefix + "billing_email"

	nameField          = "name"
	amountField        = "amount"
	listAmountField    = "list_amount"
	amountPeriodField  = "amount_period"
	billingPeriodField = "billing_period"
	billingTimingField = "billing_timing"
	serviceStartField  = "service_start"
	serviceEndField    = "service_end"
	serviceMonthsField = "service_months"
	deliveryDateField  = "delivery_date"

	// customerMatchPath stands for the customer decision, and chargesPath for all charges.
	customerMatchPath = "customer_match"
	chargesPath       = "charges"
)

func (c *contractIngestService) needsCheck(t extraction.Term, threshold int) bool {
	if t.Derived || t.Page == 0 {
		return false
	}
	return len(t.Options) > 0 || (t.IsSet() && t.Confidence < threshold)
}

// stepFor maps a term's path to the review step it is confirmed on, or none when no step shows it.
func (c *contractIngestService) stepFor(path string) types.ContractReviewStep {
	switch path {
	case contractTypePath, contractNamePath, contractValuePath, currencyPath, signedDatePath, effectiveDatePath, termMonthsPath:
		return types.ContractReviewStepOverview
	case paymentTermsPath:
		return types.ContractReviewStepInvoicing
	case billingAddressPath, primaryContactPath:
		return ""
	}
	if strings.HasPrefix(path, customerPrefix) {
		return types.ContractReviewStepOverview
	}

	_, field, isCharge := strings.Cut(path, "].")
	if !isCharge || !strings.HasPrefix(path, "charges[") {
		return ""
	}
	switch field {
	case nameField, amountField, listAmountField, amountPeriodField:
		return types.ContractReviewStepProducts
	case billingPeriodField, billingTimingField:
		return types.ContractReviewStepInvoicing
	case serviceStartField, serviceEndField, serviceMonthsField, deliveryDateField:
		return types.ContractReviewStepRevenue
	}
	return ""
}

// oldStepFor is stepFor for the steps the portal saves today: overview, customer, charges, promises and terms.
// TODO(FLE-3155): remove once the portal saves the four new steps.
func (c *contractIngestService) oldStepFor(path string) types.ContractReviewStep {
	switch {
	case path == "term.notice_days", path == "term.renewal_price_change", path == "term.auto_renew",
		path == "term.renewal_term_months", path == "term.end_date", path == "billing.structure":
		return ""
	case strings.HasSuffix(path, "."+serviceStartField), strings.HasSuffix(path, "."+serviceEndField), strings.HasSuffix(path, "."+deliveryDateField),
		strings.HasSuffix(path, "."+serviceMonthsField), strings.HasSuffix(path, ".promise_name"):
		return ""
	case path == contractTypePath, path == contractNamePath, path == contractValuePath, path == currencyPath:
		return types.ContractReviewStepOverview
	case strings.HasPrefix(path, customerPrefix):
		return types.ContractReviewStepCustomer
	case strings.HasPrefix(path, "term."), strings.HasPrefix(path, "billing."):
		return types.ContractReviewStepTerms
	case strings.HasPrefix(path, "charges["), strings.HasPrefix(path, "commitments["),
		strings.HasPrefix(path, "credits["):
		return types.ContractReviewStepCharges
	default:
		return ""
	}
}

// eachTerm calls fn for every extracted term with its JSON path, e.g. "customer.legal_name" or "charges[0].billing_period".
func (c *contractIngestService) eachTerm(r *extraction.Result, fn func(path string, t *extraction.Term)) {
	fn(contractTypePath, &r.ContractType)
	fn(contractNamePath, &r.ContractName)
	fn(contractValuePath, &r.ContractValue)

	fn(legalNamePath, &r.Customer.LegalName)
	fn(addressLine1Path, &r.Customer.Line1)
	fn(addressLine2Path, &r.Customer.Line2)
	fn("customer.address_city", &r.Customer.City)
	fn("customer.address_state", &r.Customer.State)
	fn("customer.address_postal_code", &r.Customer.PostalCode)
	fn("customer.address_country", &r.Customer.Country)
	fn(billingAddressPath, &r.Customer.BillingAddress)
	fn(primaryContactPath, &r.Customer.PrimaryContact)
	fn(billingEmailPath, &r.Customer.BillingEmail)

	ct := &r.Term
	fn(signedDatePath, &ct.SignedDate)
	fn(effectiveDatePath, &ct.EffectiveDate)
	fn(termMonthsPath, &ct.TermMonths)
	fn("term.end_date", &ct.EndDate)
	fn("term.auto_renew", &ct.AutoRenew)
	fn("term.renewal_term_months", &ct.RenewalTermMonths)
	fn("term.notice_days", &ct.NoticeDays)
	fn("term.renewal_price_change", &ct.RenewalPriceChange)
	fn("term.cancellation", &ct.Cancellation)

	b := &r.Billing
	fn("billing.structure", &b.Structure)
	fn(currencyPath, &b.Currency)
	fn("billing.invoice_day", &b.InvoiceDay)
	fn(paymentTermsPath, &b.PaymentTerms)
	fn("billing.late_fee", &b.LateFee)
	fn("billing.tax", &b.Tax)

	for i := range r.Charges {
		ch, p := &r.Charges[i], c.catalog.chargePath(i)+"."
		fn(p+nameField, &ch.Name)
		fn(p+amountField, &ch.Amount)
		fn(p+listAmountField, &ch.ListAmount)
		fn(p+amountPeriodField, &ch.AmountPeriod)
		fn(p+billingPeriodField, &ch.BillingPeriod)
		fn(p+billingTimingField, &ch.BillingTiming)
		fn(p+"included_quantity", &ch.IncludedQuantity)
		fn(p+"unit", &ch.Unit)
		fn(p+"trigger", &ch.Trigger)
		fn(p+"revenue_recognition", &ch.RevenueRecognition)
		fn(p+serviceStartField, &ch.ServiceStart)
		fn(p+serviceEndField, &ch.ServiceEnd)
		fn(p+serviceMonthsField, &ch.ServiceMonths)
		fn(p+"promise_name", &ch.PromiseName)
		fn(p+deliveryDateField, &ch.DeliveryDate)
	}
	for i := range r.Commitments {
		cm, p := &r.Commitments[i], "commitments["+strconv.Itoa(i)+"]."
		fn(p+"amount", &cm.Amount)
		fn(p+"period", &cm.Period)
		fn(p+"covers", &cm.Covers)
		fn(p+"shortfall", &cm.Shortfall)
	}
	for i := range r.Credits {
		cr, p := &r.Credits[i], "credits["+strconv.Itoa(i)+"]."
		fn(p+"amount", &cr.Amount)
		fn(p+"kind", &cr.Kind)
		fn(p+"expiry", &cr.Expiry)
	}
}
