package contract

import (
	"strconv"
	"strings"

	"github.com/flexprice/flexprice/internal/ee/agents/services/extraction"
)

const (
	stepOverview = "overview"
	stepCustomer = "customer"
	stepCharges  = "charges"
	stepPromises = "promises"
	stepTerms    = "terms"
)

// customerMatchPath stands for the customer decision when counting what is left to check.
const customerMatchPath = "customer_match"

func (c *contractIngestService) needsCheck(t extraction.Term, threshold int) bool {
	if t.Derived || t.Page == 0 {
		return false
	}
	return len(t.Options) > 0 || (t.IsSet() && t.Confidence < threshold)
}

// countToCheck counts the terms still to check per step. settled reports a path the reviewer has
// already settled; it may be nil.
func (c *contractIngestService) countToCheck(r *extraction.Result, threshold int, settled func(path string) bool) *extraction.ToCheck {
	if settled == nil {
		settled = func(string) bool { return false }
	}
	tc := &extraction.ToCheck{}
	c.eachTerm(r, func(path string, t *extraction.Term) {
		// billing_address is the address parts joined, and each part is counted itself.
		if path == "customer.billing_address" || settled(path) || !c.needsCheck(*t, threshold) {
			return
		}
		switch c.stepFor(path) {
		case stepOverview:
			tc.Overview++
		case stepCustomer:
			tc.Customer++
		case stepCharges:
			tc.Charges++
		case stepTerms:
			tc.Terms++
		default:
			return
		}
		tc.Total++
	})
	if r.CustomerMatch != nil && r.CustomerMatch.Status == CustomerMatchPossible && !settled(customerMatchPath) {
		tc.Customer++
		tc.Total++
	}
	return tc
}

// stepFor maps a term's JSON path to the review step it is confirmed on. A charge's promise name and
// service dates map to none: they seed the promises, which are reviewed as a whole. Terms no step shows yet
// (notice, renewal, billing structure) map to none too, and so does the end date, which follows the term length.
func (c *contractIngestService) stepFor(path string) string {
	switch {
	case path == "term.notice_days", path == "term.renewal_price_change", path == "term.auto_renew",
		path == "term.renewal_term_months", path == "term.end_date", path == "billing.structure":
		return ""
	case strings.HasSuffix(path, ".service_start"), strings.HasSuffix(path, ".service_end"), strings.HasSuffix(path, ".delivery_date"),
		strings.HasSuffix(path, ".service_months"), strings.HasSuffix(path, ".promise_name"):
		return ""
	case path == "contract_type", path == "contract_name", path == "contract_value", path == "billing.currency":
		return stepOverview
	case strings.HasPrefix(path, "customer."):
		return stepCustomer
	case strings.HasPrefix(path, "term."), strings.HasPrefix(path, "billing."):
		return stepTerms
	case strings.HasPrefix(path, "charges["), strings.HasPrefix(path, "commitments["),
		strings.HasPrefix(path, "credits["):
		return stepCharges
	default:
		return ""
	}
}

// eachTerm calls fn for every extracted term with its JSON path, e.g. "customer.legal_name" or "charges[0].billing_period".
func (c *contractIngestService) eachTerm(r *extraction.Result, fn func(path string, t *extraction.Term)) {
	fn("contract_type", &r.ContractType)
	fn("contract_name", &r.ContractName)
	fn("contract_value", &r.ContractValue)

	fn("customer.legal_name", &r.Customer.LegalName)
	fn("customer.address_line1", &r.Customer.Line1)
	fn("customer.address_line2", &r.Customer.Line2)
	fn("customer.address_city", &r.Customer.City)
	fn("customer.address_state", &r.Customer.State)
	fn("customer.address_postal_code", &r.Customer.PostalCode)
	fn("customer.address_country", &r.Customer.Country)
	fn("customer.billing_address", &r.Customer.BillingAddress)
	fn("customer.primary_contact", &r.Customer.PrimaryContact)
	fn("customer.billing_email", &r.Customer.BillingEmail)

	ct := &r.Term
	fn("term.signed_date", &ct.SignedDate)
	fn("term.effective_date", &ct.EffectiveDate)
	fn("term.term_months", &ct.TermMonths)
	fn("term.end_date", &ct.EndDate)
	fn("term.auto_renew", &ct.AutoRenew)
	fn("term.renewal_term_months", &ct.RenewalTermMonths)
	fn("term.notice_days", &ct.NoticeDays)
	fn("term.renewal_price_change", &ct.RenewalPriceChange)
	fn("term.cancellation", &ct.Cancellation)

	b := &r.Billing
	fn("billing.structure", &b.Structure)
	fn("billing.currency", &b.Currency)
	fn("billing.invoice_day", &b.InvoiceDay)
	fn("billing.payment_terms", &b.PaymentTerms)
	fn("billing.late_fee", &b.LateFee)
	fn("billing.tax", &b.Tax)

	for i := range r.Charges {
		ch, p := &r.Charges[i], "charges["+strconv.Itoa(i)+"]."
		fn(p+"name", &ch.Name)
		fn(p+"amount", &ch.Amount)
		fn(p+"list_amount", &ch.ListAmount)
		fn(p+"amount_period", &ch.AmountPeriod)
		fn(p+"billing_period", &ch.BillingPeriod)
		fn(p+"billing_timing", &ch.BillingTiming)
		fn(p+"included_quantity", &ch.IncludedQuantity)
		fn(p+"unit", &ch.Unit)
		fn(p+"trigger", &ch.Trigger)
		fn(p+"revenue_recognition", &ch.RevenueRecognition)
		fn(p+"service_start", &ch.ServiceStart)
		fn(p+"service_end", &ch.ServiceEnd)
		fn(p+"service_months", &ch.ServiceMonths)
		fn(p+"promise_name", &ch.PromiseName)
		fn(p+"delivery_date", &ch.DeliveryDate)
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
