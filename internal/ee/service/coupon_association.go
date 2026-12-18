package service

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/coupon"
	"github.com/flexprice/flexprice/internal/domain/coupon_association"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

type CouponAssociationService interface {
	GetCouponAssociation(ctx context.Context, id string) (*dto.CouponAssociationResponse, error)
	DeleteCouponAssociation(ctx context.Context, id string) error
	ListCouponAssociations(ctx context.Context, filter *types.CouponAssociationFilter) (*dto.ListCouponAssociationsResponse, error)
	ApplyCouponsToSubscription(ctx context.Context, subscription *subscription.Subscription, coupons []dto.SubscriptionCouponRequest) error
	ResolveCouponRefs(ctx context.Context, sub *subscription.Subscription, inputs []dto.SubscriptionCouponInput, defaultStart time.Time, targetPriceIDs []string) ([]types.CouponRef, error)
	CreateCouponRefAssociations(ctx context.Context, sub *subscription.Subscription, refs []types.CouponRef, lineItemID string) error
}

type couponAssociationService struct {
	ServiceParams
}

func NewCouponAssociationService(
	params ServiceParams,
) CouponAssociationService {
	return &couponAssociationService{
		ServiceParams: params,
	}
}

// createCouponAssociation creates a coupon association and increments the
// coupon's redemption count atomically. c is the coupon this association is
// for — the caller (ApplyCouponsToSubscription, the sole caller) has already
// fetched it for validation, so it's passed in here instead of re-fetched.
// Unexported: no route exposes coupon-association creation directly (only
// GET/list), so this has exactly one caller and doesn't need to be on the
// public CouponAssociationService interface.
func (s *couponAssociationService) createCouponAssociation(ctx context.Context, req dto.CreateCouponAssociationRequest, c *coupon.Coupon) (*dto.CouponAssociationResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	if subscription.PlanLineOwner(lo.FromPtr(req.SubscriptionLineItemID)) != "" {
		return nil, types.SubscriptionPricingLatest.RequireManual()
	}

	if c == nil {
		return nil, ierr.NewError("coupon is required").
			WithHint("A valid coupon must be provided to create a coupon association").
			WithReportableDetails(map[string]interface{}{
				"coupon_id": req.CouponID,
			}).
			Mark(ierr.ErrValidation)
	}

	var response *dto.CouponAssociationResponse

	// Use transaction for atomic operations
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {

		ca := &coupon_association.CouponAssociation{
			ID:                     lo.CoalesceOrEmpty(req.ID, types.GenerateUUIDWithPrefix(types.UUID_PREFIX_COUPON_ASSOCIATION)),
			CouponID:               req.CouponID,
			SubscriptionID:         req.SubscriptionID,
			SubscriptionLineItemID: req.SubscriptionLineItemID,
			SubscriptionPhaseID:    req.SubscriptionPhaseID,
			StartDate:              req.StartDate.UTC(),
			EndDate:                req.EndDate,
			Metadata:               req.Metadata,
			BaseModel:              types.GetDefaultBaseModel(txCtx),
			EnvironmentID:          types.GetEnvironmentID(txCtx),
		}

		if err := s.CouponAssociationRepo.Create(txCtx, ca); err != nil {
			return ierr.WithError(err).
				WithHint("Failed to create coupon association").
				WithReportableDetails(map[string]interface{}{
					"coupon_id": req.CouponID,
				}).
				Mark(ierr.ErrInternal)
		}

		// c.MaxRedemptions is immutable coupon config (set at creation, never
		// changes), so it's safe to reuse from the caller's earlier read here —
		// only total_redemptions changes, and that's re-checked fresh in the
		// database by IncrementRedemptions's atomic guard, not against this read.
		if err := s.CouponRepo.IncrementRedemptions(txCtx, req.CouponID, c.MaxRedemptions); err != nil {
			// IncrementRedemptions already returns a properly-marked error
			// (ErrValidation for limit-reached, ErrNotFound, ErrDatabase) —
			// don't re-wrap and downgrade it to ErrInternal.
			return err
		}

		response = s.toCouponAssociationResponse(ca)
		return nil
	})

	if err != nil {
		return nil, err
	}

	return response, nil
}

// GetCouponAssociation retrieves a coupon association by ID
func (s *couponAssociationService) GetCouponAssociation(ctx context.Context, id string) (*dto.CouponAssociationResponse, error) {
	ca, err := s.CouponAssociationRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	return s.toCouponAssociationResponse(ca), nil
}

// DeleteCouponAssociation deletes a coupon association
func (s *couponAssociationService) DeleteCouponAssociation(ctx context.Context, id string) error {
	return s.CouponAssociationRepo.Delete(ctx, id)
}

// ListCouponAssociations retrieves coupon associations with filtering and pagination
func (s *couponAssociationService) ListCouponAssociations(ctx context.Context, filter *types.CouponAssociationFilter) (*dto.ListCouponAssociationsResponse, error) {
	if filter == nil {
		filter = types.NewCouponAssociationFilter()
	}
	if filter.QueryFilter == nil {
		filter.QueryFilter = types.NewDefaultQueryFilter()
	}

	expand := filter.GetExpand()
	if !expand.IsEmpty() {
		if err := expand.Validate(types.CouponAssociationExpandConfig); err != nil {
			return nil, err
		}
	}

	if err := filter.Validate(); err != nil {
		return nil, err
	}

	associations, err := s.CouponAssociationRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	count, err := s.CouponAssociationRepo.Count(ctx, filter)
	if err != nil {
		return nil, err
	}

	items := make([]*dto.CouponAssociationResponse, len(associations))

	var couponsByID map[string]*coupon.Coupon
	if expand.Has(types.ExpandCoupon) {
		couponIDs := lo.Uniq(lo.Map(associations, func(ca *coupon_association.CouponAssociation, _ int) string {
			return ca.CouponID
		}))
		if len(couponIDs) > 0 {
			couponFilter := types.NewNoLimitCouponFilter()
			couponFilter.CouponIDs = couponIDs
			couponFilter.Status = lo.ToPtr(types.StatusPublished)
			coupons, err := s.CouponRepo.List(ctx, couponFilter)
			if err != nil {
				return nil, err
			}
			couponsByID = make(map[string]*coupon.Coupon, len(coupons))
			for _, c := range coupons {
				couponsByID[c.ID] = c
			}
			s.Logger.Debug(ctx, "fetched coupons for coupon associations", "count", len(coupons))
		}
	}

	var lineItemsByID map[string]*dto.SubscriptionLineItemResponse
	if expand.Has(types.ExpandSubscriptionLineItems) {
		lineItemIDs := lo.Uniq(lo.FilterMap(associations, func(ca *coupon_association.CouponAssociation, _ int) (string, bool) {
			if ca.SubscriptionLineItemID != nil && *ca.SubscriptionLineItemID != "" {
				return *ca.SubscriptionLineItemID, true
			}
			return "", false
		}))
		if len(lineItemIDs) > 0 {
			subService := NewSubscriptionService(s.ServiceParams)
			liFilter := types.NewNoLimitSubscriptionLineItemFilter()
			liFilter.SubscriptionLineItemIDs = lineItemIDs
			liFilter.Status = lo.ToPtr(types.StatusPublished)
			nested := expand.GetNested(types.ExpandSubscriptionLineItems)
			if !nested.IsEmpty() {
				liFilter.Expand = lo.ToPtr(nested.String())
			}
			lineItemsResp, err := subService.ListSubscriptionLineItems(ctx, liFilter)
			if err != nil {
				return nil, err
			}
			lineItemsByID = make(map[string]*dto.SubscriptionLineItemResponse, len(lineItemsResp.Items))
			for _, li := range lineItemsResp.Items {
				if li != nil && li.SubscriptionLineItem != nil {
					lineItemsByID[li.SubscriptionLineItem.ID] = li
				}
			}
			s.Logger.Debug(ctx, "fetched subscription line items for coupon associations", "count", len(lineItemsResp.Items))
		}
	}

	for i, ca := range associations {
		item := s.toCouponAssociationResponse(ca)
		if expand.Has(types.ExpandCoupon) {
			if c, ok := couponsByID[ca.CouponID]; ok {
				item.Coupon = dto.NewCouponResponse(c)
			}
		}
		if expand.Has(types.ExpandSubscriptionLineItems) && ca.SubscriptionLineItemID != nil {
			if li, ok := lineItemsByID[*ca.SubscriptionLineItemID]; ok {
				item.SubscriptionLineItem = li
			}
		}
		items[i] = item
	}

	return &dto.ListCouponAssociationsResponse{
		Items: items,
		Pagination: types.NewPaginationResponse(
			count,
			filter.GetLimit(),
			filter.GetOffset(),
		),
	}, nil
}

// ApplyCouponsToSubscription applies coupons to a subscription
// Handles both subscription-level and line item-level coupons based on LineItemID field
// Uses the subscription object for validation (avoids DB fetch in transactions)
func (s *couponAssociationService) ApplyCouponsToSubscription(ctx context.Context, subscription *subscription.Subscription, coupons []dto.SubscriptionCouponRequest) error {
	if subscription != nil && subscription.PricingMode == types.SubscriptionPricingLatest {
		for _, coupon := range coupons {
			if coupon.LineItemID != nil {
				return subscription.PricingMode.RequireManual()
			}
		}
	}

	if subscription == nil {
		return ierr.NewError("subscription is required").
			WithHint("Please provide a valid subscription object").
			Mark(ierr.ErrValidation)
	}

	if subscription.ID == "" {
		return ierr.NewError("subscription_id is required").
			WithHint("Subscription must have a valid ID").
			Mark(ierr.ErrValidation)
	}

	if len(coupons) == 0 {
		return nil
	}

	// Validate each coupon request
	for i, couponReq := range coupons {
		if err := couponReq.Validate(); err != nil {
			return ierr.WithError(err).
				WithHint("Coupon request validation failed").
				WithReportableDetails(map[string]interface{}{
					"index": i,
				}).
				Mark(ierr.ErrValidation)
		}

		// Get coupon details for validation
		coupon, err := s.CouponRepo.Get(ctx, couponReq.CouponID)
		if err != nil {
			return err
		}

		couponReq.EndDate, err = s.validateCouponForSubscription(ctx, coupon, subscription, couponReq.StartDate, couponReq.EndDate)
		if err != nil {
			return err
		}

		// Create coupon association request
		// LineItemID is used directly if provided (coupon applies to specific line item)
		// If omitted, coupon applies at subscription level
		createReq := dto.CreateCouponAssociationRequest{
			CouponID:               couponReq.CouponID,
			SubscriptionID:         subscription.ID,
			SubscriptionLineItemID: couponReq.LineItemID,
			StartDate:              couponReq.StartDate.UTC(),
			EndDate:                couponReq.EndDate,
			SubscriptionPhaseID:    couponReq.SubscriptionPhaseID,
			Metadata:               map[string]string{},
		}

		// Create the coupon association, reusing the coupon fetched above for
		// validation instead of making createCouponAssociation re-fetch it.
		_, err = s.createCouponAssociation(ctx, createReq, coupon)
		if err != nil {
			return err
		}
	}

	return nil
}

// Helper method to convert domain models to DTOs
func (s *couponAssociationService) toCouponAssociationResponse(ca *coupon_association.CouponAssociation) *dto.CouponAssociationResponse {
	resp := &dto.CouponAssociationResponse{
		CouponAssociation: ca,
	}

	if ca != nil && ca.Coupon != nil {
		resp.Coupon = dto.NewCouponResponse(ca.Coupon)
	}

	return resp
}

func (s *couponAssociationService) validateCouponForSubscription(ctx context.Context, c *coupon.Coupon, sub *subscription.Subscription, startDate time.Time, endDate *time.Time) (*time.Time, error) {
	if err := NewCouponValidationService(s.ServiceParams).ValidateCoupon(ctx, *c, sub); err != nil {
		return nil, ierr.WithError(err).
			WithHint("Coupon validation failed").
			WithReportableDetails(map[string]interface{}{
				"coupon_id":       c.ID,
				"subscription_id": sub.ID,
			}).
			Mark(ierr.ErrValidation)
	}
	if c.Cadence != types.CouponCadenceRepeated || c.DurationInPeriods == nil || endDate != nil {
		return endDate, nil
	}
	computed, err := computeCouponEndDate(startDate, sub.BillingAnchor, sub.BillingPeriod, sub.BillingPeriodCount, *c.DurationInPeriods, sub.Timezone)
	if err != nil {
		return nil, err
	}
	return &computed, nil
}

// ResolveCouponRefs validates coupon inputs and fans them out to one ref per target price.
// Association IDs are pre-generated; redemptions are not incremented here.
func (s *couponAssociationService) ResolveCouponRefs(ctx context.Context, sub *subscription.Subscription, inputs []dto.SubscriptionCouponInput, defaultStart time.Time, targetPriceIDs []string) ([]types.CouponRef, error) {
	var refs []types.CouponRef
	for _, input := range inputs {
		if err := input.Validate(); err != nil {
			return nil, err
		}
		c, err := s.CouponRepo.GetByCode(ctx, input.CouponCode)
		if err != nil {
			return nil, err
		}
		startDate := lo.FromPtrOr(input.StartDate, defaultStart)
		endDate, err := s.validateCouponForSubscription(ctx, c, sub, startDate, input.EndDate)
		if err != nil {
			return nil, err
		}

		priceIDs := targetPriceIDs
		if input.PriceID != nil {
			if !lo.Contains(targetPriceIDs, *input.PriceID) {
				return nil, ierr.NewError("coupon price_id does not match any target price").
					WithHint("price_id must be one of the prices being added").
					WithReportableDetails(map[string]interface{}{
						"coupon_code": input.CouponCode,
						"price_id":    *input.PriceID,
					}).
					Mark(ierr.ErrValidation)
			}
			priceIDs = []string{*input.PriceID}
		}
		for _, priceID := range priceIDs {
			refs = append(refs, types.CouponRef{
				AssociationID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_COUPON_ASSOCIATION),
				CouponID:      c.ID,
				PriceID:       lo.ToPtr(priceID),
				StartDate:     startDate.UTC(),
				EndDate:       endDate,
			})
		}
	}
	return refs, nil
}

// CreateCouponRefAssociations creates a line-level association per ref, incrementing redemptions under the cap guard.
func (s *couponAssociationService) CreateCouponRefAssociations(ctx context.Context, sub *subscription.Subscription, refs []types.CouponRef, lineItemID string) error {
	for _, ref := range refs {
		c, err := s.CouponRepo.Get(ctx, ref.CouponID)
		if err != nil {
			return err
		}
		if _, err := s.createCouponAssociation(ctx, dto.CreateCouponAssociationRequest{
			ID:                     ref.AssociationID,
			CouponID:               ref.CouponID,
			SubscriptionID:         sub.ID,
			SubscriptionLineItemID: lo.ToPtr(lineItemID),
			StartDate:              ref.StartDate,
			EndDate:                ref.EndDate,
			Metadata:               map[string]string{},
		}, c); err != nil {
			return err
		}
	}
	return nil
}

// computeCouponEndDate advances startDate through n billing periods using the
// subscription's billing anchor and period configuration (same logic as invoice
// scheduling), then subtracts 1s so the result is strictly before the (n+1)th
// period start — ensuring the ActiveOnly filter (end_date >= period_start) does
// not match that next period.
func computeCouponEndDate(startDate, billingAnchor time.Time, period types.BillingPeriod, periodCount, n int, timezone string) (time.Time, error) {
	current := startDate
	for i := 0; i < n; i++ {
		next, err := types.NextBillingDate(&types.NextBillingDateParams{
			CurrentPeriodStart: current,
			BillingAnchor:      billingAnchor,
			Unit:               periodCount,
			Period:             period,
			Timezone:           timezone,
		})
		if err != nil {
			return startDate, err
		}
		current = next
	}
	return current.Add(-time.Second), nil
}
