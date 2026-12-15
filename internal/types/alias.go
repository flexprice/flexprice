package types

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
)

type AliasEntityType string

const (
	AliasEntityTypeCustomer AliasEntityType = "CUSTOMER"
)

func (t AliasEntityType) Validate() error {
	if t == "" {
		return ierr.NewError("alias entity type is required").WithHint("entity_type is CUSTOMER").Mark(ierr.ErrValidation)
	}
	return validateEnum("entity_type", t, []AliasEntityType{AliasEntityTypeCustomer})
}

type AliasSource string

const (
	AliasSourceBankTransaction AliasSource = "BANK_TRANSACTION"
)

func (s AliasSource) Validate() error {
	if s == "" {
		return ierr.NewError("alias source type is required").WithHint("source_type is BANK_TRANSACTION").Mark(ierr.ErrValidation)
	}
	return validateEnum("source_type", s, []AliasSource{AliasSourceBankTransaction})
}

// AliasFilter lists active aliases, optionally for one entity.
type AliasFilter struct {
	*QueryFilter
	EntityID string `form:"entity_id" json:"entity_id,omitempty"`
}

func NewDefaultAliasFilter() *AliasFilter {
	return &AliasFilter{QueryFilter: NewDefaultQueryFilter()}
}
