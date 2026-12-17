package types

type MatchClassification string

const (
	MatchClassificationExactMatch         MatchClassification = "exact_match"
	MatchClassificationPartialPayment     MatchClassification = "partial_payment"
	MatchClassificationMultipleInvoices   MatchClassification = "multiple_invoices"
	MatchClassificationOverpayment        MatchClassification = "overpayment"
	MatchClassificationLikelyMatch        MatchClassification = "likely_match"
	MatchClassificationAmbiguousMatch     MatchClassification = "ambiguous_match"
	MatchClassificationUnknownCustomer    MatchClassification = "unknown_customer"
	MatchClassificationCustomerUnclear    MatchClassification = "customer_unclear"
	MatchClassificationNoMatchingInvoice  MatchClassification = "no_matching_invoice"
	MatchClassificationDoublePayment      MatchClassification = "double_payment"
	MatchClassificationCurrencyMismatch   MatchClassification = "currency_mismatch"
	MatchClassificationNotCustomerPayment MatchClassification = "not_customer_payment"
	MatchClassificationSuggestionFailed   MatchClassification = "suggestion_failed"
)

// Validate accepts a known classification; empty means the line is not classified yet.
func (c MatchClassification) Validate() error {
	return validateEnum("classification", c, []MatchClassification{
		MatchClassificationExactMatch, MatchClassificationPartialPayment, MatchClassificationMultipleInvoices,
		MatchClassificationOverpayment, MatchClassificationLikelyMatch, MatchClassificationAmbiguousMatch,
		MatchClassificationUnknownCustomer, MatchClassificationCustomerUnclear, MatchClassificationNoMatchingInvoice,
		MatchClassificationDoublePayment, MatchClassificationCurrencyMismatch,
		MatchClassificationNotCustomerPayment, MatchClassificationSuggestionFailed,
	})
}

// IsInvoiceRematchable reports whether a line with this classification already has a picked customer and can have its
// invoice split recomputed without re-running customer matching.
func (c MatchClassification) IsInvoiceRematchable() bool {
	switch c {
	case MatchClassificationExactMatch,
		MatchClassificationPartialPayment,
		MatchClassificationMultipleInvoices,
		MatchClassificationOverpayment,
		MatchClassificationLikelyMatch,
		MatchClassificationAmbiguousMatch,
		MatchClassificationNoMatchingInvoice,
		MatchClassificationDoublePayment,
		MatchClassificationCurrencyMismatch:
		return true
	default:
		return false
	}
}

type PaymentView string

const (
	PaymentViewAll         PaymentView = "all"
	PaymentViewNeedsReview PaymentView = "needs_review"
	PaymentViewMatched     PaymentView = "matched"
	PaymentViewExcluded    PaymentView = "excluded"
)

// Validate accepts a known view; empty means all.
func (v PaymentView) Validate() error {
	return validateEnum("view", v, []PaymentView{PaymentViewAll, PaymentViewNeedsReview, PaymentViewMatched, PaymentViewExcluded})
}
