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
	"github.com/shopspring/decimal"
)

type CouponAssociationService interface {
	GetCouponAssociation(ctx context.Context, id string) (*dto.CouponAssociationResponse, error)
	DeleteCouponAssociation(ctx context.Context, id string) error
	ListCouponAssociations(ctx context.Context, filter *types.CouponAssociationFilter) (*dto.ListCouponAssociationsResponse, error)
	ApplyCouponsToSubscription(ctx context.Context, subscription *subscription.Subscription, coupons []dto.SubscriptionCouponRequest) error
	// ResolveCoupon validates a coupon request and returns the association it would create, without saving it.
	ResolveCoupon(ctx context.Context, sub *subscription.Subscription, req dto.SubscriptionCouponRequest) (*coupon_association.CouponAssociation, error)
	ResolveCouponRefs(ctx context.Context, sub *subscription.Subscription, inputs []dto.SubscriptionCouponInput, defaultStart time.Time, targetLineItems []*subscription.SubscriptionLineItem) ([]types.CouponRef, error)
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

	if subscription.ProjectedLineItemOwnerID(lo.FromPtr(req.SubscriptionLineItemID)) != "" {
		return nil, types.SubscriptionPricingLatest.RequireManual(types.ManualLineCoupons)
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

	for _, coupon := range coupons {
		if coupon.LineItemID != nil {
			if err := subscription.PricingMode.RequireManual(types.ManualLineCoupons); err != nil {
				return err
			}
		}
	}

	for _, couponReq := range coupons {
		// Resolved one at a time, so each sees the ones before it on the same line.
		association, err := s.ResolveCoupon(ctx, subscription, couponReq)
		if err != nil {
			return err
		}

		_, err = s.createCouponAssociation(ctx, dto.CreateCouponAssociationRequest{
			ID:                     association.ID,
			CouponID:               association.CouponID,
			SubscriptionID:         association.SubscriptionID,
			SubscriptionLineItemID: association.SubscriptionLineItemID,
			StartDate:              association.StartDate,
			EndDate:                association.EndDate,
			SubscriptionPhaseID:    couponReq.SubscriptionPhaseID,
			Metadata:               map[string]string{},
		}, association.Coupon)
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

func (s *couponAssociationService) ResolveCoupon(ctx context.Context, sub *subscription.Subscription, req dto.SubscriptionCouponRequest) (*coupon_association.CouponAssociation, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	c, err := s.CouponRepo.Get(ctx, req.CouponID)
	if err != nil {
		return nil, err
	}

	association := &coupon_association.CouponAssociation{
		ID:                     types.GenerateUUIDWithPrefix(types.UUID_PREFIX_COUPON_ASSOCIATION),
		CouponID:               c.ID,
		SubscriptionID:         sub.ID,
		SubscriptionLineItemID: req.LineItemID,
		StartDate:              req.StartDate.UTC(),
		EndDate:                req.EndDate,
		Coupon:                 c,
	}
	if req.LineItemID == nil {
		return association, s.validateAssociation(ctx, sub, nil, association, nil)
	}

	lineItem, err := s.SubscriptionLineItemRepo.Get(ctx, *req.LineItemID)
	if err != nil {
		return nil, err
	}
	filter := types.NewNoLimitCouponAssociationFilter()
	filter.SubscriptionIDs = []string{sub.ID}
	filter.SubscriptionLineItemIDs = []string{lineItem.ID}
	attached, err := s.CouponAssociationRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	if err := endRepeatedCoupons(sub, []*subscription.SubscriptionLineItem{lineItem}, attached); err != nil {
		return nil, err
	}
	return association, s.validateAssociation(ctx, sub, lineItem, association, attached)
}

// validateAssociation holds the rules every way of attaching a coupon shares: the coupon is redeemable,
// it ends after its N periods (set on added), and percentages on a line stay within 100%. lineItem is
// nil for a whole-subscription coupon; attached are the coupons already on the line.
func (s *couponAssociationService) validateAssociation(
	ctx context.Context,
	sub *subscription.Subscription,
	lineItem *subscription.SubscriptionLineItem,
	added *coupon_association.CouponAssociation,
	attached []*coupon_association.CouponAssociation,
) error {
	if err := NewCouponValidationService(s.ServiceParams).ValidateCoupon(ctx, *added.Coupon, sub); err != nil {
		return ierr.WithError(err).
			WithHint("Coupon validation failed").
			WithReportableDetails(map[string]interface{}{
				"coupon_id":       added.CouponID,
				"subscription_id": sub.ID,
			}).
			Mark(ierr.ErrValidation)
	}

	end, err := couponEndDate(added, sub, lineItem)
	if err != nil {
		return err
	}
	added.EndDate = end

	if lineItem == nil || added.Coupon.Type != types.CouponTypePercentage {
		return nil
	}
	attached, billedUntil, err := s.unusedCoupons(ctx, attached)
	if err != nil {
		return err
	}
	return validateLinePercentages(sub, lineItem, added, attached, billedUntil)
}

// unusedCoupons drops the once coupons a finalized invoice already used, and returns the end of the last
// period those invoices discounted: a coupon added now cannot change them.
// e.g. 60% forever on a finalized February → 1 Mar.
func (s *couponAssociationService) unusedCoupons(
	ctx context.Context, attached []*coupon_association.CouponAssociation,
) ([]*coupon_association.CouponAssociation, time.Time, error) {
	var billedUntil time.Time
	if len(attached) == 0 {
		return attached, billedUntil, nil
	}

	filter := types.NewNoLimitCouponApplicationFilter()
	for _, a := range attached {
		filter.CouponAssociationIDs = append(filter.CouponAssociationIDs, a.ID)
	}
	applications, err := s.CouponApplicationRepo.List(ctx, filter)
	if err != nil || len(applications) == 0 {
		return attached, billedUntil, err
	}

	associationsByRowID := make(map[string][]string, len(applications))
	invoiceFilter := types.NewNoLimitInvoiceFilter()
	invoiceFilter.InvoiceStatus = []types.InvoiceStatus{types.InvoiceStatusFinalized}
	for _, a := range applications {
		if a.DiscountedAmount.IsPositive() {
			rowID := lo.FromPtr(a.InvoiceLineItemID)
			associationsByRowID[rowID] = append(associationsByRowID[rowID], a.CouponAssociationID)
		}
		invoiceFilter.InvoiceIDs = append(invoiceFilter.InvoiceIDs, a.InvoiceID)
	}
	invoices, err := s.InvoiceRepo.List(ctx, invoiceFilter)
	if err != nil {
		return nil, billedUntil, err
	}

	used := make(map[string]bool)
	for _, inv := range invoices {
		for _, row := range inv.LineItems {
			for _, associationID := range associationsByRowID[row.ID] {
				used[associationID] = true
				billedUntil = types.LatestOf(billedUntil, lo.FromPtr(row.PeriodEnd))
			}
		}
	}

	unused := make([]*coupon_association.CouponAssociation, 0, len(attached))
	for _, a := range attached {
		if a.Coupon != nil && a.Coupon.Cadence == types.CouponCadenceOnce && used[a.ID] {
			continue
		}
		unused = append(unused, a)
	}
	return unused, billedUntil, nil
}

// validateLinePercentages rejects a percentage coupon that takes one of its line's charges past 100%. A
// coupon discounts the whole period it touches, and the total only rises in a period where one starts.
// Periods before billedUntil are already invoiced, so the check starts after them.
// e.g. monthly line, 60% until 15 Feb and 50% from 15 Feb → 110% of February; 50% from 1 Mar is fine.
func validateLinePercentages(
	sub *subscription.Subscription,
	lineItem *subscription.SubscriptionLineItem,
	added *coupon_association.CouponAssociation,
	attached []*coupon_association.CouponAssociation,
	billedUntil time.Time,
) error {
	onLine := append([]*coupon_association.CouponAssociation{added}, attached...)
	for _, starting := range onLine {
		at := types.LatestOf(types.LatestOf(starting.StartDate, lineItem.StartDate), billedUntil)
		period := types.Period{Start: at, End: at}
		if lineItem.BillingPeriod != "" && lineItem.BillingPeriod != types.BILLING_PERIOD_ONETIME {
			var err error
			period, err = longerItemPeriod(sub, lineItem, at)
			if err != nil {
				return err
			}
		}
		if !added.Overlaps(period.Start, period.End) {
			continue
		}

		total := decimal.Zero
		for _, a := range onLine {
			if a.Coupon != nil && a.Coupon.Type == types.CouponTypePercentage && a.Overlaps(period.Start, period.End) {
				total = total.Add(lo.FromPtr(a.Coupon.PercentageOff))
			}
		}
		if total.GreaterThan(decimal.NewFromInt(100)) {
			return ierr.NewError("coupons on this charge add up to more than 100%").
				WithHintf("Coupons on this charge add up to %s%%. The maximum is 100%%.", total.String()).
				WithReportableDetails(map[string]interface{}{
					"coupon_id":                 added.CouponID,
					"subscription_line_item_id": lo.FromPtr(added.SubscriptionLineItemID),
				}).
				Mark(ierr.ErrValidation)
		}
	}
	return nil
}

// ResolveCouponRefs validates coupon inputs and fans them out to one ref per target line item.
// Association IDs are pre-generated; redemptions are not incremented here.
func (s *couponAssociationService) ResolveCouponRefs(ctx context.Context, sub *subscription.Subscription, inputs []dto.SubscriptionCouponInput, defaultStart time.Time, targetLineItems []*subscription.SubscriptionLineItem) ([]types.CouponRef, error) {
	var refs []types.CouponRef
	attachedByLineID := make(map[string][]*coupon_association.CouponAssociation)
	for _, input := range inputs {
		if err := input.Validate(); err != nil {
			return nil, err
		}
		c, err := s.CouponRepo.GetByCode(ctx, input.CouponCode)
		if err != nil {
			return nil, err
		}

		lineItems := targetLineItems
		if input.PriceID != nil {
			lineItem, ok := lo.Find(targetLineItems, func(li *subscription.SubscriptionLineItem) bool { return li.PriceID == *input.PriceID })
			if !ok {
				return nil, ierr.NewError("coupon price_id does not match any target price").
					WithHint("price_id must be one of the prices being added").
					WithReportableDetails(map[string]interface{}{
						"coupon_code": input.CouponCode,
						"price_id":    *input.PriceID,
					}).
					Mark(ierr.ErrValidation)
			}
			lineItems = []*subscription.SubscriptionLineItem{lineItem}
		}

		for _, li := range lineItems {
			ref := types.CouponRef{
				AssociationID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_COUPON_ASSOCIATION),
				CouponID:      c.ID,
				PriceID:       lo.ToPtr(li.PriceID),
				StartDate:     lo.FromPtrOr(input.StartDate, defaultStart).UTC(),
				EndDate:       input.EndDate,
			}
			association := couponRefAssociation(ref, li)
			association.Coupon = c
			if err := s.validateAssociation(ctx, sub, li, association, attachedByLineID[li.ID]); err != nil {
				return nil, err
			}
			ref.EndDate = association.EndDate
			attachedByLineID[li.ID] = append(attachedByLineID[li.ID], association)
			refs = append(refs, ref)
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
