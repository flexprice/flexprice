package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/coupon"
	"github.com/flexprice/flexprice/internal/domain/coupon_application"
	"github.com/flexprice/flexprice/internal/domain/coupon_association"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

// CouponCalculationResult holds the result of applying coupons to an invoice
type CouponCalculationResult struct {
	TotalDiscountAmount          decimal.Decimal
	TotalInvoiceLineItemDiscount decimal.Decimal
	TotalInvoiceLevelDiscount    decimal.Decimal
	// AppliedCoupons is populated by CalculateCouponsForInvoice so a preview
	// can surface the same per-coupon breakdown a persisted invoice carries.
	// ApplyCouponsToInvoice leaves it nil — its callers read the totals and
	// the persisted rows instead.
	AppliedCoupons []*dto.CouponApplicationResponse
}

type CouponApplicationService interface {
	CreateCouponApplication(ctx context.Context, req dto.CreateCouponApplicationRequest) (*dto.CouponApplicationResponse, error)
	GetCouponApplication(ctx context.Context, id string) (*dto.CouponApplicationResponse, error)
	ApplyCouponsToInvoice(ctx context.Context, req dto.ApplyCouponsToInvoiceRequest) (*CouponCalculationResult, error)

	// CalculateCouponsForInvoice runs the same discount computation as
	// ApplyCouponsToInvoice and stops before any persistence: nothing is
	// written, no redemption is counted. It exists for invoice previews,
	// which must show the discounts a real invoice would carry without
	// consuming the coupon. Line-item discounts are still set on the passed
	// invoice's in-memory line items.
	CalculateCouponsForInvoice(ctx context.Context, req dto.ApplyCouponsToInvoiceRequest) (*CouponCalculationResult, error)
}

type couponApplicationService struct {
	ServiceParams
}

func NewCouponApplicationService(
	params ServiceParams,
) CouponApplicationService {
	return &couponApplicationService{
		ServiceParams: params,
	}
}

func (s *couponApplicationService) CreateCouponApplication(ctx context.Context, req dto.CreateCouponApplicationRequest) (*dto.CouponApplicationResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	var response *dto.CouponApplicationResponse

	// Use transaction for atomic operations
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		baseModel := types.GetDefaultBaseModel(txCtx)
		ca := &coupon_application.CouponApplication{
			ID:                  types.GenerateUUIDWithPrefix(types.UUID_PREFIX_COUPON_APPLICATION),
			CouponID:            req.CouponID,
			CouponAssociationID: req.CouponAssociationID,
			InvoiceID:           req.InvoiceID,
			InvoiceLineItemID:   req.InvoiceLineItemID,
			SubscriptionID:      req.SubscriptionID,
			AppliedAt:           clock.Now(),
			OriginalPrice:       req.OriginalPrice,
			FinalPrice:          req.FinalPrice,
			DiscountedAmount:    req.DiscountedAmount,
			DiscountType:        req.DiscountType,
			DiscountPercentage:  req.DiscountPercentage,
			Currency:            req.Currency,
			CouponSnapshot:      req.CouponSnapshot,
			Metadata:            req.Metadata,
			BaseModel:           baseModel,
			EnvironmentID:       types.GetEnvironmentID(txCtx),
		}

		if err := s.CouponApplicationRepo.Create(txCtx, ca); err != nil {
			return ierr.WithError(err).
				WithHint("Failed to create coupon application").
				Mark(ierr.ErrInternal)
		}

		response = &dto.CouponApplicationResponse{
			CouponApplication: ca,
		}
		return nil
	})

	if err != nil {
		return nil, err
	}

	return response, nil
}

// GetCouponApplication retrieves a coupon application by ID
func (s *couponApplicationService) GetCouponApplication(ctx context.Context, id string) (*dto.CouponApplicationResponse, error) {
	ca, err := s.CouponApplicationRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	return &dto.CouponApplicationResponse{
		CouponApplication: ca,
	}, nil
}

// discountedLineItems returns the charges a line coupon discounts: those of its line that its dates
// cover, or only the first covered period's when it applies once.
// e.g. a monthly line billed quarterly with a coupon from 1 Feb → the Feb and Mar charges.
func discountedLineItems(inv *invoice.Invoice, lineItemCoupon dto.InvoiceLineItemCoupon, c *coupon.Coupon) []*invoice.InvoiceLineItem {
	association := lineItemCoupon.Association

	var covered []*invoice.InvoiceLineItem
	for _, li := range inv.LineItems {
		// One-off charges and old drafts carry no subscription line, so they match by price.
		sameLine := lo.FromPtr(li.PriceID) == lineItemCoupon.LineItemID
		if li.SubscriptionLineItemID != nil && lineItemCoupon.SubscriptionLineItemID != nil {
			sameLine = *li.SubscriptionLineItemID == *lineItemCoupon.SubscriptionLineItemID
		}
		if !sameLine || !li.Amount.IsPositive() {
			continue
		}
		// A charge added through the API may have no dates of its own; it then runs for the invoice's period.
		start, end := lo.CoalesceOrEmpty(li.PeriodStart, inv.PeriodStart), lo.CoalesceOrEmpty(li.PeriodEnd, inv.PeriodEnd)
		if association == nil || association.Overlaps(lo.FromPtr(start), lo.FromPtr(end)) {
			covered = append(covered, li)
		}
	}

	// A one-off invoice's coupon has no dates and discounts a single charge.
	if association == nil {
		return covered[max(len(covered)-1, 0):]
	}
	if c.Cadence != types.CouponCadenceOnce || len(covered) == 0 {
		return covered
	}
	first := lo.MinBy(covered, func(a, b *invoice.InvoiceLineItem) bool {
		return lo.FromPtr(a.PeriodStart).Before(lo.FromPtr(b.PeriodStart))
	})
	return lo.Filter(covered, func(li *invoice.InvoiceLineItem, _ int) bool {
		return lo.FromPtr(li.PeriodStart).Equal(lo.FromPtr(first.PeriodStart))
	})
}

// couponPreparation is the outcome of the pure computation phase: the totals,
// the entities that would be persisted, and the coupons keyed by id (needed by
// the persistence phase for redemption limits).
type couponPreparation struct {
	appliedCoupons            []*dto.CouponApplicationResponse
	couponsByID               map[string]*coupon.Coupon
	totalLineItemDiscount     decimal.Decimal
	totalInvoiceLevelDiscount decimal.Decimal
}

// CalculateCouponsForInvoice computes the discounts without writing anything.
// See the interface for why previews need this.
func (s *couponApplicationService) CalculateCouponsForInvoice(ctx context.Context, req dto.ApplyCouponsToInvoiceRequest) (*CouponCalculationResult, error) {
	prep, err := s.prepareCouponApplications(ctx, req)
	if err != nil {
		return nil, err
	}
	return &CouponCalculationResult{
		TotalDiscountAmount:          prep.totalLineItemDiscount.Add(prep.totalInvoiceLevelDiscount),
		TotalInvoiceLineItemDiscount: prep.totalLineItemDiscount,
		TotalInvoiceLevelDiscount:    prep.totalInvoiceLevelDiscount,
		AppliedCoupons:               prep.appliedCoupons,
	}, nil
}

// prepareCouponApplications runs the computation shared by
// ApplyCouponsToInvoice and CalculateCouponsForInvoice. It writes nothing; the
// only mutation is LineItemDiscount on the passed invoice's in-memory line
// items, which both callers rely on.
func (s *couponApplicationService) prepareCouponApplications(ctx context.Context, req dto.ApplyCouponsToInvoiceRequest) (*couponPreparation, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	inv := req.Invoice
	invoiceCoupons := req.InvoiceCoupons
	lineItemCoupons := req.LineItemCoupons

	if len(invoiceCoupons) == 0 && len(lineItemCoupons) == 0 {
		return &couponPreparation{
			couponsByID: make(map[string]*coupon.Coupon),
		}, nil
	}

	s.Logger.Info(ctx, "applying coupons to invoice",
		"invoice_id", inv.ID,
		"invoice_coupon_count", len(invoiceCoupons),
		"line_item_coupon_count", len(lineItemCoupons),
		"original_total", inv.Total)

	prep := &couponPreparation{couponsByID: make(map[string]*coupon.Coupon)}
	for _, lineItemCoupon := range lineItemCoupons {
		c, err := s.usableCoupon(ctx, inv, lineItemCoupon.CouponID, lineItemCoupon.Association)
		if err != nil {
			return nil, err
		}
		if c != nil {
			prep.couponsByID[c.ID] = c
			s.prepareLineItemCoupon(ctx, inv, lineItemCoupon, c, prep)
		}
	}

	// Whole-invoice coupons apply one after another to what the line coupons left.
	// e.g. 10% then ₹50 off ₹1,000 → ₹900 → ₹850.
	remaining := decimal.Zero
	for _, li := range inv.LineItems {
		remaining = remaining.Add(li.Amount.Sub(li.LineItemDiscount))
	}
	for _, invoiceCoupon := range invoiceCoupons {
		if !remaining.IsPositive() {
			break
		}
		c, err := s.usableCoupon(ctx, inv, invoiceCoupon.CouponID, invoiceCoupon.Association)
		if err != nil {
			return nil, err
		}
		if c == nil {
			continue
		}
		prep.couponsByID[c.ID] = c
		discount := c.ApplyDiscount(remaining, inv.Currency).Discount
		prep.totalInvoiceLevelDiscount = prep.totalInvoiceLevelDiscount.Add(discount)
		prep.appliedCoupons = append(prep.appliedCoupons, newCouponApplication(ctx, inv, nil, c, invoiceCoupon.CouponAssociationID, remaining, discount))
		remaining = remaining.Sub(discount)
	}
	return prep, nil
}

// usableCoupon returns the coupon if it still applies to inv, nil otherwise. An attached coupon was
// checked when it was attached, so only whether a once coupon was already used is checked here.
func (s *couponApplicationService) usableCoupon(
	ctx context.Context, inv *invoice.Invoice, couponID string, association *coupon_association.CouponAssociation,
) (*coupon.Coupon, error) {
	var c *coupon.Coupon
	if association != nil {
		c = association.Coupon
	}
	if c == nil {
		var err error
		c, err = s.CouponRepo.Get(ctx, couponID)
		if err != nil {
			return nil, err
		}
	}

	if association == nil {
		if !c.IsValid() {
			return nil, nil
		}
		return c, nil
	}
	if c.Cadence != types.CouponCadenceOnce {
		return c, nil
	}
	used, err := s.usedOnAnotherInvoice(ctx, inv, association)
	if err != nil || used {
		return nil, err
	}
	return c, nil
}

// usedOnAnotherInvoice reports whether an attached coupon already gave a discount on another invoice.
// A voided invoice gives its coupon back, so the invoice replacing it gets the discount again.
func (s *couponApplicationService) usedOnAnotherInvoice(
	ctx context.Context, inv *invoice.Invoice, association *coupon_association.CouponAssociation,
) (bool, error) {
	filter := types.NewNoLimitCouponApplicationFilter()
	filter.SubscriptionIDs = []string{association.SubscriptionID}
	filter.CouponIDs = []string{association.CouponID}
	filter.CouponAssociationIDs = []string{association.ID}
	applications, err := s.CouponApplicationRepo.List(ctx, filter)
	if err != nil {
		return false, err
	}

	invoiceFilter := types.NewNoLimitInvoiceFilter()
	invoiceFilter.InvoiceStatus = []types.InvoiceStatus{types.InvoiceStatusDraft, types.InvoiceStatusFinalized}
	for _, a := range applications {
		if a.InvoiceID != inv.ID && a.DiscountedAmount.IsPositive() {
			invoiceFilter.InvoiceIDs = append(invoiceFilter.InvoiceIDs, a.InvoiceID)
		}
	}
	if len(invoiceFilter.InvoiceIDs) == 0 {
		return false, nil
	}
	count, err := s.InvoiceRepo.Count(ctx, invoiceFilter)
	return count > 0, err
}

// prepareLineItemCoupon adds one line coupon's discount to each charge it covers.
func (s *couponApplicationService) prepareLineItemCoupon(
	ctx context.Context, inv *invoice.Invoice,
	lineItemCoupon dto.InvoiceLineItemCoupon, c *coupon.Coupon, prep *couponPreparation,
) {
	givenByPeriod := make(map[int64]decimal.Decimal)
	for _, li := range discountedLineItems(inv, lineItemCoupon, c) {
		discount := c.ApplyDiscount(li.Amount, inv.Currency).Discount

		// Usage and its overage are two charges of one period, and a fixed amount is given once a period.
		// e.g. ₹100 off ₹60 of usage and ₹90 of overage → ₹60, then ₹40.
		if c.Type == types.CouponTypeFixed {
			period := lo.FromPtr(li.PeriodStart).Unix()
			amountOff := types.RoundToCurrencyPrecision(*c.AmountOff, inv.Currency)
			discount = decimal.Min(discount, amountOff.Sub(givenByPeriod[period]))
			givenByPeriod[period] = givenByPeriod[period].Add(discount)
		}
		if !discount.IsPositive() {
			continue
		}

		li.LineItemDiscount = li.LineItemDiscount.Add(discount)
		prep.totalLineItemDiscount = prep.totalLineItemDiscount.Add(discount)
		prep.appliedCoupons = append(prep.appliedCoupons, newCouponApplication(ctx, inv, li, c, lineItemCoupon.CouponAssociationID, li.Amount, discount))
	}
}

// newCouponApplication records discount off price, on li or on the whole invoice when li is nil.
func newCouponApplication(
	ctx context.Context, inv *invoice.Invoice, li *invoice.InvoiceLineItem,
	c *coupon.Coupon, associationID *string, price, discount decimal.Decimal,
) *dto.CouponApplicationResponse {
	application := &coupon_application.CouponApplication{
		ID:                  types.GenerateUUIDWithPrefix(types.UUID_PREFIX_COUPON_APPLICATION),
		CouponID:            c.ID,
		CouponAssociationID: lo.FromPtr(associationID),
		InvoiceID:           inv.ID,
		SubscriptionID:      inv.SubscriptionID,
		AppliedAt:           clock.Now(),
		OriginalPrice:       price,
		FinalPrice:          price.Sub(discount),
		DiscountedAmount:    discount,
		DiscountType:        c.Type,
		DiscountPercentage:  c.PercentageOff,
		Currency:            inv.Currency,
		CouponSnapshot: map[string]interface{}{
			"type":           c.Type,
			"amount_off":     c.AmountOff,
			"percentage_off": c.PercentageOff,
			"applied_to":     "invoice",
		},
		BaseModel:     types.GetDefaultBaseModel(ctx),
		EnvironmentID: types.GetEnvironmentID(ctx),
	}
	if li != nil {
		application.InvoiceLineItemID = &li.ID
		application.SubscriptionID = lo.CoalesceOrEmpty(li.SubscriptionID, inv.SubscriptionID)
		application.CouponSnapshot["applied_to"] = "line_item"
		application.CouponSnapshot["line_item_id"] = li.ID
		application.CouponSnapshot["price_id"] = lo.FromPtr(li.PriceID)
	}
	return &dto.CouponApplicationResponse{CouponApplication: application}
}

// ApplyCouponsToInvoice applies both invoice-level and line item-level coupons to an invoice.
// This is the unified method that handles all coupon application logic.
func (s *couponApplicationService) ApplyCouponsToInvoice(ctx context.Context, req dto.ApplyCouponsToInvoiceRequest) (*CouponCalculationResult, error) {
	prep, err := s.prepareCouponApplications(ctx, req)
	if err != nil {
		return nil, err
	}

	inv := req.Invoice
	appliedCoupons := prep.appliedCoupons
	couponsByID := prep.couponsByID
	totalLineItemDiscount := prep.totalLineItemDiscount
	totalInvoiceLevelDiscount := prep.totalInvoiceLevelDiscount

	// Step 3: Apply mutations in transaction (mutations at boundaries)
	// Computation was pure, now we apply the results
	totalDiscountAmount := totalLineItemDiscount.Add(totalInvoiceLevelDiscount)

	err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
		// Idempotency: for every coupon (one-off or subscription-attached), check
		// whether a CouponApplication already exists for this (invoice_id, coupon_id)
		// — protects against ComputeInvoice retries and recomputes (e.g. finalization
		// re-running compute) after a prior pass already persisted applications for
		// this invoice; without this, each recompute would insert duplicate
		// application rows. Deduped by coupon_id so a coupon that appears on both a
		// line item and at invoice level (or twice at line-item level) is checked once.
		seen := make(map[string]bool)
		alreadyPersisted := make(map[string]bool)
		for _, ca := range appliedCoupons {
			couponID := ca.CouponApplication.CouponID
			if seen[couponID] {
				continue
			}
			seen[couponID] = true

			existing, countErr := s.CouponApplicationRepo.Count(txCtx, &types.CouponApplicationFilter{
				QueryFilter: types.NewNoLimitQueryFilter(),
				InvoiceIDs:  []string{inv.ID},
				CouponIDs:   []string{couponID},
			})
			if countErr != nil {
				s.Logger.Error(txCtx, "failed to count existing coupon applications for idempotency",
					"error", countErr,
					"invoice_id", inv.ID,
					"coupon_id", couponID)
				return countErr
			}
			if existing > 0 {
				alreadyPersisted[couponID] = true
				continue
			}

			// Enforce MaxRedemptions for one-off applications (nil CouponAssociationID)
			// only. Subscription-attached coupons are already counted during
			// createCouponAssociation; re-counting them here would multiply
			// redemptions by number of invoices.
			if ca.CouponApplication.CouponAssociationID != "" {
				continue
			}
			if err := s.CouponRepo.IncrementRedemptions(txCtx, couponID, couponsByID[couponID].MaxRedemptions); err != nil {
				s.Logger.Error(txCtx, "failed to increment coupon redemptions",
					"error", err,
					"invoice_id", inv.ID,
					"coupon_id", couponID)
				return err
			}
		}

		// Persist coupon applications. Skip entries whose (invoice_id, coupon_id)
		// already has rows from a prior compute — otherwise a retry/recompute
		// would insert duplicates.
		for _, ca := range appliedCoupons {
			if alreadyPersisted[ca.CouponApplication.CouponID] {
				continue
			}
			if err := s.CouponApplicationRepo.Create(txCtx, ca.CouponApplication); err != nil {
				s.Logger.Error(ctx, "failed to create coupon application",
					"coupon_application_id", ca.CouponApplication.ID,
					"error", err)
				return err
			}
		}

		// Explicitly distribute invoice-level discount (mutating method - name makes it clear)
		if !totalInvoiceLevelDiscount.IsZero() && len(inv.LineItems) > 0 {
			invoiceService := NewInvoiceService(s.ServiceParams)
			if err := invoiceService.DistributeInvoiceLevelDiscount(txCtx, inv.LineItems, totalInvoiceLevelDiscount); err != nil {
				s.Logger.Error(ctx, "failed to distribute invoice-level discount",
					"invoice_id", inv.ID,
					"total_invoice_level_discount", totalInvoiceLevelDiscount,
					"error", err)
				return err
			}
		}

		// Update line items with all discounts
		for _, lineItem := range inv.LineItems {
			if !lineItem.LineItemDiscount.IsZero() || !lineItem.InvoiceLevelDiscount.IsZero() {
				if err := s.InvoiceLineItemRepo.Update(txCtx, lineItem); err != nil {
					s.Logger.Error(ctx, "failed to update line item with discount",
						"line_item_id", lineItem.ID,
						"line_item_discount", lineItem.LineItemDiscount,
						"invoice_level_discount", lineItem.InvoiceLevelDiscount,
						"error", err)
					return err
				}
			}
		}

		return nil
	})

	if err != nil {
		return nil, err
	}

	// Build result after mutations are applied
	result := &CouponCalculationResult{
		TotalDiscountAmount:          totalDiscountAmount,
		TotalInvoiceLineItemDiscount: totalLineItemDiscount,
		TotalInvoiceLevelDiscount:    totalInvoiceLevelDiscount,
	}

	s.Logger.Info(ctx, "completed coupon application to invoice",
		"invoice_id", inv.ID,
		"total_discount", result.TotalDiscountAmount,
		"applied_coupon_count", len(appliedCoupons))

	return result, nil
}
