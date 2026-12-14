package types

import (
	"errors"
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/samber/lo"
)

type EventDeletionStatus string

const (
	EventDeletionStatusDeleting  EventDeletionStatus = "DELETING"
	EventDeletionStatusCompleted EventDeletionStatus = "COMPLETED"
	EventDeletionStatusFailed    EventDeletionStatus = "FAILED"
)

func (s EventDeletionStatus) String() string { return string(s) }

func (s EventDeletionStatus) Validate() error {
	allowed := []EventDeletionStatus{
		EventDeletionStatusDeleting,
		EventDeletionStatusCompleted,
		EventDeletionStatusFailed,
	}
	if !lo.Contains(allowed, s) {
		return ierr.NewError("invalid event deletion status").
			WithHint("Deletion status must be one of: DELETING, COMPLETED, FAILED").
			WithReportableDetails(map[string]interface{}{"deletion_status": s}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

type EventDeletionStep string

const (
	EventDeletionStepWaiting            EventDeletionStep = "WAITING"
	EventDeletionStepRecording          EventDeletionStep = "RECORDING"
	EventDeletionStepDeletingMeterUsage EventDeletionStep = "DELETING_METER_USAGE"
	EventDeletionStepDeletingEvents     EventDeletionStep = "DELETING_EVENTS"
	EventDeletionStepVerifying          EventDeletionStep = "VERIFYING"
	EventDeletionStepRecomputing        EventDeletionStep = "RECOMPUTING"
	EventDeletionStepCompleting         EventDeletionStep = "COMPLETING"
	EventDeletionStepRechecking         EventDeletionStep = "RECHECKING"
	EventDeletionStepDone               EventDeletionStep = "DONE"
)

func (s EventDeletionStep) String() string { return string(s) }

// Recorded reports whether the manifest has been stored.
func (s EventDeletionStep) Recorded() bool {
	switch s {
	case EventDeletionStepDeletingMeterUsage,
		EventDeletionStepDeletingEvents,
		EventDeletionStepVerifying,
		EventDeletionStepRecomputing,
		EventDeletionStepCompleting,
		EventDeletionStepRechecking,
		EventDeletionStepDone:
		return true
	}
	return false
}

// Deleted reports whether both table deletes have been submitted.
func (s EventDeletionStep) Deleted() bool {
	switch s {
	case EventDeletionStepVerifying,
		EventDeletionStepRecomputing,
		EventDeletionStepCompleting,
		EventDeletionStepRechecking,
		EventDeletionStepDone:
		return true
	}
	return false
}

// Verified reports whether verification has passed.
func (s EventDeletionStep) Verified() bool {
	switch s {
	case EventDeletionStepRecomputing,
		EventDeletionStepCompleting,
		EventDeletionStepRechecking,
		EventDeletionStepDone:
		return true
	}
	return false
}

// EventDeletionRecheck is the post-completion survivor check.
type EventDeletionRecheck struct {
	CheckedAt  time.Time `json:"checked_at"`
	Survivors  uint64    `json:"survivors"`
	Reingested uint64    `json:"reingested"`
}

type EventDeletionScope struct {
	ExternalCustomerIDs []string `json:"external_customer_ids,omitempty"`
	FeatureIDs          []string `json:"feature_ids,omitempty"`
	EventIDs            []string `json:"event_ids,omitempty"`
}

type EventDeletionFailureReason string

const (
	EventDeletionReasonMarketplaceCustomer    EventDeletionFailureReason = "MARKETPLACE_CUSTOMER"
	EventDeletionReasonFinalizedInvoiceExists EventDeletionFailureReason = "FINALIZED_INVOICE_EXISTS"
	EventDeletionReasonMultipleMetersPerEvent EventDeletionFailureReason = "MULTIPLE_METERS_PER_EVENT"
	EventDeletionReasonTooManyEvents          EventDeletionFailureReason = "TOO_MANY_EVENTS"
	EventDeletionReasonDeletionInProgress     EventDeletionFailureReason = "DELETION_IN_PROGRESS"
	EventDeletionReasonManuallyEditedDraft    EventDeletionFailureReason = "MANUALLY_EDITED_DRAFT"
	EventDeletionReasonAbandoned              EventDeletionFailureReason = "ABANDONED"
)

func (r EventDeletionFailureReason) String() string { return string(r) }

var ErrEventDeletionInProgress = errors.New("event belongs to an event deletion in progress")

// Failure already recorded on rows.
var ErrEventDeletionFailureNoted = errors.New("event deletion failure already noted")

// Failure the activity must retry.
var ErrEventDeletionRetryable = errors.New("event deletion step failed, retryable")

type EventDeletionRequestFilter struct {
	*QueryFilter

	ExternalCustomerIDs []string            `json:"external_customer_ids,omitempty" form:"external_customer_ids" validate:"omitempty"`
	DeletionStatus      EventDeletionStatus `json:"deletion_status,omitempty" form:"deletion_status" validate:"omitempty"`

	PeriodStartLT *time.Time `json:"period_start_lt,omitempty" form:"period_start_lt" validate:"omitempty"`
	PeriodEndGT   *time.Time `json:"period_end_gt,omitempty" form:"period_end_gt" validate:"omitempty"`

	StartedAtLT   *time.Time `json:"started_at_lt,omitempty" form:"started_at_lt" validate:"omitempty"`
	CompletedAtLT *time.Time `json:"completed_at_lt,omitempty" form:"completed_at_lt" validate:"omitempty"`

	HasLastError *bool `json:"has_last_error,omitempty" form:"has_last_error" validate:"omitempty"`
	Rechecked    *bool `json:"rechecked,omitempty" form:"rechecked" validate:"omitempty"`

	// Request-level filters used by ListRequests.
	ExternalCustomerID string     `json:"external_customer_id,omitempty" form:"external_customer_id" validate:"omitempty"`
	FeatureIDs         []string   `json:"feature_ids,omitempty" form:"feature_ids" validate:"omitempty,max=100"`
	StartTime          *time.Time `json:"start_time,omitempty" form:"start_time" validate:"omitempty"`
	EndTime            *time.Time `json:"end_time,omitempty" form:"end_time" validate:"omitempty"`
}

func NewNoLimitEventDeletionRequestFilter() *EventDeletionRequestFilter {
	return &EventDeletionRequestFilter{
		QueryFilter: NewNoLimitQueryFilter(),
	}
}

func (f *EventDeletionRequestFilter) Validate() error {
	if f.QueryFilter != nil {
		if err := f.QueryFilter.Validate(); err != nil {
			return err
		}
	}

	if f.DeletionStatus != "" {
		if err := f.DeletionStatus.Validate(); err != nil {
			return err
		}
	}

	if len(f.FeatureIDs) > 100 {
		return ierr.NewError("too many feature ids").
			WithHint("feature_ids accepts at most 100 values").
			Mark(ierr.ErrValidation)
	}

	if f.StartTime != nil && f.EndTime != nil && !f.EndTime.After(*f.StartTime) {
		return ierr.NewError("invalid time range").
			WithHint("end_time must be after start_time").
			Mark(ierr.ErrValidation)
	}

	return nil
}

// GetLimit implements BaseFilter interface
func (f *EventDeletionRequestFilter) GetLimit() int {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetLimit()
	}
	return f.QueryFilter.GetLimit()
}

// GetOffset implements BaseFilter interface
func (f *EventDeletionRequestFilter) GetOffset() int {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetOffset()
	}
	return f.QueryFilter.GetOffset()
}
