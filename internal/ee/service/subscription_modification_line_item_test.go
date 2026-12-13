package service

import (
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// createRepricableFixedPrice adds the billing period count that createFixedPrice omits;
// minting an override price validates the full CreatePriceRequest.
func (s *SubscriptionModificationServiceSuite) createRepricableFixedPrice(amount decimal.Decimal) *price.Price {
	p := s.createFixedPrice(amount, types.InvoiceCadenceAdvance)
	p.BillingPeriodCount = 1
	s.Require().NoError(s.GetStores().PriceRepo.Update(s.GetContext(), p, false))
	return p
}

func (s *SubscriptionModificationServiceSuite) lineItemChangeRequest(
	lineItemID string,
	quantity *decimal.Decimal,
	amount *decimal.Decimal,
	effectiveDate time.Time,
) dto.ExecuteSubscriptionModifyRequest {
	return dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeLineItemChange,
		LineItemChangeParams: &dto.SubModifyLineItemChangeRequest{
			LineItems: []dto.LineItemChange{
				{ID: lineItemID, Quantity: quantity, Amount: amount, EffectiveDate: &effectiveDate},
			},
		},
	}
}

// proratedDelta mirrors the second-based coefficient the calculator applies.
func proratedDelta(periodStart, periodEnd, effectiveDate time.Time, delta decimal.Decimal) decimal.Decimal {
	end := periodEnd.Add(-time.Second)
	remaining := end.Sub(effectiveDate).Seconds()
	if remaining < 0 {
		remaining = 0
	}
	coeff := decimal.NewFromFloat(remaining / end.Sub(periodStart).Seconds())
	return delta.Mul(coeff)
}

func (s *SubscriptionModificationServiceSuite) TestExecuteLineItemChange_PriceChange() {
	type tc struct {
		name              string
		oldAmount         decimal.Decimal
		newAmount         decimal.Decimal
		quantity          decimal.Decimal
		wantInvoiceAction dto.ChangedInvoiceAction
	}
	cases := []tc{
		{
			name:              "price_increase_charges",
			oldAmount:         decimal.NewFromInt(10),
			newAmount:         decimal.NewFromInt(20),
			quantity:          decimal.NewFromInt(2),
			wantInvoiceAction: dto.ChangedInvoiceActionCreated,
		},
		{
			name:              "price_decrease_credits",
			oldAmount:         decimal.NewFromInt(20),
			newAmount:         decimal.NewFromInt(10),
			quantity:          decimal.NewFromInt(1),
			wantInvoiceAction: dto.ChangedInvoiceActionWalletCredit,
		},
	}

	for _, tc := range cases {
		s.Run(tc.name, func() {
			ctx := s.GetContext()
			periodStart := s.GetNow()
			periodEnd := periodStart.AddDate(0, 1, 0)
			effectiveDate := periodStart.AddDate(0, 0, 15)

			cust := s.createCustomer("lic-" + tc.name)
			sub := s.createActiveSub(cust.ID)
			oldPrice := s.createRepricableFixedPrice(tc.oldAmount)
			li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, tc.quantity, types.InvoiceCadenceAdvance, oldPrice.ID)

			resp, err := s.service.Execute(ctx, sub.ID,
				s.lineItemChangeRequest(li.ID, nil, lo.ToPtr(tc.newAmount), effectiveDate))
			s.Require().NoError(err)
			s.Require().Len(resp.ChangedResources.LineItems, 2)

			ended, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, li.ID)
			s.Require().NoError(err)
			s.Equal(effectiveDate, ended.EndDate, "predecessor must end at effective_date")

			successorID := lo.FromPtr(ended.SuccessorLineItemID)
			s.Require().NotEmpty(successorID, "predecessor must point at its successor")

			created, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, successorID)
			s.Require().NoError(err)
			s.Equal(li.ID, lo.FromPtr(created.PredecessorLineItemID))
			s.Equal(effectiveDate, created.StartDate)
			s.Equal(tc.quantity, created.Quantity, "quantity is carried over when only the price changes")

			s.NotEqual(oldPrice.ID, created.PriceID, "successor must carry a new override price")
			newPrice, err := s.GetStores().PriceRepo.Get(ctx, created.PriceID)
			s.Require().NoError(err)
			s.Equal(tc.newAmount, newPrice.Amount)
			s.Equal(types.PRICE_ENTITY_TYPE_SUBSCRIPTION, newPrice.EntityType)
			s.Equal(sub.ID, newPrice.EntityID)

			s.Require().Len(resp.ChangedResources.Invoices, 1)
			got := resp.ChangedResources.Invoices[0]
			s.Equal(tc.wantInvoiceAction, got.Action)

			want := proratedDelta(periodStart, periodEnd, effectiveDate,
				tc.newAmount.Sub(tc.oldAmount).Mul(tc.quantity)).Abs()
			tolerance := decimal.NewFromFloat(0.01)

			if tc.wantInvoiceAction == dto.ChangedInvoiceActionCreated {
				inv, fetchErr := s.GetStores().InvoiceRepo.Get(ctx, got.ID)
				s.Require().NoError(fetchErr)
				s.True(inv.AmountDue.Sub(want).Abs().LessThanOrEqual(tolerance),
					"charge %s should be ≈ %s", inv.AmountDue, want)
				return
			}

			s.Require().NotNil(got.WalletTransaction)
			s.True(got.WalletTransaction.Amount.Sub(want).Abs().LessThanOrEqual(tolerance),
				"credit %s should be ≈ %s", got.WalletTransaction.Amount, want)
		})
	}
}

func (s *SubscriptionModificationServiceSuite) TestExecuteLineItemChange_QuantityAndPriceTogether() {
	ctx := s.GetContext()
	periodStart := s.GetNow()
	periodEnd := periodStart.AddDate(0, 1, 0)
	effectiveDate := periodStart.AddDate(0, 0, 10)

	cust := s.createCustomer("lic-combined")
	sub := s.createActiveSub(cust.ID)
	oldPrice := s.createRepricableFixedPrice(decimal.NewFromInt(10))
	li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(2), types.InvoiceCadenceAdvance, oldPrice.ID)

	newQty, newAmount := decimal.NewFromInt(5), decimal.NewFromInt(20)
	resp, err := s.service.Execute(ctx, sub.ID,
		s.lineItemChangeRequest(li.ID, lo.ToPtr(newQty), lo.ToPtr(newAmount), effectiveDate))
	s.Require().NoError(err)

	successorID := resp.ChangedResources.LineItems[1].ID
	created, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, successorID)
	s.Require().NoError(err)
	s.Equal(newQty, created.Quantity)

	newPrice, err := s.GetStores().PriceRepo.Get(ctx, created.PriceID)
	s.Require().NoError(err)
	s.Equal(newAmount, newPrice.Amount)

	// Both sides move: credit 2 × $10, charge 5 × $20.
	want := proratedDelta(periodStart, periodEnd, effectiveDate,
		newAmount.Mul(newQty).Sub(decimal.NewFromInt(10).Mul(decimal.NewFromInt(2))))
	s.Require().Len(resp.ChangedResources.Invoices, 1)
	inv, err := s.GetStores().InvoiceRepo.Get(ctx, resp.ChangedResources.Invoices[0].ID)
	s.Require().NoError(err)
	s.True(inv.AmountDue.Sub(want).Abs().LessThanOrEqual(decimal.NewFromFloat(0.01)),
		"charge %s should be ≈ %s", inv.AmountDue, want)
}

// A preview must not mint the override price or touch the line items.
func (s *SubscriptionModificationServiceSuite) TestPreviewLineItemChange_WritesNothing() {
	ctx := s.GetContext()
	periodStart := s.GetNow()
	effectiveDate := periodStart.AddDate(0, 0, 15)

	cust := s.createCustomer("lic-preview")
	sub := s.createActiveSub(cust.ID)
	oldPrice := s.createRepricableFixedPrice(decimal.NewFromInt(20))
	li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, oldPrice.ID)

	pricesBefore, err := s.GetStores().PriceRepo.List(ctx, types.NewNoLimitPriceFilter())
	s.Require().NoError(err)

	resp, err := s.service.Preview(ctx, sub.ID,
		s.lineItemChangeRequest(li.ID, nil, lo.ToPtr(decimal.NewFromInt(40)), effectiveDate))
	s.Require().NoError(err)
	s.Require().Len(resp.ChangedResources.LineItems, 2)
	s.Require().Len(resp.ChangedResources.Invoices, 1)
	s.Equal(dto.ChangedInvoiceStatusPreview, resp.ChangedResources.Invoices[0].Status)

	pricesAfter, err := s.GetStores().PriceRepo.List(ctx, types.NewNoLimitPriceFilter())
	s.Require().NoError(err)
	s.Len(pricesAfter, len(pricesBefore), "preview must not persist an override price")

	unchanged, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, li.ID)
	s.Require().NoError(err)
	s.True(unchanged.EndDate.IsZero(), "preview must not end the line item")
	s.Equal(oldPrice.ID, unchanged.PriceID)
}

// Gates the Phase 5 deletion: a quantity-only change must net the same through both pipelines.
func (s *SubscriptionModificationServiceSuite) TestLineItemChange_QuantityParityWithQuantityChange() {
	ctx := s.GetContext()
	periodStart := s.GetNow()
	effectiveDate := periodStart.AddDate(0, 0, 12)
	amount := decimal.NewFromInt(30)
	oldQty, newQty := decimal.NewFromInt(2), decimal.NewFromInt(5)

	run := func(name string, req func(lineItemID string) dto.ExecuteSubscriptionModifyRequest) decimal.Decimal {
		cust := s.createCustomer("lic-parity-" + name)
		sub := s.createActiveSub(cust.ID)
		p := s.createFixedPrice(amount, types.InvoiceCadenceAdvance)
		li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, oldQty, types.InvoiceCadenceAdvance, p.ID)

		resp, err := s.service.Execute(ctx, sub.ID, req(li.ID))
		s.Require().NoError(err)
		s.Require().Len(resp.ChangedResources.Invoices, 1)

		inv, err := s.GetStores().InvoiceRepo.Get(ctx, resp.ChangedResources.Invoices[0].ID)
		s.Require().NoError(err)
		return inv.AmountDue
	}

	old := run("old", func(lineItemID string) dto.ExecuteSubscriptionModifyRequest {
		return dto.ExecuteSubscriptionModifyRequest{
			Type: dto.SubscriptionModifyTypeQuantityChange,
			QuantityChangeParams: &dto.SubModifyQuantityChangeRequest{
				LineItems: []dto.LineItemQuantityChange{
					{ID: lineItemID, Quantity: newQty, EffectiveDate: &effectiveDate},
				},
			},
		}
	})

	fresh := run("new", func(lineItemID string) dto.ExecuteSubscriptionModifyRequest {
		return s.lineItemChangeRequest(lineItemID, lo.ToPtr(newQty), nil, effectiveDate)
	})

	s.True(old.Sub(fresh).Abs().LessThanOrEqual(decimal.NewFromFloat(0.01)),
		"quantity_change charged %s but line_item_change charged %s", old, fresh)
}

func (s *SubscriptionModificationServiceSuite) TestExecuteLineItemChange_RejectsNonFlatFeeReprice() {
	ctx := s.GetContext()
	effectiveDate := s.GetNow().AddDate(0, 0, 5)

	cust := s.createCustomer("lic-tiered")
	sub := s.createActiveSub(cust.ID)

	p := s.createFixedPrice(decimal.NewFromInt(10), types.InvoiceCadenceAdvance)
	p.BillingModel = types.BILLING_MODEL_TIERED
	s.Require().NoError(s.GetStores().PriceRepo.Update(ctx, p, false))

	li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, p.ID)

	_, err := s.service.Execute(ctx, sub.ID,
		s.lineItemChangeRequest(li.ID, nil, lo.ToPtr(decimal.NewFromInt(20)), effectiveDate))
	s.Require().Error(err)
	s.Contains(err.Error(), "billing model")

	// A quantity-only change on the same line item is still allowed.
	_, err = s.service.Execute(ctx, sub.ID,
		s.lineItemChangeRequest(li.ID, lo.ToPtr(decimal.NewFromInt(3)), nil, effectiveDate))
	s.Require().NoError(err)
}

// The checkout session must carry enough to rebuild the change on payment success,
// price included. Asserted on the persisted shape: opening a real session needs a provider.
func (s *SubscriptionModificationServiceSuite) TestLineItemChange_CheckoutParamsCarryThePrice() {
	ctx := s.GetContext()
	effectiveDate := s.GetNow().AddDate(0, 0, 15)

	cust := s.createCustomer("lic-checkout-params")
	sub := s.createActiveSub(cust.ID)
	oldPrice := s.createRepricableFixedPrice(decimal.NewFromInt(10))
	li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, oldPrice.ID)

	impl := s.service.(*subscriptionModificationService)
	request, err := impl.buildLineItemChangeRequest(ctx, sub.ID, &dto.SubModifyLineItemChangeRequest{
		LineItems: []dto.LineItemChange{
			{ID: li.ID, Amount: lo.ToPtr(decimal.NewFromInt(40)), EffectiveDate: &effectiveDate},
		},
	})
	s.Require().NoError(err)

	params := request.toModifySubscriptionParams()
	s.Require().NoError(params.Validate())
	s.Equal(types.ModifySubscriptionTypeLineItemChange, params.ModifyType)
	s.Equal(sub.ID, params.SubscriptionID)
	s.Require().Len(params.LineItemModifications, 1)

	mod := params.LineItemModifications[0]
	s.Equal(li.ID, mod.LineItemID)
	s.Require().NotNil(mod.Amount)
	s.Equal(decimal.NewFromInt(40), *mod.Amount)
	s.Nil(mod.Quantity, "a price-only change leaves quantity unset")
	s.Require().NotNil(mod.EffectiveDate)
	s.Equal(effectiveDate, *mod.EffectiveDate)
}

// A net credit has nothing to collect, so checkout is ignored and the change applies now.
func (s *SubscriptionModificationServiceSuite) TestExecuteLineItemChange_CheckoutIgnoredOnCredit() {
	ctx := s.GetContext()
	effectiveDate := s.GetNow().AddDate(0, 0, 15)

	cust := s.createCustomer("lic-checkout-credit")
	sub := s.createActiveSub(cust.ID)
	oldPrice := s.createRepricableFixedPrice(decimal.NewFromInt(40))
	li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, oldPrice.ID)

	req := s.lineItemChangeRequest(li.ID, nil, lo.ToPtr(decimal.NewFromInt(10)), effectiveDate)
	req.Checkout = s.checkoutParamsRazorpay()

	resp, err := s.service.Execute(ctx, sub.ID, req)
	s.Require().NoError(err)
	s.Nil(resp.CheckoutSession, "checkout must be ignored when the batch nets to a credit")
	s.Require().Len(resp.ChangedResources.Invoices, 1)
	s.Equal(dto.ChangedInvoiceActionWalletCredit, resp.ChangedResources.Invoices[0].Action)

	ended, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, li.ID)
	s.Require().NoError(err)
	s.False(ended.EndDate.IsZero(), "the pay-later path applies the change immediately")
}

// Pay-first must not touch line items or mint the override price before payment lands.
func (s *SubscriptionModificationServiceSuite) TestExecuteLineItemChange_PayFirstDefersApply() {
	ctx := s.GetContext()
	effectiveDate := s.GetNow().AddDate(0, 0, 15)

	cust := s.createCustomer("lic-payfirst-defers")
	sub := s.createActiveSub(cust.ID)
	oldPrice := s.createRepricableFixedPrice(decimal.NewFromInt(10))
	li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, oldPrice.ID)

	pricesBefore, err := s.GetStores().PriceRepo.List(ctx, types.NewNoLimitPriceFilter())
	s.Require().NoError(err)

	req := s.lineItemChangeRequest(li.ID, nil, lo.ToPtr(decimal.NewFromInt(40)), effectiveDate)
	req.Checkout = s.checkoutParamsRazorpay()

	// The provider is unavailable in tests; what matters is that nothing was applied either way.
	_, _ = s.service.Execute(ctx, sub.ID, req)

	unchanged, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, li.ID)
	s.Require().NoError(err)
	s.True(unchanged.EndDate.IsZero(), "line items are applied on payment success, not at checkout")
	s.Equal(oldPrice.ID, unchanged.PriceID)

	pricesAfter, err := s.GetStores().PriceRepo.List(ctx, types.NewNoLimitPriceFilter())
	s.Require().NoError(err)
	s.Len(pricesAfter, len(pricesBefore), "the override price must not be minted before payment")
}

// Replaying the persisted params applies the change, and a duplicate delivery is a no-op.
func (s *SubscriptionModificationServiceSuite) TestLineItemChange_CheckoutReplayIsIdempotent() {
	ctx := s.GetContext()
	effectiveDate := s.GetNow().AddDate(0, 0, 15)

	cust := s.createCustomer("lic-replay")
	sub := s.createActiveSub(cust.ID)
	oldPrice := s.createRepricableFixedPrice(decimal.NewFromInt(10))
	li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, oldPrice.ID)

	impl := s.service.(*subscriptionModificationService)
	params := &types.ModifySubscriptionParams{
		SubscriptionID: sub.ID,
		ModifyType:     types.ModifySubscriptionTypeLineItemChange,
		LineItemModifications: []types.ModifySubscriptionLineItem{
			{LineItemID: li.ID, Amount: lo.ToPtr(decimal.NewFromInt(40)), EffectiveDate: &effectiveDate},
		},
	}

	s.Require().NoError(impl.applyModifySubscriptionParams(ctx, params))

	ended, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, li.ID)
	s.Require().NoError(err)
	s.Equal(effectiveDate, ended.EndDate)
	successorID := lo.FromPtr(ended.SuccessorLineItemID)
	s.Require().NotEmpty(successorID)

	s.Require().NoError(impl.applyModifySubscriptionParams(ctx, params), "duplicate delivery must not error")

	after, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, li.ID)
	s.Require().NoError(err)
	s.Equal(successorID, lo.FromPtr(after.SuccessorLineItemID),
		"duplicate delivery must not create a second successor")
}

// Sessions written before line_item_change existed carry no modify type and must still replay.
func (s *SubscriptionModificationServiceSuite) TestLineItemChange_LegacyParamsReplayAsQuantityChange() {
	ctx := s.GetContext()
	effectiveDate := s.GetNow().AddDate(0, 0, 15)

	cust := s.createCustomer("lic-legacy-replay")
	sub := s.createActiveSub(cust.ID)
	p := s.createFixedPrice(decimal.NewFromInt(10), types.InvoiceCadenceAdvance)
	li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, p.ID)

	impl := s.service.(*subscriptionModificationService)
	s.Require().NoError(impl.applyModifySubscriptionParams(ctx, &types.ModifySubscriptionParams{
		SubscriptionID: sub.ID,
		LineItemModifications: []types.ModifySubscriptionLineItem{
			{LineItemID: li.ID, Quantity: lo.ToPtr(decimal.NewFromInt(4)), EffectiveDate: &effectiveDate},
		},
	}))

	ended, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, li.ID)
	s.Require().NoError(err)
	s.Equal(effectiveDate, ended.EndDate, "an empty modify type must still replay the quantity change")
}

// Two entries for one line item have no defined composition. Before the guard the quote summed
// both deltas while apply silently skipped the second, billing for a change never made.
func (s *SubscriptionModificationServiceSuite) TestLineItemChange_RejectsDuplicateLineItemID() {
	ctx := s.GetContext()
	effectiveDate := s.GetNow().AddDate(0, 0, 10)

	cust := s.createCustomer("lic-dupe")
	sub := s.createActiveSub(cust.ID)
	p := s.createRepricableFixedPrice(decimal.NewFromInt(10))
	li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, p.ID)

	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeLineItemChange,
		LineItemChangeParams: &dto.SubModifyLineItemChangeRequest{
			LineItems: []dto.LineItemChange{
				{ID: li.ID, Amount: lo.ToPtr(decimal.NewFromInt(12)), EffectiveDate: &effectiveDate},
				{ID: li.ID, Amount: lo.ToPtr(decimal.NewFromInt(15)), EffectiveDate: &effectiveDate},
			},
		},
	}

	_, err := s.service.Execute(ctx, sub.ID, req)
	s.Require().Error(err)
	s.Contains(err.Error(), "duplicate line item id")

	// Nothing was billed and the line item is untouched.
	unchanged, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, li.ID)
	s.Require().NoError(err)
	s.True(unchanged.EndDate.IsZero())
	s.Equal(p.ID, unchanged.PriceID)

	_, err = s.service.Preview(ctx, sub.ID, req)
	s.Require().Error(err, "preview must reject the same shape execute does")
}

// A preview quotes a document it never writes; callers tell that apart by the placeholder ID.
func (s *SubscriptionModificationServiceSuite) TestPreviewLineItemChange_CarriesPlaceholderIDs() {
	ctx := s.GetContext()
	effectiveDate := s.GetNow().AddDate(0, 0, 15)

	run := func(name string, oldAmount, newAmount decimal.Decimal) dto.ChangedInvoice {
		cust := s.createCustomer("lic-placeholder-" + name)
		sub := s.createActiveSub(cust.ID)
		p := s.createRepricableFixedPrice(oldAmount)
		li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, p.ID)

		resp, err := s.service.Preview(ctx, sub.ID,
			s.lineItemChangeRequest(li.ID, nil, lo.ToPtr(newAmount), effectiveDate))
		s.Require().NoError(err)
		s.Require().Len(resp.ChangedResources.Invoices, 1)
		return resp.ChangedResources.Invoices[0]
	}

	charge := run("charge", decimal.NewFromInt(20), decimal.NewFromInt(40))
	s.Equal(dto.ChangedInvoiceActionCreated, charge.Action)
	s.Equal(previewInvoiceID, charge.ID)

	credit := run("credit", decimal.NewFromInt(40), decimal.NewFromInt(20))
	s.Equal(dto.ChangedInvoiceActionWalletCredit, credit.Action)
	s.Equal(previewWalletCreditID, credit.ID)
}

// A prorated adjustment is not a period charge; without the label and window the invoice reads
// as a full-price line, since the amount is a delta but the quantity is the priced quantity.
func (s *SubscriptionModificationServiceSuite) TestExecuteLineItemChange_InvoiceLineIsLabelledAsProration() {
	ctx := s.GetContext()
	effectiveDate := s.GetNow().AddDate(0, 0, 15)

	cust := s.createCustomer("lic-label")
	sub := s.createActiveSub(cust.ID)
	p := s.createRepricableFixedPrice(decimal.NewFromInt(20))
	li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, p.ID)

	resp, err := s.service.Execute(ctx, sub.ID,
		s.lineItemChangeRequest(li.ID, nil, lo.ToPtr(decimal.NewFromInt(40)), effectiveDate))
	s.Require().NoError(err)
	s.Require().Len(resp.ChangedResources.Invoices, 1)

	inv, err := s.GetStores().InvoiceRepo.Get(ctx, resp.ChangedResources.Invoices[0].ID)
	s.Require().NoError(err)
	s.Require().Len(inv.LineItems, 1)

	display := lo.FromPtr(inv.LineItems[0].DisplayName)
	s.Contains(display, "Proration charge", "invoice line must say it is a proration: %q", display)
	s.Contains(display, effectiveDate.Format("2 Jan 2006"), "invoice line must carry the window: %q", display)
}

// -----------------------------------------------------------------------------
// coupons on a line item change
// -----------------------------------------------------------------------------

func (s *SubscriptionModificationServiceSuite) couponedLineItemChange(
	lineItemID string,
	quantity decimal.Decimal,
	effectiveDate time.Time,
	coupons ...dto.SubscriptionCouponInput,
) dto.ExecuteSubscriptionModifyRequest {
	req := s.lineItemChangeRequest(lineItemID, lo.ToPtr(quantity), nil, effectiveDate)
	req.LineItemChangeParams.LineItems[0].Coupons = coupons
	return req
}

// The coupon discounts the charge but never the credit, and always lands on the successor.
func (s *SubscriptionModificationServiceSuite) TestExecuteLineItemChange_Coupon() {
	type tc struct {
		name              string
		oldQty, newQty    int64
		wantInvoiceAction dto.ChangedInvoiceAction
	}
	cases := []tc{
		{name: "upgrade_discounts_charge", oldQty: 1, newQty: 3, wantInvoiceAction: dto.ChangedInvoiceActionCreated},
		{name: "downgrade_credit_undiscounted", oldQty: 3, newQty: 1, wantInvoiceAction: dto.ChangedInvoiceActionWalletCredit},
	}

	for _, tc := range cases {
		s.Run(tc.name, func() {
			ctx := s.GetContext()
			periodStart := s.GetNow()
			periodEnd := periodStart.AddDate(0, 1, 0)
			effectiveDate := periodStart.AddDate(0, 0, 15)
			amount := decimal.NewFromInt(30)
			code := "CPN_LIC_" + tc.name

			cust := s.createCustomer("lic-coupon-" + tc.name)
			sub := s.createActiveSub(cust.ID)
			p := s.createFixedPrice(amount, types.InvoiceCadenceAdvance)
			li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(tc.oldQty), types.InvoiceCadenceAdvance, p.ID)
			c := seedPercentCoupon(ctx, s.Require(), s.GetStores(), code, 50, nil)

			resp, err := s.service.Execute(ctx, sub.ID, s.couponedLineItemChange(
				li.ID, decimal.NewFromInt(tc.newQty), effectiveDate, dto.SubscriptionCouponInput{CouponCode: code}))
			s.Require().NoError(err)
			s.Require().Len(resp.ChangedResources.Invoices, 1)
			got := resp.ChangedResources.Invoices[0]
			s.Equal(tc.wantInvoiceAction, got.Action)

			delta := proratedDelta(periodStart, periodEnd, effectiveDate,
				amount.Mul(decimal.NewFromInt(tc.newQty-tc.oldQty))).Abs()
			tolerance := decimal.NewFromFloat(0.01)

			if tc.wantInvoiceAction == dto.ChangedInvoiceActionCreated {
				inv, err := s.GetStores().InvoiceRepo.Get(ctx, got.ID)
				s.Require().NoError(err)
				s.True(inv.Subtotal.Sub(delta).Abs().LessThanOrEqual(tolerance), "subtotal %s ≈ %s", inv.Subtotal, delta)
				s.True(inv.TotalDiscount.Sub(delta.Div(decimal.NewFromInt(2))).Abs().LessThanOrEqual(tolerance),
					"discount %s ≈ half of %s", inv.TotalDiscount, delta)
				s.True(inv.Total.Sub(inv.Subtotal.Sub(inv.TotalDiscount)).Abs().LessThanOrEqual(tolerance),
					"total %s should be subtotal - discount", inv.Total)
				s.True(inv.AmountDue.Equal(inv.Total))
			} else {
				s.Require().NotNil(got.WalletTransaction)
				s.True(got.WalletTransaction.Amount.Sub(delta).Abs().LessThanOrEqual(tolerance),
					"credit %s should be the full undiscounted %s", got.WalletTransaction.Amount, delta)
			}

			ended, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, li.ID)
			s.Require().NoError(err)
			successorID := lo.FromPtr(ended.SuccessorLineItemID)
			s.Require().NotEmpty(successorID)

			associations := subscriptionCouponAssociations(ctx, s.Require(), s.GetStores(), sub.ID)
			s.Require().Len(associations, 1)
			s.Equal(c.ID, associations[0].CouponID)
			s.Equal(successorID, lo.FromPtr(associations[0].SubscriptionLineItemID), "the coupon lands on the new item")
			s.NotEqual(li.ID, lo.FromPtr(associations[0].SubscriptionLineItemID))
			s.Equal(1, couponRedemptions(ctx, s.Require(), s.GetStores(), c.ID))
		})
	}
}

func (s *SubscriptionModificationServiceSuite) TestLineItemChange_Coupon_PriceIDRejected() {
	ctx := s.GetContext()
	effectiveDate := s.GetNow().AddDate(0, 0, 10)

	cust := s.createCustomer("lic-coupon-price-id")
	sub := s.createActiveSub(cust.ID)
	p := s.createFixedPrice(decimal.NewFromInt(30), types.InvoiceCadenceAdvance)
	li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, p.ID)
	seedPercentCoupon(ctx, s.Require(), s.GetStores(), "CPN_LIC_PRICE_ID", 50, nil)

	req := s.couponedLineItemChange(li.ID, decimal.NewFromInt(2), effectiveDate,
		dto.SubscriptionCouponInput{CouponCode: "CPN_LIC_PRICE_ID", PriceID: lo.ToPtr(p.ID)})

	_, err := s.service.Execute(ctx, sub.ID, req)
	s.Require().Error(err)
	s.True(ierr.IsValidation(err), "got %v", err)

	unchanged, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, li.ID)
	s.Require().NoError(err)
	s.True(unchanged.EndDate.IsZero())
	s.Empty(subscriptionCouponAssociations(ctx, s.Require(), s.GetStores(), sub.ID))
}

// The checkout session carries the resolved coupon; replaying it on payment creates the
// association once, under the id the draft was discounted with.
func (s *SubscriptionModificationServiceSuite) TestLineItemChange_Coupon_PayFirstReplayCreatesAssociation() {
	ctx := s.GetContext()
	effectiveDate := s.GetNow().AddDate(0, 0, 15)

	cust := s.createCustomer("lic-coupon-replay")
	sub := s.createActiveSub(cust.ID)
	p := s.createFixedPrice(decimal.NewFromInt(30), types.InvoiceCadenceAdvance)
	li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, p.ID)
	c := seedPercentCoupon(ctx, s.Require(), s.GetStores(), "CPN_LIC_REPLAY", 50, nil)

	impl := s.service.(*subscriptionModificationService)
	request, err := impl.buildLineItemChangeRequest(ctx, sub.ID, &dto.SubModifyLineItemChangeRequest{
		LineItems: []dto.LineItemChange{{
			ID:            li.ID,
			Quantity:      lo.ToPtr(decimal.NewFromInt(3)),
			EffectiveDate: &effectiveDate,
			Coupons:       []dto.SubscriptionCouponInput{{CouponCode: "CPN_LIC_REPLAY"}},
		}},
	})
	s.Require().NoError(err)

	params := request.toModifySubscriptionParams()
	s.Require().Len(params.LineItemModifications, 1)
	s.Require().Len(params.LineItemModifications[0].Coupons, 1)
	ref := params.LineItemModifications[0].Coupons[0]
	s.Zero(couponRedemptions(ctx, s.Require(), s.GetStores(), c.ID), "resolving at quote time redeems nothing")

	s.Require().NoError(impl.applyModifySubscriptionParams(ctx, params))

	ended, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, li.ID)
	s.Require().NoError(err)
	successorID := lo.FromPtr(ended.SuccessorLineItemID)
	s.Require().NotEmpty(successorID)

	association, err := s.GetStores().CouponAssociationRepo.Get(ctx, ref.AssociationID)
	s.Require().NoError(err)
	s.Equal(successorID, lo.FromPtr(association.SubscriptionLineItemID))
	s.Equal(1, couponRedemptions(ctx, s.Require(), s.GetStores(), c.ID))

	s.Require().NoError(impl.applyModifySubscriptionParams(ctx, params), "duplicate delivery must not error")
	s.Len(subscriptionCouponAssociations(ctx, s.Require(), s.GetStores(), sub.ID), 1, "a replay must not associate twice")
	s.Equal(1, couponRedemptions(ctx, s.Require(), s.GetStores(), c.ID), "a replay must not redeem twice")
}

// -----------------------------------------------------------------------------
// grouped invoicing child
// -----------------------------------------------------------------------------

func (s *SubscriptionModificationServiceSuite) TestExecuteLineItemChange_GroupedChild_InvoicesParent() {
	ctx := s.GetContext()
	effectiveDate := s.GetNow().AddDate(0, 0, 15)

	parentCust, childCust := s.createCustomer("lic-grp-parent"), s.createCustomer("lic-grp-child")
	parent, child := s.createGroupedChild(parentCust.ID, childCust.ID)
	p := s.createRepricableFixedPrice(decimal.NewFromInt(20))
	li := s.createFixedLineItemWithPrice(child.ID, childCust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, p.ID)

	resp, err := s.service.Execute(ctx, child.ID,
		s.lineItemChangeRequest(li.ID, nil, lo.ToPtr(decimal.NewFromInt(40)), effectiveDate))
	s.Require().NoError(err)
	s.Require().Len(resp.ChangedResources.Invoices, 1)

	inv, err := s.GetStores().InvoiceRepo.Get(ctx, resp.ChangedResources.Invoices[0].ID)
	s.Require().NoError(err)
	s.Equal(parentCust.ID, inv.CustomerID, "the parent's customer pays for a child's change")
	s.Equal(parent.ID, lo.FromPtr(inv.SubscriptionID))
	s.NotEqual(types.InvoiceStatusSkipped, inv.InvoiceStatus)
	s.True(inv.AmountDue.IsPositive(), "the charge must not be lost to a skipped draft")

	s.Require().Len(inv.LineItems, 1)
	s.Equal(child.ID, lo.FromPtr(inv.LineItems[0].SubscriptionID), "the line still names the child it belongs to")
	s.Equal(childCust.ID, inv.LineItems[0].Metadata[types.InvoiceLineItemMetadataKeyChildCustomerID])
}

func (s *SubscriptionModificationServiceSuite) TestExecuteLineItemChange_GroupedChild_CreditsParentWallet() {
	ctx := s.GetContext()
	effectiveDate := s.GetNow().AddDate(0, 0, 15)

	parentCust, childCust := s.createCustomer("lic-grp-credit-parent"), s.createCustomer("lic-grp-credit-child")
	_, child := s.createGroupedChild(parentCust.ID, childCust.ID)
	p := s.createRepricableFixedPrice(decimal.NewFromInt(40))
	li := s.createFixedLineItemWithPrice(child.ID, childCust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, p.ID)

	resp, err := s.service.Execute(ctx, child.ID,
		s.lineItemChangeRequest(li.ID, nil, lo.ToPtr(decimal.NewFromInt(10)), effectiveDate))
	s.Require().NoError(err)
	s.Require().Len(resp.ChangedResources.Invoices, 1)
	s.Equal(dto.ChangedInvoiceActionWalletCredit, resp.ChangedResources.Invoices[0].Action)

	parentWallets, err := s.GetStores().WalletRepo.GetWalletsByCustomerID(ctx, parentCust.ID)
	s.Require().NoError(err)
	s.Require().Len(parentWallets, 1, "the refund goes to the parent's customer")
	s.True(parentWallets[0].Balance.IsPositive())

	childWallets, err := s.GetStores().WalletRepo.GetWalletsByCustomerID(ctx, childCust.ID)
	s.Require().NoError(err)
	s.Empty(childWallets)
}

// The open checkout is stored under the parent's customer; the guard must still find it by the child.
func (s *SubscriptionModificationServiceSuite) TestLineItemChange_GroupedChild_PendingCheckoutBlocks() {
	ctx := s.GetContext()
	effectiveDate := s.GetNow().AddDate(0, 0, 15)

	parentCust, childCust := s.createCustomer("lic-grp-pending-parent"), s.createCustomer("lic-grp-pending-child")
	_, child := s.createGroupedChild(parentCust.ID, childCust.ID)
	p := s.createRepricableFixedPrice(decimal.NewFromInt(20))
	li := s.createFixedLineItemWithPrice(child.ID, childCust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, p.ID)
	s.seedPendingModifyCheckout(parentCust.ID, child.ID, nil)

	req := s.lineItemChangeRequest(li.ID, nil, lo.ToPtr(decimal.NewFromInt(40)), effectiveDate)
	req.Checkout = s.checkoutParamsRazorpay()

	_, err := s.service.Execute(ctx, child.ID, req)
	s.True(ierr.IsAlreadyExists(err), "a second checkout on the child must be blocked: %v", err)
}

func (s *SubscriptionModificationServiceSuite) quantityChangeRequest(lineItemID string, quantity decimal.Decimal, effectiveDate time.Time) dto.ExecuteSubscriptionModifyRequest {
	return dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeQuantityChange,
		QuantityChangeParams: &dto.SubModifyQuantityChangeRequest{
			LineItems: []dto.LineItemQuantityChange{{ID: lineItemID, Quantity: quantity, EffectiveDate: &effectiveDate}},
		},
	}
}

// A -> B through a price change, then B -> C through a quantity change. C must name B as its
// predecessor, so reverting C reopens B rather than A.
func (s *SubscriptionModificationServiceSuite) TestQuantityChange_OnVersion_LinksAndRevertsToIt() {
	ctx := s.GetContext()
	now := s.GetNow()
	cust := s.createCustomer("qc-on-version")
	sub := s.createActiveSub(cust.ID)
	oldPrice := s.createRepricableFixedPrice(decimal.NewFromInt(10))
	itemA := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, oldPrice.ID)
	versionAt := now.AddDate(0, 0, 5)
	quantityAt := now.AddDate(0, 0, 10)

	_, err := s.service.Execute(ctx, sub.ID, s.lineItemChangeRequest(itemA.ID, nil, lo.ToPtr(decimal.NewFromInt(20)), versionAt))
	s.Require().NoError(err)
	itemBID := lo.FromPtr(s.mustGetLineItem(itemA.ID).SuccessorLineItemID)
	s.Require().NotEmpty(itemBID)

	_, err = s.service.Execute(ctx, sub.ID, s.quantityChangeRequest(itemBID, decimal.NewFromInt(3), quantityAt))
	s.Require().NoError(err)

	itemB := s.mustGetLineItem(itemBID)
	itemCID := lo.FromPtr(itemB.SuccessorLineItemID)
	s.Require().NotEmpty(itemCID, "the quantity change must link B to its successor")
	itemC := s.mustGetLineItem(itemCID)
	s.Equal(itemBID, lo.FromPtr(itemC.PredecessorLineItemID), "C must name B, not B's own predecessor")
	s.Nil(itemC.SuccessorLineItemID)
	s.Equal(itemBID, lo.FromPtr(s.mustGetLineItem(itemA.ID).SuccessorLineItemID))

	subSvc := NewSubscriptionService(s.buildServiceParams())
	_, err = subSvc.DeleteSubscriptionLineItem(ctx, itemCID, dto.DeleteSubscriptionLineItemRequest{})
	s.Require().NoError(err)

	s.Equal(types.StatusDeleted, s.mustGetLineItem(itemCID).Status)
	revertedB := s.mustGetLineItem(itemBID)
	s.True(revertedB.EndDate.IsZero(), "reverting C must reopen B")
	s.Nil(revertedB.SuccessorLineItemID)
	s.Equal(versionAt, s.mustGetLineItem(itemA.ID).EndDate, "A must stay ended where B starts")
}

// A line item with a scheduled version can only be changed through that version; a second
// change at an earlier date would overlap the two once the scheduled version is reverted.
func (s *SubscriptionModificationServiceSuite) TestChange_RejectedWhenScheduledVersionExists() {
	cases := []struct {
		name    string
		request func(lineItemID string, at time.Time) dto.ExecuteSubscriptionModifyRequest
	}{
		{
			name: "quantity_change",
			request: func(lineItemID string, at time.Time) dto.ExecuteSubscriptionModifyRequest {
				return s.quantityChangeRequest(lineItemID, decimal.NewFromInt(3), at)
			},
		},
		{
			name: "line_item_quantity_change",
			request: func(lineItemID string, at time.Time) dto.ExecuteSubscriptionModifyRequest {
				return s.lineItemChangeRequest(lineItemID, lo.ToPtr(decimal.NewFromInt(3)), nil, at)
			},
		},
		{
			name: "line_item_price_change",
			request: func(lineItemID string, at time.Time) dto.ExecuteSubscriptionModifyRequest {
				return s.lineItemChangeRequest(lineItemID, nil, lo.ToPtr(decimal.NewFromInt(30)), at)
			},
		},
	}

	for _, tc := range cases {
		s.Run(tc.name, func() {
			ctx := s.GetContext()
			now := s.GetNow()
			cust := s.createCustomer("scheduled-" + tc.name)
			sub := s.createActiveSub(cust.ID)
			oldPrice := s.createRepricableFixedPrice(decimal.NewFromInt(10))
			itemA := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, oldPrice.ID)
			versionAt := now.AddDate(0, 0, 10)

			_, err := s.service.Execute(ctx, sub.ID, s.lineItemChangeRequest(itemA.ID, nil, lo.ToPtr(decimal.NewFromInt(20)), versionAt))
			s.Require().NoError(err)
			itemBID := lo.FromPtr(s.mustGetLineItem(itemA.ID).SuccessorLineItemID)
			s.Require().NotEmpty(itemBID)

			_, err = s.service.Execute(ctx, sub.ID, tc.request(itemA.ID, now.AddDate(0, 0, 5)))
			s.Require().Error(err)
			s.Contains(err.Error(), "line item already has a scheduled version")

			unchanged := s.mustGetLineItem(itemA.ID)
			s.Equal(versionAt, unchanged.EndDate, "a rejected change must not move A's end date")
			s.Equal(itemBID, lo.FromPtr(unchanged.SuccessorLineItemID))

			items, err := s.GetStores().SubscriptionLineItemRepo.List(ctx, &types.SubscriptionLineItemFilter{SubscriptionIDs: []string{sub.ID}})
			s.Require().NoError(err)
			s.Len(items, 2, "a rejected change must not create a line item")
		})
	}
}

// The apply step re-checks under the row lock, so a version scheduled after the request was
// validated still blocks the change.
func (s *SubscriptionModificationServiceSuite) TestApply_RejectedWhenVersionScheduledAfterValidation() {
	impl := s.service.(*subscriptionModificationService)

	s.Run("quantity_change", func() {
		ctx := s.GetContext()
		now := s.GetNow()
		cust := s.createCustomer("apply-recheck-qc")
		sub := s.createActiveSub(cust.ID)
		oldPrice := s.createRepricableFixedPrice(decimal.NewFromInt(10))
		itemA := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, oldPrice.ID)

		req, err := impl.buildQuantityChangeRequest(ctx, sub.ID, s.quantityChangeRequest(itemA.ID, decimal.NewFromInt(3), now.AddDate(0, 0, 5)).QuantityChangeParams)
		s.Require().NoError(err)

		_, err = s.service.Execute(ctx, sub.ID, s.lineItemChangeRequest(itemA.ID, nil, lo.ToPtr(decimal.NewFromInt(20)), now.AddDate(0, 0, 10)))
		s.Require().NoError(err)

		_, err = impl.applyQuantityChange(ctx, req)
		s.Require().Error(err)
		s.Contains(err.Error(), "line item already has a scheduled version")
	})

	s.Run("line_item_change", func() {
		ctx := s.GetContext()
		now := s.GetNow()
		cust := s.createCustomer("apply-recheck-lic")
		sub := s.createActiveSub(cust.ID)
		oldPrice := s.createRepricableFixedPrice(decimal.NewFromInt(10))
		itemA := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, oldPrice.ID)

		req, err := impl.buildLineItemChangeRequest(ctx, sub.ID, s.lineItemChangeRequest(itemA.ID, nil, lo.ToPtr(decimal.NewFromInt(30)), now.AddDate(0, 0, 5)).LineItemChangeParams)
		s.Require().NoError(err)

		_, err = s.service.Execute(ctx, sub.ID, s.lineItemChangeRequest(itemA.ID, nil, lo.ToPtr(decimal.NewFromInt(20)), now.AddDate(0, 0, 10)))
		s.Require().NoError(err)

		_, err = impl.applyLineItemChange(ctx, req)
		s.Require().Error(err)
		s.Contains(err.Error(), "line item already has a scheduled version")
	})
}

func (s *SubscriptionModificationServiceSuite) TestLineItemChange_AtPeriodEndAfterAdvanceRenewal() {
	tests := []struct {
		name          string
		billed, next  int64
		status        types.InvoiceStatus
		wantCharge    int64
		wantAdjust    int64
		beforeRenewal time.Duration
		twoChanges    bool
	}{
		{"increase bills only two additional units", 1, 3, types.InvoiceStatusFinalized, 40, 0, 0, false},
		{"decrease adjusts the unpaid renewal", 3, 1, types.InvoiceStatusFinalized, 0, 40, 0, false},
		{"increase effective before renewal bills only the next period difference", 1, 3, types.InvoiceStatusFinalized, 40, 0, time.Hour, false},
		{"two increases settle against the quantity billed on renewal", 1, 3, types.InvoiceStatusFinalized, 40, 0, time.Hour, true},
		{"voided renewal is final", 1, 3, types.InvoiceStatusVoided, 0, 0, 0, false},
		{"manual renewal keeps the difference invoice in draft", 1, 3, types.InvoiceStatusDraft, 40, 0, 0, false},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			ctx := s.GetContext()
			sp := s.buildServiceParams()
			sp.BillingInstalmentRepo = s.GetStores().BillingInstalmentRepo
			sp.CommitmentRepo = s.GetStores().CommitmentRepo
			sp.CreditNoteRepo = s.GetStores().CreditNoteRepo
			sp.CreditNoteLineItemRepo = s.GetStores().CreditNoteLineItemRepo
			sub := s.createActiveSub(s.createCustomer(tt.name).ID)
			start := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
			boundary, nextEnd := start.AddDate(0, 1, 0), start.AddDate(0, 2, 0)
			sub.StartDate, sub.BillingAnchor, sub.CurrentPeriodStart, sub.CurrentPeriodEnd = start, start, start, boundary
			s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
			price := s.createRepricableFixedPrice(decimal.NewFromInt(20))
			item := s.createFixedLineItemWithPrice(sub.ID, sub.CustomerID, decimal.NewFromInt(tt.billed), types.InvoiceCadenceAdvance, price.ID)
			item.StartDate = start
			s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Update(ctx, item))

			amount := price.Amount.Mul(item.Quantity)
			renewal := &invoice.Invoice{
				ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE),
				CustomerID:      sub.CustomerID,
				SubscriptionID:  &sub.ID,
				InvoiceType:     types.InvoiceTypeSubscription,
				InvoiceStatus:   tt.status,
				PaymentStatus:   types.PaymentStatusPending,
				BillingReason:   string(types.InvoiceBillingReasonSubscriptionRenewal),
				Currency:        sub.Currency,
				Subtotal:        amount,
				Total:           amount,
				AmountDue:       amount,
				AmountRemaining: amount,
				PeriodStart:     &boundary,
				PeriodEnd:       &nextEnd,
				BaseModel:       types.GetDefaultBaseModel(ctx),
			}
			if tt.status == types.InvoiceStatusDraft {
				renewal.LastComputedAt = lo.ToPtr(boundary.Add(-24 * time.Hour))
				settingsSvc := NewSettingsService(sp).(*settingsService)
				config, err := GetSetting[types.InvoiceConfig](settingsSvc, ctx, types.SettingKeyInvoiceConfig)
				s.Require().NoError(err)
				config.AutoFinalize = false
				s.Require().NoError(UpdateSetting(settingsSvc, ctx, types.SettingKeyInvoiceConfig, config))
			}
			s.Require().NoError(s.GetStores().InvoiceRepo.Create(ctx, renewal))
			s.Require().NoError(s.GetStores().InvoiceLineItemRepo.Create(ctx, &invoice.InvoiceLineItem{
				ID:                     types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE_LINE_ITEM),
				InvoiceID:              renewal.ID,
				CustomerID:             sub.CustomerID,
				SubscriptionID:         &sub.ID,
				SubscriptionLineItemID: &item.ID,
				PriceID:                &price.ID,
				Amount:                 amount,
				Quantity:               item.Quantity,
				Currency:               sub.Currency,
				PeriodStart:            &boundary,
				PeriodEnd:              &nextEnd,
				BaseModel:              types.GetDefaultBaseModel(ctx),
			}))
			lineItemID := item.ID
			effectiveDate := boundary.Add(-tt.beforeRenewal)
			if tt.twoChanges {
				change, err := s.service.Execute(ctx, sub.ID, s.lineItemChangeRequest(lineItemID, lo.ToPtr(decimal.NewFromInt(2)), nil, effectiveDate.Add(-time.Hour)))
				s.Require().NoError(err)
				s.Require().Len(change.ChangedResources.LineItems, 2)
				nextItem := change.ChangedResources.LineItems[1]
				s.Require().Equal(dto.ChangedLineItemActionCreated, nextItem.ChangeAction)
				lineItemID = nextItem.ID
			}
			change, err := s.service.Execute(ctx, sub.ID, s.lineItemChangeRequest(lineItemID, lo.ToPtr(decimal.NewFromInt(tt.next)), nil, effectiveDate))
			s.Require().NoError(err)
			if tt.beforeRenewal == 0 {
				s.Empty(change.ChangedResources.Invoices)
			}

			subSvc := NewSubscriptionService(sp).(*subscriptionService)
			s.Require().NoError(subSvc.processSubscriptionPeriod(ctx, sub, boundary.Add(time.Second)))
			filter := types.NewNoLimitInvoiceFilter()
			filter.SubscriptionID = sub.ID
			filter.BillingReason = types.InvoiceBillingReasonSubscriptionCycle
			filter.InvoiceStatus = []types.InvoiceStatus{types.InvoiceStatusSkipped}
			cycles, err := s.GetStores().InvoiceRepo.List(ctx, filter)
			s.Require().NoError(err)
			s.Require().Len(cycles, 1)
			s.Equal(types.InvoiceStatusSkipped, cycles[0].InvoiceStatus)
			_, skipped, err := NewInvoiceService(sp).ComputeInvoice(ctx, cycles[0].ID, nil)
			s.Require().NoError(err)
			s.True(skipped)

			filter.BillingReason = types.InvoiceBillingReasonSubscriptionUpdate
			filter.InvoiceStatus = nil
			filter.PeriodStartGTE = &boundary
			invoices, err := s.GetStores().InvoiceRepo.List(ctx, filter)
			s.Require().NoError(err)
			if tt.wantCharge > 0 {
				s.Require().Len(invoices, 1)
				s.True(decimal.NewFromInt(tt.wantCharge).Equal(invoices[0].AmountDue), "amount due %s", invoices[0].AmountDue)
				s.Equal(boundary, *invoices[0].PeriodStart)
				s.Equal(nextEnd, *invoices[0].PeriodEnd)
				s.Equal(tt.status, invoices[0].InvoiceStatus)
				if tt.status == types.InvoiceStatusDraft {
					s.NotNil(invoices[0].LastComputedAt)
					s.Equal(types.PaymentStatusPending, invoices[0].PaymentStatus)
				}
			} else {
				s.Empty(invoices)
			}
			credited, err := s.GetStores().InvoiceRepo.Get(ctx, renewal.ID)
			s.Require().NoError(err)
			s.True(decimal.NewFromInt(tt.wantAdjust).Equal(credited.AdjustmentAmount), "adjusted %s", credited.AdjustmentAmount)
			s.True(credited.RefundedAmount.IsZero())
		})
	}
}

func (s *SubscriptionModificationServiceSuite) TestLineItemChange_AtPeriodEnd() {
	for _, cadence := range []types.InvoiceCadence{types.InvoiceCadenceAdvance, types.InvoiceCadenceArrear} {
		s.Run(string(cadence), func() {
			ctx := s.GetContext()
			cust := s.createCustomer("lic-period-end-" + string(cadence))
			sub := s.createActiveSub(cust.ID)
			periodStart := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
			periodEnd := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
			sub.StartDate = periodStart
			sub.BillingAnchor = periodStart
			sub.CurrentPeriodStart = periodStart
			sub.CurrentPeriodEnd = periodEnd
			s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))

			p := s.createRepricableFixedPrice(decimal.NewFromInt(20))
			li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(2), cadence, p.ID)
			storedLI := s.mustGetLineItem(li.ID)
			storedLI.StartDate = periodStart
			s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Update(ctx, storedLI))
			newQty := decimal.NewFromInt(5)

			preview, err := s.service.Preview(ctx, sub.ID, s.lineItemChangeRequest(li.ID, &newQty, nil, periodEnd))
			s.Require().NoError(err)
			s.Empty(preview.ChangedResources.Invoices, "scheduling at period end must not invoice the current period")
			s.Require().Len(preview.ChangedResources.LineItems, 2)
			s.Equal(dto.ChangedLineItemActionEnded, preview.ChangedResources.LineItems[0].ChangeAction)
			s.Require().NotNil(preview.ChangedResources.LineItems[0].EndDate)
			s.True(preview.ChangedResources.LineItems[0].EndDate.Equal(periodEnd))
			s.Equal(dto.ChangedLineItemActionCreated, preview.ChangedResources.LineItems[1].ChangeAction)
			s.Require().NotNil(preview.ChangedResources.LineItems[1].StartDate)
			s.True(preview.ChangedResources.LineItems[1].StartDate.Equal(periodEnd))
			s.Nil(preview.ChangedResources.LineItems[1].EndDate, "open-ended successor scheduled at period end must stay open-ended")

			resp, err := s.service.Execute(ctx, sub.ID, s.lineItemChangeRequest(li.ID, &newQty, nil, periodEnd))
			s.Require().NoError(err)
			s.Empty(resp.ChangedResources.Invoices, "executing at period end must not invoice or credit the current period")
			s.Require().Len(resp.ChangedResources.LineItems, 2)
			s.Nil(resp.ChangedResources.LineItems[1].EndDate)

			oldItem := s.mustGetLineItem(li.ID)
			s.True(oldItem.EndDate.Equal(periodEnd))
			s.Require().NotNil(oldItem.SuccessorLineItemID)

			newItem := s.mustGetLineItem(*oldItem.SuccessorLineItemID)
			s.True(newItem.StartDate.Equal(periodEnd))
			s.True(newItem.EndDate.IsZero())
			s.True(newItem.Quantity.Equal(newQty))
			s.Require().NotNil(newItem.PredecessorLineItemID)
			s.Equal(oldItem.ID, *newItem.PredecessorLineItemID)

			// Run renewal at periodEnd and verify the renewal invoice bills the right version and amount.
			sp := s.service.(*subscriptionModificationService).serviceParams
			sp.BillingInstalmentRepo = s.GetStores().BillingInstalmentRepo
			sp.CommitmentRepo = s.GetStores().CommitmentRepo
			subSvc := NewSubscriptionService(sp).(*subscriptionService)
			reloaded, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
			s.Require().NoError(err)
			s.Require().NoError(subSvc.processSubscriptionPeriod(ctx, reloaded, periodEnd.Add(time.Second)))

			invFilter := types.NewNoLimitInvoiceFilter()
			invFilter.SubscriptionID = sub.ID
			invoices, err := s.GetStores().InvoiceRepo.List(ctx, invFilter)
			s.Require().NoError(err)
			s.Require().Len(invoices, 1, "renewal should produce one invoice")
			if cadence == types.InvoiceCadenceAdvance {
				// Advance renewal bills the next period at the new quantity (5 * $20 = $100).
				s.True(invoices[0].AmountDue.Equal(decimal.NewFromInt(100)), "expected advance renewal amount 100, got %s", invoices[0].AmountDue)
			} else {
				// Arrear renewal bills the closing period at the old quantity (2 * $20 = $40).
				s.True(invoices[0].AmountDue.Equal(decimal.NewFromInt(40)), "expected arrear renewal amount 40, got %s", invoices[0].AmountDue)
			}
		})
	}

	s.Run("rejects_after_period_end", func() {
		ctx := s.GetContext()
		cust := s.createCustomer("lic-after-period-end")
		sub := s.createActiveSub(cust.ID)
		p := s.createRepricableFixedPrice(decimal.NewFromInt(20))
		li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(2), types.InvoiceCadenceAdvance, p.ID)
		newQty := decimal.NewFromInt(5)

		_, err := s.service.Execute(ctx, sub.ID, s.lineItemChangeRequest(li.ID, &newQty, nil, sub.CurrentPeriodEnd.Add(time.Nanosecond)))
		s.Require().Error(err)
	})

	s.Run("rejects_at_finite_line_item_end_equal_to_period_end", func() {
		ctx := s.GetContext()
		cust := s.createCustomer("lic-finite-period-end")
		sub := s.createActiveSub(cust.ID)
		p := s.createRepricableFixedPrice(decimal.NewFromInt(20))
		li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(2), types.InvoiceCadenceAdvance, p.ID)
		stored := subscription.NewSubscriptionLineItemBuilder(s.mustGetLineItem(li.ID)).
			WithEndDate(sub.CurrentPeriodEnd).
			Build()
		s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Update(ctx, stored))

		newQty := decimal.NewFromInt(5)
		_, err := s.service.Execute(ctx, sub.ID, s.lineItemChangeRequest(li.ID, &newQty, nil, sub.CurrentPeriodEnd))
		s.Require().Error(err)
	})

	s.Run("longer_cadence_rejected_at_period_end", func() {
		ctx := s.GetContext()
		cust := s.createCustomer("lic-longer-cadence-period-end")
		sub := s.createActiveSub(cust.ID)
		p := s.createRepricableFixedPrice(decimal.NewFromInt(120))
		li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(2), types.InvoiceCadenceAdvance, p.ID)
		stored := s.mustGetLineItem(li.ID)
		stored.BillingPeriod = types.BILLING_PERIOD_ANNUAL
		stored.BillingPeriodCount = 1
		s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Update(ctx, stored))

		newQty := decimal.NewFromInt(4)
		_, err := s.service.Execute(ctx, sub.ID, s.lineItemChangeRequest(li.ID, &newQty, nil, sub.CurrentPeriodEnd))
		s.Require().Error(err)
	})

	s.Run("one_time_line_item_rejected_at_period_end", func() {
		ctx := s.GetContext()
		cust := s.createCustomer("lic-onetime-period-end")
		sub := s.createActiveSub(cust.ID)
		p := s.createRepricableFixedPrice(decimal.NewFromInt(50))
		li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, p.ID)
		stored := s.mustGetLineItem(li.ID)
		stored.BillingPeriod = types.BILLING_PERIOD_ONETIME
		s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Update(ctx, stored))

		newQty := decimal.NewFromInt(2)
		_, err := s.service.Execute(ctx, sub.ID, s.lineItemChangeRequest(li.ID, &newQty, nil, sub.CurrentPeriodEnd))
		s.Require().Error(err)
	})

	s.Run("cancellation_before_period_end_does_not_credit_future_successor", func() {
		ctx := s.GetContext()
		cust := s.createCustomer("lic-cancel-before-period-end")
		sub := s.createActiveSub(cust.ID)
		periodStart := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
		periodEnd := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
		sub.StartDate = periodStart
		sub.BillingAnchor = periodStart
		sub.CurrentPeriodStart = periodStart
		sub.CurrentPeriodEnd = periodEnd
		s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))

		p := s.createRepricableFixedPrice(decimal.NewFromInt(120))
		li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, p.ID)
		stored := subscription.NewSubscriptionLineItemBuilder(s.mustGetLineItem(li.ID)).
			WithStartDate(periodStart).
			Build()
		s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Update(ctx, stored))

		newQty := decimal.NewFromInt(5)
		execResp, err := s.service.Execute(ctx, sub.ID, s.lineItemChangeRequest(li.ID, &newQty, nil, periodEnd))
		s.Require().NoError(err)
		s.Require().Len(execResp.ChangedResources.LineItems, 2)

		successor := s.mustGetLineItem(execResp.ChangedResources.LineItems[1].ID)
		s.True(successor.StartDate.Equal(periodEnd))

		sp := s.service.(*subscriptionModificationService).serviceParams
		prorationSvc := NewLineItemProrationService(sp)
		price, err := s.GetStores().PriceRepo.Get(ctx, p.ID)
		s.Require().NoError(err)

		summary, err := prorationSvc.Compute(ctx, LineItemProrationRequest{
			Subscription:  sub,
			EffectiveDate: time.Date(2026, 4, 16, 0, 0, 0, 0, time.UTC),
			Behavior:      types.ProrationBehaviorCreateProrations,
			Entries: []LineItemProrationEntry{
				{
					LineItem:        successor,
					Action:          types.ProrationActionCancellation,
					CurrentPrice:    price,
					CurrentQuantity: successor.Quantity,
				},
			},
		})
		s.Require().NoError(err)
		s.True(summary.TotalCreditAmount.IsZero(), "future-starting successor should not be credited on mid-period cancellation, got %s", summary.TotalCreditAmount)
	})
}

func (s *SubscriptionModificationServiceSuite) mustGetLineItem(id string) *subscription.SubscriptionLineItem {
	s.T().Helper()
	item, err := s.GetStores().SubscriptionLineItemRepo.Get(s.GetContext(), id)
	s.Require().NoError(err)
	return item
}
