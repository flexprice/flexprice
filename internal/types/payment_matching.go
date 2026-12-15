package types

import (
	"regexp"
	"strings"
	"unicode"

	"github.com/shopspring/decimal"
)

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
)

// Validate accepts a known classification; empty means the line is not classified yet.
func (c MatchClassification) Validate() error {
	return validateEnum("classification", c, []MatchClassification{
		MatchClassificationExactMatch, MatchClassificationPartialPayment, MatchClassificationMultipleInvoices,
		MatchClassificationOverpayment, MatchClassificationLikelyMatch, MatchClassificationAmbiguousMatch,
		MatchClassificationUnknownCustomer, MatchClassificationCustomerUnclear, MatchClassificationNoMatchingInvoice,
		MatchClassificationDoublePayment, MatchClassificationCurrencyMismatch,
		MatchClassificationNotCustomerPayment,
	})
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

// SearchAmount is an amount typed into the transactions search. A whole number matches every amount with that whole
// part (50685 finds 50685.60); one written with decimals matches exactly.
type SearchAmount struct {
	From decimal.Decimal
	// To is the exclusive upper bound for a whole number; nil for an exact amount.
	To *decimal.Decimal
}

// ParseSearchAmount reads q as an amount written with a currency symbol or code, spaces and grouping commas (western
// or Indian): "₹50,685.60", "50,00,000", "INR 1 200".
func ParseSearchAmount(search string) (SearchAmount, bool) {
	// Only a known currency code is dropped: "INV001" is a reference, not 001 in some currency.
	cleaned := searchCurrencyCode.ReplaceAllStringFunc(strings.TrimSpace(search), func(code string) string {
		if _, known := CURRENCY_CONFIG[strings.ToLower(strings.TrimSpace(code))]; known {
			return ""
		}
		return code
	})
	cleaned = strings.Map(func(r rune) rune {
		if r == ',' || unicode.IsSpace(r) || unicode.Is(unicode.Sc, r) {
			return -1
		}
		return r
	}, cleaned)
	// Digits and one dot only: the decimal parser also reads exponents such as 1e-2.
	if cleaned == "" || strings.ContainsFunc(cleaned, func(r rune) bool { return r != '.' && !unicode.IsDigit(r) }) {
		return SearchAmount{}, false
	}
	amount, err := decimal.NewFromString(cleaned)
	if err != nil {
		return SearchAmount{}, false
	}
	if strings.Contains(cleaned, ".") {
		return SearchAmount{From: amount}, true
	}
	to := amount.Add(decimal.NewFromInt(1))
	return SearchAmount{From: amount, To: &to}, true
}

// Matches reports an amount the search finds.
func (a SearchAmount) Matches(amount decimal.Decimal) bool {
	if a.To == nil {
		return amount.Equal(a.From)
	}
	return amount.GreaterThanOrEqual(a.From) && amount.LessThan(*a.To)
}

// searchCurrencyCode is a three-letter currency code written before or after an amount.
var searchCurrencyCode = regexp.MustCompile(`(?i)^[a-z]{3}\s*|\s*[a-z]{3}$`)
