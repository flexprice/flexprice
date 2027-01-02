package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// recalculateDiscountOnInvoice mutates inv's discount/tax/totals in place. Caller must
// hold the row lock (GetForUpdate) and persist inv afterward.
func (s *invoiceService) recalculateDiscountOnInvoice(ctx context.Context, inv *invoice.Invoice) error {
	if inv.InvoiceStatus != types.InvoiceStatusDraft {
		return ierr.NewError("invoice is not in draft status").
			WithHint("Only draft invoices can have their discount recalculated").
			WithReportableDetails(map[string]interface{}{
				"invoice_id":     inv.ID,
				"current_status": inv.InvoiceStatus,
			}).
			Mark(ierr.ErrValidation)
	}

	if err := s.wipeCouponApplications(ctx, inv); err != nil {
		return err
	}

	return s.recomputeDraftAmounts(ctx, inv, inv)
}

// recomputeDraftAmounts re-derives discount, tax and totals on destinationInvoice from
// sourceInvoice's current coupon associations. Assumes no stale coupon applications,
// which recalculateDiscountOnInvoice wipes first.
func (s *invoiceService) recomputeDraftAmounts(ctx context.Context, sourceInvoice, destinationInvoice *invoice.Invoice) error {
	if destinationInvoice.InvoiceStatus != types.InvoiceStatusDraft {
		return ierr.NewError("invoice is not in draft status").
			WithHint("Only draft invoices can have their discount recalculated").
			WithReportableDetails(map[string]interface{}{
				"invoice_id":     destinationInvoice.ID,
				"current_status": destinationInvoice.InvoiceStatus,
			}).
			Mark(ierr.ErrValidation)
	}

	invoiceCoupons, lineItemCoupons, err := s.resolveCurrentInvoiceCoupons(ctx, sourceInvoice)
	if err != nil {
		return err
	}

	couponApplicationService := NewCouponApplicationService(s.ServiceParams)
	couponResult, err := couponApplicationService.ApplyCouponsToInvoice(ctx, dto.ApplyCouponsToInvoiceRequest{
		Invoice:         destinationInvoice,
		InvoiceCoupons:  invoiceCoupons,
		LineItemCoupons: lineItemCoupons,
	})
	if err != nil {
		return err
	}
	destinationInvoice.TotalDiscount = couponResult.TotalDiscountAmount

	// Tax depends on discount (taxableAmount = Subtotal - TotalDiscount); refresh it via real
	// TaxApplied records rather than TotalTax==0, which a full discount can zero legitimately.
	taxFilter := types.NewNoLimitTaxAppliedFilter()
	taxFilter.EntityType = types.TaxRateEntityTypeInvoice
	taxFilter.EntityID = destinationInvoice.ID
	taxAppliedCount, err := s.TaxAppliedRepo.Count(ctx, taxFilter)
	if err != nil {
		return err
	}
	if taxAppliedCount > 0 {
		if err := s.applyTaxesToInvoice(ctx, destinationInvoice, dto.InvoiceComputeRequest{}); err != nil {
			return err
		}
	}

	destinationInvoice.Subtotal = decimal.Max(destinationInvoice.Subtotal, decimal.Zero)
	destinationInvoice.Total = decimal.Max(destinationInvoice.Subtotal.Sub(destinationInvoice.TotalPrepaidCreditsApplied).Sub(destinationInvoice.TotalDiscount).Add(destinationInvoice.TotalTax), decimal.Zero)
	destinationInvoice.AmountDue = destinationInvoice.Total
	destinationInvoice.AmountRemaining = decimal.Max(destinationInvoice.AmountDue.Sub(destinationInvoice.AmountPaid), decimal.Zero)

	s.Logger.Info(ctx, "recalculated discount on invoice",
		"invoice_id", destinationInvoice.ID, "total_discount", destinationInvoice.TotalDiscount, "new_total", destinationInvoice.Total)

	return nil
}

// wipeCouponApplications deletes existing CouponApplication rows and persists a zeroed
// discount reset — ApplyCouponsToInvoice only adds to these fields, never resets them.
func (s *invoiceService) wipeCouponApplications(ctx context.Context, inv *invoice.Invoice) error {
	filter := types.NewNoLimitCouponApplicationFilter()
	filter.InvoiceIDs = []string{inv.ID}
	existing, err := s.CouponApplicationRepo.List(ctx, filter)
	if err != nil {
		return ierr.WithError(err).WithHint("failed to list existing coupon applications").Mark(ierr.ErrDatabase)
	}

	for _, app := range existing {
		if err := s.CouponApplicationRepo.Delete(ctx, app.ID); err != nil {
			return ierr.WithError(err).WithHint("failed to delete existing coupon application").Mark(ierr.ErrDatabase)
		}
	}

	for _, li := range inv.LineItems {
		li.LineItemDiscount = decimal.Zero
		li.InvoiceLevelDiscount = decimal.Zero
		if err := s.InvoiceLineItemRepo.Update(ctx, li); err != nil {
			return ierr.WithError(err).WithHint("failed to reset line item discount").Mark(ierr.ErrDatabase)
		}
	}

	return nil
}

// resolveCurrentInvoiceCoupons resolves coupons currently standing against this invoice's
// subscription and its grouped children.
func (s *invoiceService) resolveCurrentInvoiceCoupons(ctx context.Context, inv *invoice.Invoice) ([]dto.InvoiceCoupon, []dto.InvoiceLineItemCoupon, error) {
	if inv.SubscriptionID == nil || inv.PeriodStart == nil || inv.PeriodEnd == nil {
		return nil, nil, nil
	}

	sub, _, err := s.SubRepo.GetWithLineItems(ctx, *inv.SubscriptionID)
	if err != nil {
		return nil, nil, err
	}

	children, err := getGroupedInvoicingChildren(ctx, s.ServiceParams, sub, true)
	if err != nil {
		return nil, nil, err
	}

	subs := append([]*subscription.Subscription{sub}, children...)
	billsNextCycle := false
	for _, li := range inv.LineItems {
		own := lo.FromPtrOr(li.SubscriptionID, sub.ID) == sub.ID
		if own && li.SubscriptionLineItemID != nil && li.PeriodStart != nil && !li.PeriodStart.Before(*inv.PeriodEnd) {
			billsNextCycle = true
			break
		}
	}
	return selectInvoiceCoupons(ctx, s.ServiceParams, subs, *inv.PeriodStart, *inv.PeriodEnd, billsNextCycle)
}
