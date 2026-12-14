package types

import (
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/shopspring/decimal"
)

type MatchClassification string

const (
	MatchClassificationExactMatch         MatchClassification = "EXACT_MATCH"
	MatchClassificationPartialPayment     MatchClassification = "PARTIAL_PAYMENT"
	MatchClassificationMultipleInvoices   MatchClassification = "MULTIPLE_INVOICES"
	MatchClassificationOverpayment        MatchClassification = "OVERPAYMENT"
	MatchClassificationLikelyMatch        MatchClassification = "LIKELY_MATCH"
	MatchClassificationAmbiguousMatch     MatchClassification = "AMBIGUOUS_MATCH"
	MatchClassificationUnknownCustomer    MatchClassification = "UNKNOWN_CUSTOMER"
	MatchClassificationCustomerUnclear    MatchClassification = "CUSTOMER_UNCLEAR"
	MatchClassificationNoMatchingInvoice  MatchClassification = "NO_MATCHING_INVOICE"
	MatchClassificationDoublePayment      MatchClassification = "DOUBLE_PAYMENT"
	MatchClassificationCurrencyMismatch   MatchClassification = "CURRENCY_MISMATCH"
	MatchClassificationNotCustomerPayment MatchClassification = "NOT_CUSTOMER_PAYMENT"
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

// TransactionListInclude names optional parts of the transactions list.
type TransactionListInclude string

const TransactionListIncludeSummary TransactionListInclude = "summary"

func (i TransactionListInclude) Validate() error {
	return validateEnum("include", i, []TransactionListInclude{TransactionListIncludeSummary})
}

// TransactionFilter is GET /transactions: bank statement lines in any status.
type TransactionFilter struct {
	*QueryFilter
	View                 PaymentView            `form:"view" json:"view,omitempty"`
	ReconciliationStatus BankTransactionStatus  `form:"reconciliation_status" json:"reconciliation_status,omitempty" validate:"omitempty,oneof=PENDING CONFIRMED IGNORED"`
	CustomerID           string                 `form:"customer_id" json:"customer_id,omitempty" validate:"omitempty,max=50"`
	Currency             string                 `form:"currency" json:"currency,omitempty" validate:"omitempty,max=10"`
	Q                    string                 `form:"q" json:"q,omitempty" validate:"omitempty,max=200"`
	ReceivedFrom         *time.Time             `form:"received_from" json:"received_from,omitempty"`
	ReceivedTo           *time.Time             `form:"received_to" json:"received_to,omitempty"`
	FileSHA256           []string               `form:"file_sha256" json:"file_sha256,omitempty" validate:"omitempty,dive,max=64"`
	Classifications      []MatchClassification  `form:"classification" json:"classification,omitempty"`
	Include              TransactionListInclude `form:"include" json:"include,omitempty" validate:"omitempty,oneof=summary"`
	ProcessingFiles      []string               `form:"-" json:"-"`
	SearchCustomerIDs    []string               `form:"-" json:"-"`
	SearchInvoiceIDs     []string               `form:"-" json:"-"`
}

// SplitLists splits comma-separated classification and file_sha256 values, so both query encodings filter the same.
func (f *TransactionFilter) SplitLists() {
	values := make([]string, 0, len(f.Classifications))
	for _, c := range f.Classifications {
		values = append(values, string(c))
	}

	var classifications []MatchClassification
	for _, value := range splitComma(values) {
		classifications = append(classifications, MatchClassification(value))
	}
	f.Classifications = classifications
	f.FileSHA256 = splitComma(f.FileSHA256)
}

func splitComma(values []string) []string {
	var split []string
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			if part = strings.TrimSpace(part); part != "" {
				split = append(split, part)
			}
		}
	}
	return split
}

// WithoutCurrency is the filter with its currency dropped, for listing the currencies the other filters leave.
func (f *TransactionFilter) WithoutCurrency() *TransactionFilter {
	copied := *f
	copied.Currency = ""
	return &copied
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
