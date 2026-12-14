package types

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
)

type AliasEntityType string

const (
	AliasEntityTypeCustomer AliasEntityType = "customer"
)

func (t AliasEntityType) Validate() error {
	if t == "" {
		return ierr.NewError("alias entity type is required").WithHint("entity_type is customer").Mark(ierr.ErrValidation)
	}
	return validateEnum("entity_type", t, []AliasEntityType{AliasEntityTypeCustomer})
}

type AliasSource string

const (
	AliasSourceBankTransaction AliasSource = "bank_transaction"
)

func (s AliasSource) Validate() error {
	if s == "" {
		return ierr.NewError("alias source type is required").WithHint("source_type is bank_transaction").Mark(ierr.ErrValidation)
	}
	return validateEnum("source_type", s, []AliasSource{AliasSourceBankTransaction})
}
