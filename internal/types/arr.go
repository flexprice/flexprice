package types

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
)

// ARRLineType is what an arr_facts row's line_id points at.
type ARRLineType string

const (
	ARRLineTypeSubscriptionLineItem ARRLineType = "subscription_line_item"
	ARRLineTypeCommitment           ARRLineType = "commitment"
)

func (t ARRLineType) Validate() error {
	switch t {
	case ARRLineTypeSubscriptionLineItem, ARRLineTypeCommitment:
		return nil
	default:
		return ierr.NewErrorf("invalid arr line type %q", t).
			WithHint("arr line type must be one of: subscription_line_item, commitment").
			Mark(ierr.ErrValidation)
	}
}
