package service

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

func (s *subscriptionModificationService) executeCouponModification(
	ctx context.Context,
	subscriptionID string,
	params *dto.SubModifyCouponParams,
) (*dto.SubscriptionModifyResponse, error) {
	effectiveDate := clock.Now()
	switch params.Action {
	case dto.SubModifyCouponActionAdd:
		return s.executeAddCoupon(ctx, subscriptionID, params)
	case dto.SubModifyCouponActionRemove:
		return s.executeRemoveCoupon(ctx, subscriptionID, *params.CouponAssociationID, lo.FromPtrOr(params.EndDate, effectiveDate))
	default:
		return nil, ierr.NewError("unknown coupon action: " + string(params.Action)).
			Mark(ierr.ErrValidation)
	}
}

func (s *subscriptionModificationService) executeAddCoupon(
	ctx context.Context,
	subscriptionID string,
	params *dto.SubModifyCouponParams,
) (*dto.SubscriptionModifyResponse, error) {
	sub, couponReq, err := s.resolveAddCoupon(ctx, subscriptionID, params)
	if err != nil {
		return nil, err
	}

	if err := NewCouponAssociationService(s.serviceParams).ApplyCouponsToSubscription(ctx, sub, []dto.SubscriptionCouponRequest{*couponReq}); err != nil {
		return nil, err
	}

	s.publishSystemEvent(ctx, types.WebhookEventSubscriptionUpdated, subscriptionID)

	return &dto.SubscriptionModifyResponse{
		Subscription:     &dto.SubscriptionResponse{Subscription: sub},
		ChangedResources: dto.ChangedResources{},
	}, nil
}

// resolveAddCoupon turns an add request into the coupon request every attach path takes, after checking
// its target and that the coupon isn't already there. Preview and execute both go through it.
func (s *subscriptionModificationService) resolveAddCoupon(
	ctx context.Context,
	subscriptionID string,
	params *dto.SubModifyCouponParams,
) (*subscription.Subscription, *dto.SubscriptionCouponRequest, error) {
	sp := s.serviceParams

	sub, err := sp.SubRepo.Get(ctx, subscriptionID)
	if err != nil {
		return nil, nil, err
	}

	// Resolve coupon by coupon_code only.
	c, err := sp.CouponRepo.GetByCode(ctx, *params.CouponCode)
	if err != nil {
		return nil, nil, ierr.NewError("coupon not found").
			WithHintf("No published coupon with code '%s'", *params.CouponCode).
			Mark(ierr.ErrValidation)
	}

	if err := s.validateCouponTarget(ctx, subscriptionID, sub.PricingMode, params); err != nil {
		return nil, nil, err
	}

	startDate := lo.FromPtrOr(params.StartDate, clock.Now()).UTC()
	existing, err := sp.CouponAssociationRepo.List(ctx, &types.CouponAssociationFilter{
		QueryFilter:     types.NewNoLimitQueryFilter(),
		SubscriptionIDs: []string{subscriptionID},
		CouponIDs:       []string{c.ID},
		ActiveOnly:      true,
		PeriodStart:     &startDate,
		PeriodEnd:       &startDate,
	})
	if err != nil {
		return nil, nil, err
	}
	for _, a := range existing {
		// The same coupon may sit on two charges, not twice on one.
		onAnotherLine := a.SubscriptionLineItemID != nil && params.SubscriptionLineItemID != nil &&
			*a.SubscriptionLineItemID != *params.SubscriptionLineItemID
		if onAnotherLine {
			continue
		}
		return nil, nil, ierr.NewError("coupon already active on this subscription for the given date range").
			WithHint("Remove the existing coupon association before adding it again, or use a different start_date").
			WithReportableDetails(map[string]interface{}{
				"coupon_id":       c.ID,
				"subscription_id": subscriptionID,
				"checked_at":      startDate,
			}).
			Mark(ierr.ErrValidation)
	}

	return sub, &dto.SubscriptionCouponRequest{
		CouponID:   c.ID,
		LineItemID: params.SubscriptionLineItemID,
		StartDate:  startDate,
		EndDate:    params.EndDate,
	}, nil
}

func (s *subscriptionModificationService) executeRemoveCoupon(
	ctx context.Context,
	subscriptionID string,
	associationID string,
	effectiveDate time.Time,
) (*dto.SubscriptionModifyResponse, error) {
	sp := s.serviceParams

	// Validate subscription exists before any mutation.
	sub, err := sp.SubRepo.Get(ctx, subscriptionID)
	if err != nil {
		return nil, err
	}

	assoc, err := sp.CouponAssociationRepo.Get(ctx, associationID)
	if err != nil {
		return nil, ierr.NewError("association not found").
			WithHint("Provide a valid association_id belonging to this subscription").
			WithReportableDetails(map[string]interface{}{"association_id": associationID}).
			Mark(ierr.ErrNotFound)
	}
	if assoc.SubscriptionID != subscriptionID {
		return nil, ierr.NewError("association does not belong to this subscription").
			WithReportableDetails(map[string]interface{}{
				"association_id":  associationID,
				"subscription_id": subscriptionID,
			}).
			Mark(ierr.ErrValidation)
	}

	if assoc.EndDate != nil && !assoc.EndDate.After(effectiveDate) {
		return nil, ierr.NewError("association already inactive").
			WithHint("This coupon association has already ended").
			WithReportableDetails(map[string]interface{}{
				"association_id": associationID,
				"end_date":       assoc.EndDate,
			}).
			Mark(ierr.ErrValidation)
	}

	if effectiveDate.Before(assoc.StartDate) {
		return nil, ierr.NewError("cannot remove coupon association before it has started").
			WithHint("The coupon association has not started yet; wait until after its start_date").
			WithReportableDetails(map[string]interface{}{
				"association_id": associationID,
				"start_date":     assoc.StartDate,
				"now":            effectiveDate,
			}).
			Mark(ierr.ErrValidation)
	}

	assoc.EndDate = &effectiveDate
	if err := sp.DB.WithTx(ctx, func(txCtx context.Context) error {
		return sp.CouponAssociationRepo.Update(txCtx, assoc)
	}); err != nil {
		return nil, err
	}

	s.publishSystemEvent(ctx, types.WebhookEventSubscriptionUpdated, subscriptionID)

	return &dto.SubscriptionModifyResponse{
		Subscription:     &dto.SubscriptionResponse{Subscription: sub},
		ChangedResources: dto.ChangedResources{},
	}, nil
}

func (s *subscriptionModificationService) previewCouponModification(
	ctx context.Context,
	subscriptionID string,
	params *dto.SubModifyCouponParams,
) (*dto.SubscriptionModifyResponse, error) {
	effectiveDate := clock.Now()
	switch params.Action {
	case dto.SubModifyCouponActionAdd:
		return s.previewAddCoupon(ctx, subscriptionID, params)
	case dto.SubModifyCouponActionRemove:
		return s.previewRemoveCoupon(ctx, subscriptionID, *params.CouponAssociationID, effectiveDate)
	default:
		return nil, ierr.NewError("unknown coupon action: " + string(params.Action)).
			Mark(ierr.ErrValidation)
	}
}

func (s *subscriptionModificationService) validateCouponTarget(ctx context.Context, subscriptionID string, mode types.SubscriptionPricingMode, params *dto.SubModifyCouponParams) error {
	if params.SubscriptionLineItemID != nil {
		if err := mode.RequireManual(types.ManualLineCoupons); err != nil {
			return err
		}
		lineItem, err := s.serviceParams.SubscriptionLineItemRepo.Get(ctx, *params.SubscriptionLineItemID)
		if err != nil {
			return err
		}
		if lineItem.SubscriptionID != subscriptionID {
			return ierr.NewError("subscription_line_item_id does not belong to this subscription").
				WithHint("Ensure the line item belongs to this subscription").
				WithReportableDetails(map[string]interface{}{
					"subscription_line_item_id": *params.SubscriptionLineItemID,
					"subscription_id":           subscriptionID,
				}).
				Mark(ierr.ErrValidation)
		}
	} else if params.SubscriptionID != nil && *params.SubscriptionID != subscriptionID {
		return ierr.NewError("subscription_id does not match the subscription being modified").
			WithHint("subscription_id must match the subscription in the URL").
			WithReportableDetails(map[string]interface{}{
				"provided_subscription_id": *params.SubscriptionID,
				"subscription_id":          subscriptionID,
			}).
			Mark(ierr.ErrValidation)
	}

	return nil
}

func (s *subscriptionModificationService) previewAddCoupon(
	ctx context.Context,
	subscriptionID string,
	params *dto.SubModifyCouponParams,
) (*dto.SubscriptionModifyResponse, error) {
	sub, couponReq, err := s.resolveAddCoupon(ctx, subscriptionID, params)
	if err != nil {
		return nil, err
	}
	if _, err := NewCouponAssociationService(s.serviceParams).ResolveCoupon(ctx, sub, *couponReq); err != nil {
		return nil, err
	}

	return &dto.SubscriptionModifyResponse{
		Subscription:     &dto.SubscriptionResponse{Subscription: sub},
		ChangedResources: dto.ChangedResources{},
	}, nil
}

func (s *subscriptionModificationService) previewRemoveCoupon(
	ctx context.Context,
	subscriptionID string,
	associationID string,
	effectiveDate time.Time,
) (*dto.SubscriptionModifyResponse, error) {
	sp := s.serviceParams

	assoc, err := sp.CouponAssociationRepo.Get(ctx, associationID)
	if err != nil {
		return nil, ierr.NewError("association not found").
			WithHint("Provide a valid association_id").
			WithReportableDetails(map[string]interface{}{"association_id": associationID}).
			Mark(ierr.ErrNotFound)
	}
	if assoc.SubscriptionID != subscriptionID {
		return nil, ierr.NewError("association does not belong to this subscription").
			WithReportableDetails(map[string]interface{}{
				"association_id":  associationID,
				"subscription_id": subscriptionID,
			}).
			Mark(ierr.ErrValidation)
	}
	if assoc.EndDate != nil && !assoc.EndDate.After(effectiveDate) {
		return nil, ierr.NewError("association already inactive").
			WithReportableDetails(map[string]interface{}{"association_id": associationID}).
			Mark(ierr.ErrValidation)
	}

	if effectiveDate.Before(assoc.StartDate) {
		return nil, ierr.NewError("cannot remove coupon association before it has started").
			WithHint("The coupon association has not started yet; wait until after its start_date").
			WithReportableDetails(map[string]interface{}{
				"association_id": associationID,
				"start_date":     assoc.StartDate,
				"now":            effectiveDate,
			}).
			Mark(ierr.ErrValidation)
	}

	sub, err := sp.SubRepo.Get(ctx, subscriptionID)
	if err != nil {
		return nil, err
	}
	return &dto.SubscriptionModifyResponse{
		Subscription:     &dto.SubscriptionResponse{Subscription: sub},
		ChangedResources: dto.ChangedResources{},
	}, nil
}
