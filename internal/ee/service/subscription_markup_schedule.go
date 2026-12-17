package service

import (
	"context"
	"encoding/json"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

func rejectPendingMarkup(ctx context.Context, sp ServiceParams, id string) error {
	pending, err := sp.SubScheduleRepo.GetPendingBySubscriptionAndType(ctx, id, types.SubscriptionScheduleChangeTypeMarkupChange)
	if err != nil {
		return err
	}
	if pending != nil {
		return ierr.NewError("markup change already scheduled").
			WithHint("Cancel the pending markup change before making another change.").
			Mark(ierr.ErrValidation)
	}
	return nil
}

func (s *subscriptionModificationService) markupChangeTime(ctx context.Context, sub *subscription.Subscription, params *dto.SubModifyMarkupParams) (time.Time, error) {
	if err := rejectPendingMarkup(ctx, s.serviceParams, sub.ID); err != nil {
		return time.Time{}, err
	}
	now := clock.Now()
	if params.ChangeAt == nil || *params.ChangeAt == types.ScheduleTypeImmediate {
		return now, nil
	}
	if sub.SubscriptionType == types.SubscriptionTypeInherited {
		return time.Time{}, ierr.NewError("inherited subscription").
			WithHint("Markup changes cannot be scheduled on inherited subscriptions.").
			Mark(ierr.ErrValidation)
	}
	end := subscriptionEndDate(sub)
	if !sub.CurrentPeriodEnd.After(now) || sub.CancelAtPeriodEnd || (end != nil && !end.After(sub.CurrentPeriodEnd)) {
		return time.Time{}, ierr.NewError("no upcoming renewal").
			WithHint("Schedule a markup change on a subscription with an upcoming renewal.").
			Mark(ierr.ErrValidation)
	}
	plan, err := s.serviceParams.SubScheduleRepo.GetPendingBySubscriptionAndType(ctx, sub.ID, types.SubscriptionScheduleChangeTypePlanChange)
	if err != nil {
		return time.Time{}, err
	}
	if plan != nil {
		return time.Time{}, ierr.NewError("plan change already scheduled").
			WithHint("Cancel the pending plan change before scheduling a markup change.").
			Mark(ierr.ErrValidation)
	}
	return sub.CurrentPeriodEnd, nil
}

// processPendingMarkupChange commits the line versions and schedule status together.
// A delayed renewal still prices usage from the scheduled boundary.
func (s *subscriptionService) processPendingMarkupChange(ctx context.Context, sub *subscription.Subscription, boundary time.Time) error {
	mod := &subscriptionModificationService{serviceParams: s.ServiceParams, subscriptionService: s}
	var schedule *subscription.SubscriptionSchedule
	var params dto.SubModifyMarkupParams
	var changed []dto.ChangedLineItem
	var updated *subscription.Subscription
	err := s.DB.WithTx(ctx, func(ctx context.Context) error {
		current, err := s.SubRepo.GetForUpdate(ctx, sub.ID)
		if err != nil {
			return err
		}
		sub.MarkupPercent = current.MarkupPercent
		schedule, err = s.SubScheduleRepo.GetPendingBySubscriptionAndType(ctx, sub.ID, types.SubscriptionScheduleChangeTypeMarkupChange)
		if err != nil || schedule == nil || schedule.ScheduledAt.After(boundary) {
			return err
		}
		if end := subscriptionEndDate(current); current.CancelAtPeriodEnd || (end != nil && !end.After(boundary)) {
			result := subscription.NewSubscriptionScheduleBuilder(schedule).
				WithStatus(types.ScheduleStatusCancelled).
				WithCancelledAt(clock.Now()).
				WithUpdatedBy(types.GetUserID(ctx)).
				Build()
			return s.SubScheduleRepo.Update(ctx, result)
		}
		if !schedule.ScheduledAt.Equal(boundary) || !current.CurrentPeriodEnd.Equal(boundary) {
			return ierr.NewError("scheduled markup no longer matches the renewal boundary").
				WithHint("Schedule the markup change again for the next renewal.").
				Mark(ierr.ErrValidation)
		}
		if err := decodeScheduledMarkup(schedule, &params); err != nil {
			return err
		}
		changed, updated, err = mod.applyMarkupChange(ctx, sub.ID, &params, schedule.ScheduledAt)
		if err != nil {
			return err
		}
		result := subscription.NewSubscriptionScheduleBuilder(schedule).
			WithStatus(types.ScheduleStatusExecuted).
			WithExecutedAt(clock.Now()).
			WithUpdatedBy(types.GetUserID(ctx)).
			Build()
		return s.SubScheduleRepo.Update(ctx, result)
	})
	if err != nil {
		if schedule == nil || (!ierr.IsValidation(err) && !ierr.IsNotFound(err)) {
			return err
		}
		// The pricing transaction rolled back. Only fail this request if it is still pending.
		s.Logger.Error(ctx, "scheduled markup change failed", "subscription_id", sub.ID, "schedule_id", schedule.ID, "error", err)
		cause := err
		return s.DB.WithTx(ctx, func(ctx context.Context) error {
			if _, err := s.SubRepo.GetForUpdate(ctx, sub.ID); err != nil {
				return err
			}
			pending, err := s.SubScheduleRepo.GetPendingBySubscriptionAndType(ctx, sub.ID, types.SubscriptionScheduleChangeTypeMarkupChange)
			if err != nil || pending == nil || pending.ID != schedule.ID {
				return err
			}
			result := subscription.NewSubscriptionScheduleBuilder(pending).
				WithStatus(types.ScheduleStatusFailed).
				WithExecutedAt(clock.Now()).
				WithErrorMessage(cause.Error()).
				WithUpdatedBy(types.GetUserID(ctx)).
				Build()
			return s.SubScheduleRepo.Update(ctx, result)
		})
	}
	if updated != nil {
		sub.MarkupPercent = updated.MarkupPercent
		sub.Version = updated.Version
		mod.notifyMarkupChanged(ctx, sub.ID, &params, len(changed)/2)
	}
	return nil
}

func decodeScheduledMarkup(schedule *subscription.SubscriptionSchedule, params *dto.SubModifyMarkupParams) error {
	if err := json.Unmarshal(schedule.Configuration, params); err != nil {
		return ierr.WithError(err).
			WithHint("Invalid scheduled markup configuration.").
			Mark(ierr.ErrValidation)
	}
	return params.Validate()
}
