package types

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
)

type SuggestionType string

const (
	SuggestionTypeCustomer SuggestionType = "customer"
	SuggestionTypeInvoice  SuggestionType = "invoice"
	// SuggestionTypeReplyTriage reads a customer's reply in a dunning thread; it is stored in the suggestions table.
	SuggestionTypeReplyTriage SuggestionType = "reply_triage"
)

func (t SuggestionType) Validate() error {
	if t == "" {
		return ierr.NewError("suggestion type is required").WithHint("Suggestion type is customer, invoice or reply_triage").Mark(ierr.ErrValidation)
	}
	return validateEnum("suggestion_type", t, []SuggestionType{SuggestionTypeCustomer, SuggestionTypeInvoice, SuggestionTypeReplyTriage})
}

type SuggestionSource string

const (
	SuggestionSourceAI    SuggestionSource = "ai"
	SuggestionSourceRules SuggestionSource = "rules"
)

func (s SuggestionSource) Validate() error {
	if s == "" {
		return ierr.NewError("suggestion source is required").WithHint("Suggestion source is ai or rules").Mark(ierr.ErrValidation)
	}
	return validateEnum("suggestion_source", s, []SuggestionSource{SuggestionSourceAI, SuggestionSourceRules})
}

// SuggestionSubject is where the details to match come from.
type SuggestionSubject string

const (
	SuggestionSubjectContract    SuggestionSubject = "contract"
	SuggestionSubjectBankPayment SuggestionSubject = "bank_payment"
)

func (s SuggestionSubject) Validate() error {
	if s == "" {
		return ierr.NewError("suggestion subject is required").WithHint("Subject is contract or bank_payment").Mark(ierr.ErrValidation)
	}
	return validateEnum("subject", s, []SuggestionSubject{SuggestionSubjectContract, SuggestionSubjectBankPayment})
}
