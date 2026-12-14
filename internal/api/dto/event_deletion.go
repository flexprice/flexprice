package dto

import (
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
)

// DeleteEventsRequest hard-deletes ingested events and the meter usage they
// produced, scoped by customer and period and optionally narrowed by feature or
// by exact event id.
type DeleteEventsRequest struct {
	ExternalCustomerIDs []string `json:"external_customer_ids" validate:"required,min=1,max=100"`
	// FeatureIDs narrows the deletion to the meters these features resolve to.
	FeatureIDs []string `json:"feature_ids,omitempty" validate:"omitempty,max=100"`
	// EventIDs narrows the deletion to exact event ids. Requires exactly one
	// customer and no feature_ids.
	EventIDs    []string  `json:"event_ids,omitempty" validate:"omitempty,max=1000,dive,max=255"`
	PeriodStart time.Time `json:"period_start" validate:"required" example:"2026-03-01T00:00:00Z"`
	PeriodEnd   time.Time `json:"period_end" validate:"required" example:"2026-03-28T00:00:00Z"`
	// SkipPayload stores the audit row's properties as '' so the deletion leaves
	// no payload copy. Defaults to true: a deletion is usually an erasure, and
	// keeping the payload would defeat it. Send false to retain it.
	SkipPayload *bool `json:"skip_payload,omitempty"`
}

// Validate applies the request-shape rules. Resolution of the ids and the cap on
// the resolved event set are checked by the service.
func (r *DeleteEventsRequest) Validate() error {
	if err := validator.ValidateRequest(r); err != nil {
		return err
	}

	r.ExternalCustomerIDs = lo.Uniq(lo.Compact(r.ExternalCustomerIDs))
	r.FeatureIDs = lo.Uniq(lo.Compact(r.FeatureIDs))
	r.EventIDs = lo.Uniq(lo.Compact(r.EventIDs))

	if len(r.ExternalCustomerIDs) == 0 {
		return ierr.NewError("external_customer_ids is required").
			WithHint("Provide at least one external customer id").
			Mark(ierr.ErrValidation)
	}

	if r.PeriodStart.Nanosecond() != 0 || r.PeriodEnd.Nanosecond() != 0 {
		return ierr.NewError("period bounds must be whole seconds").
			WithHint("period bounds must be whole seconds").
			WithReportableDetails(map[string]interface{}{
				"period_start": r.PeriodStart,
				"period_end":   r.PeriodEnd,
			}).
			Mark(ierr.ErrValidation)
	}

	if !r.PeriodStart.Before(r.PeriodEnd) {
		return ierr.NewError("period_start must be before period_end").
			WithHint("period_start must be before period_end").
			Mark(ierr.ErrValidation)
	}

	// A future period would fence the customer's live traffic for as long as the
	// deletion runs, and anything already in Kafka would block its partition.
	if r.PeriodEnd.After(clock.Now()) {
		return ierr.NewError("period_end is in the future").
			WithHint("Delete a period that has already closed").
			WithReportableDetails(map[string]interface{}{
				"period_end": r.PeriodEnd,
			}).
			Mark(ierr.ErrValidation)
	}

	// At most one month, which is what bounds the data one mutation rewrites.
	if r.PeriodEnd.After(r.PeriodStart.AddDate(0, 1, 0)) {
		return ierr.NewError("period is wider than one month").
			WithHint("Split the request into periods of at most one month").
			WithReportableDetails(map[string]interface{}{
				"period_start": r.PeriodStart,
				"period_end":   r.PeriodEnd,
			}).
			Mark(ierr.ErrValidation)
	}

	if len(r.EventIDs) > 0 {
		if len(r.ExternalCustomerIDs) != 1 {
			return ierr.NewError("event_ids requires exactly one external_customer_id").
				WithHint("Send event_ids for a single customer at a time").
				Mark(ierr.ErrValidation)
		}
		if len(r.FeatureIDs) > 0 {
			return ierr.NewError("event_ids cannot be combined with feature_ids").
				WithHint("Narrow by event_ids or by feature_ids, not both").
				Mark(ierr.ErrValidation)
		}
	}

	return nil
}

// DeleteEventsResponse acknowledges an accepted deletion.
type DeleteEventsResponse struct {
	RequestID string `json:"request_id"`
}

type EventDeletionStatusResponse struct {
	RequestID             string                      `json:"request_id"`
	Status                types.EventDeletionStatus   `json:"status"`
	Step                  types.EventDeletionStep     `json:"step,omitempty"`
	FailureReason         *string                     `json:"failure_reason,omitempty"`
	LastError             *string                     `json:"last_error,omitempty"`
	DeletedEvents         *uint64                     `json:"deleted_events" extensions:"x-nullable"`
	DeletedMeterUsageRows *uint64                     `json:"deleted_meter_usage_rows" extensions:"x-nullable"`
	Recheck               *types.EventDeletionRecheck `json:"recheck,omitempty"`
	StartedAt             time.Time                   `json:"started_at"`
	CompletedAt           *time.Time                  `json:"completed_at,omitempty"`
	FailedAt              *time.Time                  `json:"failed_at,omitempty"`
	ExternalCustomerIDs   []string                    `json:"external_customer_ids,omitempty"`
	FeatureIDs            []string                    `json:"feature_ids,omitempty"`
	EventIDsCount         int                         `json:"event_ids_count,omitempty"`
	PeriodStart           time.Time                   `json:"period_start"`
	PeriodEnd             time.Time                   `json:"period_end"`
	SkipPayload           bool                        `json:"skip_payload"`
	CreatedBy             string                      `json:"created_by,omitempty"`
	CreatedAt             time.Time                   `json:"created_at"`
}

// ListEventDeletionsRequest pages deletion requests, newest first.
type ListEventDeletionsRequest struct {
	Status             types.EventDeletionStatus `form:"status" validate:"omitempty"`
	ExternalCustomerID string                    `form:"external_customer_id" validate:"omitempty"`
	FeatureIDs         []string                  `form:"feature_ids" validate:"omitempty,max=100"`
	StartTime          *time.Time                `form:"start_time" validate:"omitempty"`
	EndTime            *time.Time                `form:"end_time" validate:"omitempty"`
	Limit              *int                      `form:"limit" validate:"omitempty,min=1,max=100"`
	Offset             *int                      `form:"offset" validate:"omitempty,min=0"`
}

func (r *ListEventDeletionsRequest) Filter() (*types.EventDeletionRequestFilter, error) {
	if err := validator.ValidateRequest(r); err != nil {
		return nil, err
	}

	filter := &types.EventDeletionRequestFilter{
		QueryFilter: &types.QueryFilter{
			Limit:  lo.ToPtr(lo.FromPtrOr(r.Limit, 50)),
			Offset: lo.ToPtr(lo.FromPtr(r.Offset)),
		},
		DeletionStatus:     r.Status,
		ExternalCustomerID: r.ExternalCustomerID,
		FeatureIDs:         r.FeatureIDs,
		StartTime:          r.StartTime,
		EndTime:            r.EndTime,
	}
	if err := filter.Validate(); err != nil {
		return nil, err
	}

	return filter, nil
}
