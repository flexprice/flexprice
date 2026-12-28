package service

import (
	"context"
	"fmt"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"

	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

// SubscriptionScheduleService handles subscription schedule operations
type SubscriptionScheduleService interface {
	// Cancel cancels a pending schedule
	Cancel(ctx context.Context, scheduleID string) error

	// CancelBySubscriptionAndType cancels a pending schedule by subscription ID and schedule type
	CancelBySubscriptionAndType(ctx context.Context, subscriptionID string, scheduleType types.SubscriptionScheduleChangeType) error

	// Get retrieves a schedule by ID
	Get(ctx context.Context, scheduleID string) (*subscription.SubscriptionSchedule, error)

	// GetBySubscriptionID retrieves all schedules for a subscription
	GetBySubscriptionID(ctx context.Context, subscriptionID string) ([]*subscription.SubscriptionSchedule, error)

	// List retrieves schedules based on filter
	List(ctx context.Context, filter *types.SubscriptionScheduleFilter) ([]*subscription.SubscriptionSchedule, error)
}

type subscriptionScheduleService struct {
	ServiceParams
}

// NewSubscriptionScheduleService creates a new subscription schedule service
func NewSubscriptionScheduleService(
	params ServiceParams,
	_ SubscriptionChangeService,
) SubscriptionScheduleService {
	return &subscriptionScheduleService{
		ServiceParams: params,
	}
}

// Cancel cancels a pending schedule
func (s *subscriptionScheduleService) Cancel(ctx context.Context, scheduleID string) error {
	// Execute in a transaction to ensure atomicity
	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		schedule, err := s.SubScheduleRepo.Get(txCtx, scheduleID)
		if err != nil {
			return fmt.Errorf("failed to get schedule: %w", err)
		}

		// A paused subscription's cancellation is its auto-cancel; without it the pause would run past the period end.
		if schedule.ScheduleType == types.SubscriptionScheduleChangeTypeCancellation || schedule.ScheduleType == types.SubscriptionScheduleChangeTypeMarkupChange || schedule.ScheduleType == types.SubscriptionScheduleChangeTypePlanChange {
			sub, err := s.SubRepo.GetForUpdate(txCtx, schedule.SubscriptionID)
			if err != nil {
				return err
			}
			if schedule.ScheduleType == types.SubscriptionScheduleChangeTypeCancellation && sub.SubscriptionStatus == types.SubscriptionStatusPaused {
				return ierr.NewError("the cancellation of a paused subscription cannot be cancelled").
					WithHint("Resume the subscription instead, which removes its scheduled cancellation").
					WithReportableDetails(map[string]interface{}{
						"schedule_id":     schedule.ID,
						"subscription_id": sub.ID,
					}).
					Mark(ierr.ErrValidation)
			}
			// Renewal or resume may have changed the schedule before the lock was taken.
			schedule, err = s.SubScheduleRepo.Get(txCtx, scheduleID)
			if err != nil {
				return fmt.Errorf("failed to get schedule: %w", err)
			}
		}

		return s.cancelSchedule(txCtx, schedule)
	})
}

// cancelSchedule restores the subscription to its state before the schedule and marks the schedule cancelled.
func (s *subscriptionScheduleService) cancelSchedule(ctx context.Context, schedule *subscription.SubscriptionSchedule) error {
	if !schedule.CanBeCancelled() {
		return fmt.Errorf("schedule cannot be cancelled (status: %s)", schedule.Status)
	}

	// Restore subscription state based on schedule type
	if err := s.restoreSubscriptionState(ctx, schedule); err != nil {
		s.Logger.Error(ctx, "failed to restore subscription state",
			"schedule_id", schedule.ID,
			"error", err,
		)
		return fmt.Errorf("failed to restore subscription state: %w", err)
	}

	now := clock.Now()
	schedule.Status = types.ScheduleStatusCancelled
	schedule.CancelledAt = &now
	schedule.UpdatedAt = now
	schedule.UpdatedBy = types.GetUserID(ctx)

	if err := s.SubScheduleRepo.Update(ctx, schedule); err != nil {
		return fmt.Errorf("failed to cancel schedule: %w", err)
	}

	s.Logger.Info(ctx, "schedule cancelled in database",
		"schedule_id", schedule.ID,
		"subscription_id", schedule.SubscriptionID,
		"schedule_type", string(schedule.ScheduleType),
	)

	return nil
}

// CancelBySubscriptionAndType cancels a pending schedule by subscription ID and schedule type
func (s *subscriptionScheduleService) CancelBySubscriptionAndType(
	ctx context.Context,
	subscriptionID string,
	scheduleType types.SubscriptionScheduleChangeType,
) error {
	// Get the pending schedule for this subscription and type
	schedule, err := s.SubScheduleRepo.GetPendingBySubscriptionAndType(ctx, subscriptionID, scheduleType)
	if err != nil {
		return fmt.Errorf("failed to get pending schedule: %w", err)
	}

	if schedule == nil {
		return fmt.Errorf("no pending %s schedule found for subscription %s", scheduleType, subscriptionID)
	}

	// Use the existing Cancel method
	return s.Cancel(ctx, schedule.ID)
}

// Get retrieves a schedule by ID
func (s *subscriptionScheduleService) Get(ctx context.Context, scheduleID string) (*subscription.SubscriptionSchedule, error) {
	return s.SubScheduleRepo.Get(ctx, scheduleID)
}

// GetBySubscriptionID retrieves all schedules for a subscription
func (s *subscriptionScheduleService) GetBySubscriptionID(ctx context.Context, subscriptionID string) ([]*subscription.SubscriptionSchedule, error) {
	return s.SubScheduleRepo.GetBySubscriptionID(ctx, subscriptionID)
}

// List retrieves schedules based on filter
func (s *subscriptionScheduleService) List(ctx context.Context, filter *types.SubscriptionScheduleFilter) ([]*subscription.SubscriptionSchedule, error) {
	return s.SubScheduleRepo.List(ctx, filter)
}

// restoreSubscriptionState restores subscription to its pre-schedule state
func (s *subscriptionScheduleService) restoreSubscriptionState(
	ctx context.Context,
	schedule *subscription.SubscriptionSchedule,
) error {
	switch schedule.ScheduleType {
	case types.SubscriptionScheduleChangeTypePlanChange:
		// For plan change: just cancel schedule, subscription remains unchanged
		s.Logger.Info(ctx, "plan change schedule cancelled, no state restoration needed",
			"schedule_id", schedule.ID,
		)
		return nil

	case types.SubscriptionScheduleChangeTypeCancellation:
		// For cancellation: restore subscription fields that were changed
		return s.restoreCancellationState(ctx, schedule)

	default:
		// Other types: no restoration needed
		return nil
	}
}

// restoreCancellationState restores subscription state when a cancellation schedule is cancelled
func (s *subscriptionScheduleService) restoreCancellationState(
	ctx context.Context,
	schedule *subscription.SubscriptionSchedule,
) error {
	// Parse the cancellation configuration to get original state
	config, err := schedule.GetCancellationConfig()
	if err != nil {
		return fmt.Errorf("failed to parse cancellation configuration: %w", err)
	}

	// Enrich context with tenant and environment from the schedule
	ctx = types.SetTenantID(ctx, schedule.TenantID)
	ctx = types.SetEnvironmentID(ctx, schedule.EnvironmentID)

	// Get the subscription
	sub, err := s.SubRepo.Get(ctx, schedule.SubscriptionID)
	if err != nil {
		return fmt.Errorf("failed to get subscription: %w", err)
	}

	s.Logger.Info(ctx, "restoring subscription state after cancellation schedule cancellation",
		"schedule_id", schedule.ID,
		"subscription_id", sub.ID,
		"current_cancel_at_period_end", sub.CancelAtPeriodEnd,
	)

	// Restore the original state
	sub.CancelAtPeriodEnd = config.OriginalCancelAtPeriodEnd
	sub.CancelAt = config.OriginalCancelAt
	sub.EndDate = config.OriginalEndDate
	// A subscription can't already have a pending cancellation when a new one is scheduled
	// (cancelAllPendingSchedules/CancelSubscription's own validation prevent that), so nil is
	// always the correct prior value here. Without this, CancelledAt (set unconditionally by
	// updateSubscriptionForCancellation at scheduling time) stays permanently non-nil after a
	// revert, which later spuriously blocks executePlanChange's cancellation guard.
	sub.CancelledAt = nil
	// For the same reason, the cancellation keys written at scheduling time had no prior value.
	delete(sub.Metadata, "cancellation_type")
	delete(sub.Metadata, "cancellation_reason")
	delete(sub.Metadata, "effective_date")
	// Restore CurrentPeriodEnd if it was shortened at scheduling time (scheduled_date with effectiveDate < period end).
	// Nil-safe: old schedule records without this field are handled gracefully.
	if config.OriginalCurrentPeriodEnd != nil {
		originalEnd := lo.FromPtr(config.OriginalCurrentPeriodEnd)
		if !originalEnd.Equal(sub.CurrentPeriodEnd) {
			// The open draft was moved to the scheduled date; move it back with the period.
			if _, err := NewInvoiceService(s.ServiceParams).MoveCycleDraft(ctx, sub, originalEnd,
				types.InvoiceBillingReasonSubscriptionCycle); err != nil {
				return fmt.Errorf("failed to restore the open draft's period end: %w", err)
			}
		}
		sub.CurrentPeriodEnd = originalEnd
	}

	// Update the subscription
	if err := s.SubRepo.Update(ctx, sub); err != nil {
		return fmt.Errorf("failed to restore subscription state: %w", err)
	}

	s.Logger.Info(ctx, "subscription state restored successfully",
		"schedule_id", schedule.ID,
		"subscription_id", sub.ID,
		"restored_cancel_at_period_end", sub.CancelAtPeriodEnd,
	)

	// Cascade the reverted state to any inherited (child) subscriptions. CancelSubscription
	// unconditionally cascades cancellation fields to children at scheduling time
	// (CascadeCancelToInheritedSubscriptions), so a revert must undo that too — otherwise
	// children stay stuck with stale CancelAtPeriodEnd/CancelAt/CancelledAt/EndDate and get
	// wrongly cancelled on their own later. Reuses the same cascade function, called with the
	// now-reverted parent struct; it's a no-op for non-parent subscriptions.
	subService := NewSubscriptionService(s.ServiceParams).(*subscriptionService)
	if err := subService.CascadeCancelToInheritedSubscriptions(ctx, sub); err != nil {
		return fmt.Errorf("failed to cascade reverted state to inherited subscriptions: %w", err)
	}

	return nil
}
