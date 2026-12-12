package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/coupon"
	"github.com/flexprice/flexprice/internal/domain/coupon_application"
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

func resolveInvoiceLineItemToBeDiscounted(
	lineItemCoupon dto.InvoiceLineItemCoupon,
	subsLineItemIdMap map[string]*invoice.InvoiceLineItem,
	priceIdMap map[string]*invoice.InvoiceLineItem,
) (*invoice.InvoiceLineItem, bool) {
	if sliID := lo.FromPtr(lineItemCoupon.SubscriptionLineItemID); sliID != "" {
		if target, ok := subsLineItemIdMap[sliID]; ok {
			return target, ok
		}
	}

	target, ok := priceIdMap[lineItemCoupon.LineItemID]
	return target, ok
}

// couponPreparation is the outcome of the pure computation phase: the totals,
// the entities that would be persisted, and the coupons keyed by id (needed by
// the persistence phase for redemption limits).
type couponPreparation struct {
	appliedCoupons                 []*dto.CouponApplicationResponse
	lineItemCouponApplications     []*coupon_application.CouponApplication
	invoiceLevelCouponApplications []*coupon_application.CouponApplication
	couponsMap                     map[string]*coupon.Coupon
	totalLineItemDiscount          decimal.Decimal
	totalInvoiceLevelDiscount      decimal.Decimal
}

// CalculateCouponsForInvoice computes the discounts without writing anything.
// See the interface for why previews need this.
func (s *couponApplicationService) CalculateCouponsForInvoice(ctx context.Context, req dto.ApplyCouponsToInvoiceRequest) (*CouponCalculationResult, error) {
	return s.calculateCouponsForInvoice(ctx, req, nil)
}

func (s *couponApplicationService) calculateCouponsForInvoice(
	ctx context.Context,
	req dto.ApplyCouponsToInvoiceRequest,
	renewalCouponAssociations map[string]bool,
) (*CouponCalculationResult, error) {
	prep, err := s.prepareCouponApplications(ctx, req, renewalCouponAssociations)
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
func (s *couponApplicationService) prepareCouponApplications(
	ctx context.Context,
	req dto.ApplyCouponsToInvoiceRequest,
	renewalCouponAssociations map[string]bool,
) (*couponPreparation, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	inv := req.Invoice
	invoiceCoupons := req.InvoiceCoupons
	lineItemCoupons := req.LineItemCoupons

	if len(invoiceCoupons) == 0 && len(lineItemCoupons) == 0 {
		return &couponPreparation{
			couponsMap:                make(map[string]*coupon.Coupon),
			totalLineItemDiscount:     decimal.Zero,
			totalInvoiceLevelDiscount: decimal.Zero,
		}, nil
	}

	s.Logger.Info(ctx, "applying coupons to invoice",
		"invoice_id", inv.ID,
		"invoice_coupon_count", len(invoiceCoupons),
		"line_item_coupon_count", len(lineItemCoupons),
		"original_total", inv.Total)

	// Step 1: Fetch all coupons upfront before transaction (fail fast if any missing)
	couponIDs := make([]string, 0, len(invoiceCoupons)+len(lineItemCoupons))
	for _, ic := range invoiceCoupons {
		couponIDs = append(couponIDs, ic.CouponID)
	}
	for _, lic := range lineItemCoupons {
		couponIDs = append(couponIDs, lic.CouponID)
	}

	couponsMap := make(map[string]*coupon.Coupon)
	couponFilter := types.NewNoLimitCouponFilter()
	couponFilter.CouponIDs = couponIDs
	coupons, err := s.CouponRepo.List(ctx, couponFilter)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to fetch coupons").
			Mark(ierr.ErrDatabase)
	}

	for _, c := range coupons {
		couponsMap[c.ID] = c
	}

	// Validate all coupons exist - fail fast if any missing
	for _, couponID := range couponIDs {
		if _, exists := couponsMap[couponID]; !exists {
			return nil, ierr.NewError("one or more coupons not found").
				WithHint("Coupons must exist before applying to invoice").
				WithReportableDetails(map[string]interface{}{
					"missing_coupon_id": couponID,
				}).
				Mark(ierr.ErrNotFound)
		}
	}

	// Step 2: Prepare all data outside transaction (calculations, validations, entity building)
	// This is a pure function - we do NOT mutate inv or inv.LineItems
	couponService := NewCouponService(s.ServiceParams)
	calculateDiscount := func(c *coupon.Coupon, associationID *string, amount decimal.Decimal) (*dto.DiscountResult, error) {
		discountReq := dto.ApplyDiscountRequest{CouponID: c.ID, OriginalPrice: amount, Currency: inv.Currency}
		if !renewalCouponAssociations[lo.FromPtr(associationID)] {
			return couponService.ApplyDiscount(ctx, discountReq)
		}
		if err := discountReq.Validate(); err != nil {
			return nil, err
		}
		// This association already redeemed the coupon for the period being repriced.
		discount := c.ApplyDiscount(amount, inv.Currency)
		return &dto.DiscountResult{Discount: discount.Discount, FinalPrice: discount.FinalPrice}, nil
	}
	totalLineItemDiscount := decimal.Zero
	totalInvoiceLevelDiscount := decimal.Zero
	appliedCoupons := make([]*dto.CouponApplicationResponse, 0)
	lineItemCouponApplications := make([]*coupon_application.CouponApplication, 0)
	invoiceLevelCouponApplications := make([]*coupon_application.CouponApplication, 0)

	subsLineItemIdMap := make(map[string]*invoice.InvoiceLineItem)
	priceIdMap := make(map[string]*invoice.InvoiceLineItem)
	for _, li := range inv.LineItems {
		if li.SubscriptionLineItemID != nil {
			subsLineItemIdMap[lo.FromPtr(li.SubscriptionLineItemID)] = li
		}
		if li.PriceID != nil {
			priceIdMap[lo.FromPtr(li.PriceID)] = li
		}
	}

	// Process line item coupons (mutate line items directly since we'll persist them in DB)
	for _, lineItemCoupon := range lineItemCoupons {
		targetLineItem, exists := resolveInvoiceLineItemToBeDiscounted(lineItemCoupon, subsLineItemIdMap, priceIdMap)
		if !exists {
			s.Logger.Info(ctx, "line item not found for coupon, skipping",
				"subscription_line_item_id", lo.FromPtr(lineItemCoupon.SubscriptionLineItemID),
				"price_id", lineItemCoupon.LineItemID,
				"coupon_id", lineItemCoupon.CouponID)
			continue
		}

		// Coupon already validated to exist in map
		coupon := couponsMap[lineItemCoupon.CouponID]

		discountResult, err := calculateDiscount(coupon, lineItemCoupon.CouponAssociationID, targetLineItem.Amount)
		if err != nil {
			s.Logger.Info(ctx, "failed to apply line item coupon, skipping",
				"coupon_id", lineItemCoupon.CouponID,
				"error", err)
			continue
		}

		// Mutate line item directly since we'll persist it in DB anyway
		targetLineItem.LineItemDiscount = targetLineItem.LineItemDiscount.Add(discountResult.Discount)
		totalLineItemDiscount = totalLineItemDiscount.Add(discountResult.Discount)

		// Build coupon application entity (for persistence by caller)
		couponAssociationID := ""
		if lineItemCoupon.CouponAssociationID != nil {
			couponAssociationID = *lineItemCoupon.CouponAssociationID
		}
		ca := &coupon_application.CouponApplication{
			ID:                  types.GenerateUUIDWithPrefix(types.UUID_PREFIX_COUPON_APPLICATION),
			CouponID:            lineItemCoupon.CouponID,
			CouponAssociationID: couponAssociationID,
			InvoiceID:           inv.ID,
			InvoiceLineItemID:   &targetLineItem.ID,
			SubscriptionID:      lo.CoalesceOrEmpty(targetLineItem.SubscriptionID, inv.SubscriptionID),
			AppliedAt:           clock.Now(),
			OriginalPrice:       targetLineItem.Amount,
			FinalPrice:          discountResult.FinalPrice,
			DiscountedAmount:    discountResult.Discount,
			DiscountType:        coupon.Type,
			DiscountPercentage:  coupon.PercentageOff,
			Currency:            inv.Currency,
			CouponSnapshot: map[string]interface{}{
				"type":           coupon.Type,
				"amount_off":     coupon.AmountOff,
				"percentage_off": coupon.PercentageOff,
				"applied_to":     "line_item",
				"line_item_id":   targetLineItem.ID,
				"price_id":       lineItemCoupon.LineItemID,
			},
			BaseModel:     types.GetDefaultBaseModel(ctx),
			EnvironmentID: types.GetEnvironmentID(ctx),
		}

		lineItemCouponApplications = append(lineItemCouponApplications, ca)
		appliedCoupons = append(appliedCoupons, &dto.CouponApplicationResponse{
			CouponApplication: ca,
		})

		s.Logger.Debug(ctx, "prepared line item coupon application",
			"line_item_id", targetLineItem.ID,
			"price_id", lineItemCoupon.LineItemID,
			"coupon_id", lineItemCoupon.CouponID,
			"original_amount", targetLineItem.Amount,
			"discount", discountResult.Discount,
			"accumulated_discount", targetLineItem.LineItemDiscount,
			"final_price", discountResult.FinalPrice)
	}

	// Calculate subtotal after line item discounts
	// This is the base for invoice-level discounts
	subtotalAfterLineItemDiscounts := decimal.Zero
	for _, lineItem := range inv.LineItems {
		amountAfterLineItemDiscount := lineItem.Amount.Sub(lineItem.LineItemDiscount)
		subtotalAfterLineItemDiscounts = subtotalAfterLineItemDiscounts.Add(amountAfterLineItemDiscount)
	}

	// Process invoice-level coupons (pure computation - no mutations)
	// Apply sequentially to subtotal after line item discounts
	runningSubTotal := subtotalAfterLineItemDiscounts
	for _, invoiceCoupon := range invoiceCoupons {
		// Skip if running subtotal is zero or negative (nothing to discount)
		if runningSubTotal.LessThanOrEqual(decimal.Zero) {
			s.Logger.Info(ctx, "running subtotal is zero or negative, skipping remaining invoice coupons",
				"running_subtotal", runningSubTotal,
				"coupon_id", invoiceCoupon.CouponID)
			break
		}

		// Coupon already validated to exist in map
		coupon := couponsMap[invoiceCoupon.CouponID]

		discountResult, err := calculateDiscount(coupon, invoiceCoupon.CouponAssociationID, runningSubTotal)
		if err != nil {
			s.Logger.Info(ctx, "failed to apply invoice coupon, skipping",
				"coupon_id", invoiceCoupon.CouponID,
				"error", err)
			continue
		}

		totalInvoiceLevelDiscount = totalInvoiceLevelDiscount.Add(discountResult.Discount)
		runningSubTotal = discountResult.FinalPrice

		// Build coupon application entity (for persistence by caller)
		couponAssociationID := ""
		if invoiceCoupon.CouponAssociationID != nil {
			couponAssociationID = *invoiceCoupon.CouponAssociationID
		}
		ca := &coupon_application.CouponApplication{
			ID:                  types.GenerateUUIDWithPrefix(types.UUID_PREFIX_COUPON_APPLICATION),
			CouponID:            invoiceCoupon.CouponID,
			CouponAssociationID: couponAssociationID,
			InvoiceID:           inv.ID,
			SubscriptionID:      inv.SubscriptionID,
			AppliedAt:           clock.Now(),
			OriginalPrice:       runningSubTotal.Add(discountResult.Discount), // Original before this discount
			FinalPrice:          discountResult.FinalPrice,
			DiscountedAmount:    discountResult.Discount,
			DiscountType:        coupon.Type,
			DiscountPercentage:  coupon.PercentageOff,
			Currency:            inv.Currency,
			CouponSnapshot: map[string]interface{}{
				"type":           coupon.Type,
				"amount_off":     coupon.AmountOff,
				"percentage_off": coupon.PercentageOff,
				"applied_to":     "invoice",
			},
			BaseModel:     types.GetDefaultBaseModel(ctx),
			EnvironmentID: types.GetEnvironmentID(ctx),
		}

		invoiceLevelCouponApplications = append(invoiceLevelCouponApplications, ca)
		appliedCoupons = append(appliedCoupons, &dto.CouponApplicationResponse{
			CouponApplication: ca,
		})

		s.Logger.Debug(ctx, "prepared invoice coupon application",
			"coupon_id", invoiceCoupon.CouponID,
			"original_subtotal", runningSubTotal.Add(discountResult.Discount),
			"discount", discountResult.Discount,
			"final_subtotal", discountResult.FinalPrice)
	}

	return &couponPreparation{
		appliedCoupons:                 appliedCoupons,
		lineItemCouponApplications:     lineItemCouponApplications,
		invoiceLevelCouponApplications: invoiceLevelCouponApplications,
		couponsMap:                     couponsMap,
		totalLineItemDiscount:          totalLineItemDiscount,
		totalInvoiceLevelDiscount:      totalInvoiceLevelDiscount,
	}, nil
}

// ApplyCouponsToInvoice applies both invoice-level and line item-level coupons to an invoice.
// This is the unified method that handles all coupon application logic.
// CouponService.ApplyDiscount() handles all validation and calculation.
func (s *couponApplicationService) ApplyCouponsToInvoice(ctx context.Context, req dto.ApplyCouponsToInvoiceRequest) (*CouponCalculationResult, error) {
	prep, err := s.prepareCouponApplications(ctx, req, nil)
	if err != nil {
		return nil, err
	}

	inv := req.Invoice
	appliedCoupons := prep.appliedCoupons
	couponsMap := prep.couponsMap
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
			if err := s.CouponRepo.IncrementRedemptions(txCtx, couponID, couponsMap[couponID].MaxRedemptions); err != nil {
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
