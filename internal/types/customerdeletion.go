package types

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/samber/lo"
)

type CustomerDeletionState string

const (
	CustomerDeletionStatePendingSuppression CustomerDeletionState = "pending_suppression"
	CustomerDeletionStateSuppressed         CustomerDeletionState = "suppressed"
	CustomerDeletionStateRedacting          CustomerDeletionState = "redacting"
	CustomerDeletionStateCompleted          CustomerDeletionState = "completed"
	CustomerDeletionStateFailed             CustomerDeletionState = "failed"
	CustomerDeletionStateCancelled          CustomerDeletionState = "cancelled"
)

func (s CustomerDeletionState) String() string {
	return string(s)
}

func (s CustomerDeletionState) Validate() error {
	allowed := []CustomerDeletionState{
		CustomerDeletionStatePendingSuppression,
		CustomerDeletionStateSuppressed,
		CustomerDeletionStateRedacting,
		CustomerDeletionStateCompleted,
		CustomerDeletionStateFailed,
		CustomerDeletionStateCancelled,
	}

	if !lo.Contains(allowed, s) {
		return ierr.NewError("invalid customer deletion state").
			WithHint("Please provide a valid customer deletion state").
			WithReportableDetails(map[string]any{
				"allowed": allowed,
			}).
			Mark(ierr.ErrValidation)
	}

	return nil
}

type CustomerDeletionRequestedVia string

const (
	CustomerDeletionRequestedViaAPI     CustomerDeletionRequestedVia = "api"
	CustomerDeletionRequestedViaWritten CustomerDeletionRequestedVia = "written"
)

func (v CustomerDeletionRequestedVia) String() string {
	return string(v)
}

func (v CustomerDeletionRequestedVia) Validate() error {
	allowed := []CustomerDeletionRequestedVia{
		CustomerDeletionRequestedViaAPI,
		CustomerDeletionRequestedViaWritten,
	}

	if !lo.Contains(allowed, v) {
		return ierr.NewError("invalid customer deletion request channel").
			WithHint("Please provide a valid customer deletion request channel").
			WithReportableDetails(map[string]any{
				"allowed": allowed,
			}).
			Mark(ierr.ErrValidation)
	}

	return nil
}

type CustomerDeletionDisposition string

const (
	CustomerDeletionDispositionPending  CustomerDeletionDisposition = "pending"
	CustomerDeletionDispositionPurged   CustomerDeletionDisposition = "purged"
	CustomerDeletionDispositionRedacted CustomerDeletionDisposition = "redacted"
	CustomerDeletionDispositionRetained CustomerDeletionDisposition = "retained"
)

func (d CustomerDeletionDisposition) String() string {
	return string(d)
}

func (d CustomerDeletionDisposition) Validate() error {
	allowed := []CustomerDeletionDisposition{
		CustomerDeletionDispositionPending,
		CustomerDeletionDispositionPurged,
		CustomerDeletionDispositionRedacted,
		CustomerDeletionDispositionRetained,
	}

	if !lo.Contains(allowed, d) {
		return ierr.NewError("invalid customer deletion disposition").
			WithHint("Please provide a valid customer deletion disposition").
			WithReportableDetails(map[string]any{
				"allowed": allowed,
			}).
			Mark(ierr.ErrValidation)
	}

	return nil
}

type CustomerDeletionCategoryType string

const (
	CustomerDeletionCategoryCustomerPG CustomerDeletionCategoryType = "customer_pg"
)

func (c CustomerDeletionCategoryType) String() string {
	return string(c)
}

func (c CustomerDeletionCategoryType) Validate() error {
	allowed := []CustomerDeletionCategoryType{
		CustomerDeletionCategoryCustomerPG,
	}

	if !lo.Contains(allowed, c) {
		return ierr.NewError("invalid customer deletion category").
			WithHint("Please provide a valid customer deletion category").
			WithReportableDetails(map[string]any{
				"allowed": allowed,
			}).
			Mark(ierr.ErrValidation)
	}

	return nil
}
