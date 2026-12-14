package types

import ierr "github.com/flexprice/flexprice/internal/errors"

type SuggestionType string

const SuggestionTypeCustomer SuggestionType = "CUSTOMER"

func (t SuggestionType) Validate() error {
	if t == "" {
		return ierr.NewError("suggestion type is required").WithHint("Suggestion type is CUSTOMER").Mark(ierr.ErrValidation)
	}
	return validateEnum("suggestion_type", t, []SuggestionType{SuggestionTypeCustomer})
}

type SuggestionSource string

const (
	SuggestionSourceAI    SuggestionSource = "AI"
	SuggestionSourceRules SuggestionSource = "RULES"
)

func (s SuggestionSource) Validate() error {
	if s == "" {
		return ierr.NewError("suggestion source is required").WithHint("Suggestion source is AI or RULES").Mark(ierr.ErrValidation)
	}
	return validateEnum("suggestion_source", s, []SuggestionSource{SuggestionSourceAI, SuggestionSourceRules})
}

// SuggestionSubject is where the details to match come from.
type SuggestionSubject string

const (
	SuggestionSubjectContract    SuggestionSubject = "CONTRACT"
	SuggestionSubjectBankPayment SuggestionSubject = "BANK_PAYMENT"
)

func (s SuggestionSubject) Validate() error {
	if s == "" {
		return ierr.NewError("suggestion subject is required").WithHint("Subject is CONTRACT or BANK_PAYMENT").Mark(ierr.ErrValidation)
	}
	return validateEnum("subject", s, []SuggestionSubject{SuggestionSubjectContract, SuggestionSubjectBankPayment})
}
