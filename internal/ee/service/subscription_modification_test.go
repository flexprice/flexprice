package service

import (
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	domainCheckout "github.com/flexprice/flexprice/internal/domain/checkout"
	"github.com/flexprice/flexprice/internal/domain/commitment"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/plan"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/suite"
)

// ─────────────────────────────────────────────
// Suite definition
// ─────────────────────────────────────────────

type SubscriptionModificationServiceSuite struct {
	testutil.BaseServiceTestSuite
	service SubscriptionModificationService
}

func TestSubscriptionModificationServiceSuite(t *testing.T) {
	suite.Run(t, new(SubscriptionModificationServiceSuite))
}

func (s *SubscriptionModificationServiceSuite) SetupSuite() {
	s.BaseServiceTestSuite.SetupSuite()
}

func (s *SubscriptionModificationServiceSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.service = NewSubscriptionModificationService(s.buildServiceParams())
}

func (s *SubscriptionModificationServiceSuite) TearDownTest() {
	s.BaseServiceTestSuite.TearDownTest()
}

func (s *SubscriptionModificationServiceSuite) buildServiceParams() ServiceParams {
	return ServiceParams{
		Logger:                     s.GetLogger(),
		Config:                     s.GetConfig(),
		DB:                         s.GetDB(),
		SubRepo:                    s.GetStores().SubscriptionRepo,
		SubscriptionLineItemRepo:   s.GetStores().SubscriptionLineItemRepo,
		SubscriptionPhaseRepo:      s.GetStores().SubscriptionPhaseRepo,
		SubScheduleRepo:            s.GetStores().SubscriptionScheduleRepo,
		PlanRepo:                   s.GetStores().PlanRepo,
		PriceRepo:                  s.GetStores().PriceRepo,
		PriceUnitRepo:              s.GetStores().PriceUnitRepo,
		EventRepo:                  s.GetStores().EventRepo,
		MeterRepo:                  s.GetStores().MeterRepo,
		CustomerRepo:               s.GetStores().CustomerRepo,
		InvoiceRepo:                s.GetStores().InvoiceRepo,
		HostedInvoiceTokenRepo:     s.GetStores().HostedInvoiceTokenRepo,
		InvoiceLineItemRepo:        s.GetStores().InvoiceLineItemRepo,
		EntitlementRepo:            s.GetStores().EntitlementRepo,
		EnvironmentRepo:            s.GetStores().EnvironmentRepo,
		FeatureRepo:                s.GetStores().FeatureRepo,
		TenantRepo:                 s.GetStores().TenantRepo,
		UserRepo:                   s.GetStores().UserRepo,
		AuthRepo:                   s.GetStores().AuthRepo,
		WalletRepo:                 s.GetStores().WalletRepo,
		PaymentRepo:                s.GetStores().PaymentRepo,
		CreditGrantRepo:            s.GetStores().CreditGrantRepo,
		CreditGrantApplicationRepo: s.GetStores().CreditGrantApplicationRepo,
		CouponRepo:                 s.GetStores().CouponRepo,
		CouponAssociationRepo:      s.GetStores().CouponAssociationRepo,
		CouponApplicationRepo:      s.GetStores().CouponApplicationRepo,
		AddonRepo:                  s.GetStores().AddonRepo,
		AddonAssociationRepo:       s.GetStores().AddonAssociationRepo,
		PlanPriceSyncRepo:          s.GetStores().PlanPriceSyncRepo,
		AddonPriceSyncRepo:         s.GetStores().AddonPriceSyncRepo,
		CommitmentRepo:             s.GetStores().CommitmentRepo,
		BillingTermRepo:            s.GetStores().BillingTermRepo,
		BillingInstalmentRepo:      s.GetStores().BillingInstalmentRepo,
		ConnectionRepo:             s.GetStores().ConnectionRepo,
		SettingsRepo:               s.GetStores().SettingsRepo,
		TaxAssociationRepo:         s.GetStores().TaxAssociationRepo,
		TaxRateRepo:                s.GetStores().TaxRateRepo,
		TaxAppliedRepo:             s.GetStores().TaxAppliedRepo,
		AlertLogsRepo:              s.GetStores().AlertLogsRepo,
		CheckoutSessionRepo:        s.GetStores().CheckoutSessionRepo,
		EventPublisher:             s.GetPublisher(),
		WebhookPublisher:           s.GetWebhookPublisher(),
		ProrationCalculator:        s.GetCalculator(),
		IntegrationFactory:         s.GetIntegrationFactory(),
	}
}

// ─────────────────────────────────────────────
// Test helpers
// ─────────────────────────────────────────────

func (s *SubscriptionModificationServiceSuite) createCustomer(externalID string) *customer.Customer {
	ctx := s.GetContext()
	c := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		BaseModel:  types.GetDefaultBaseModel(ctx),
		ExternalID: externalID,
		Name:       "Test " + externalID,
		Email:      externalID + "@test.com",
	}
	s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, c))
	return c
}

func (s *SubscriptionModificationServiceSuite) createPlan() *plan.Plan {
	ctx := s.GetContext()
	p := &plan.Plan{
		ID:        types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PLAN),
		Name:      "Test Plan",
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().PlanRepo.Create(ctx, p))
	return p
}

func (s *SubscriptionModificationServiceSuite) createActiveSub(customerID string) *subscription.Subscription {
	ctx := s.GetContext()
	now := s.GetNow()
	p := s.createPlan()
	sub := &subscription.Subscription{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION),
		BaseModel:          types.GetDefaultBaseModel(ctx),
		CustomerID:         customerID,
		PlanID:             p.ID,
		Currency:           "USD",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		BillingAnchor:      now,
		SubscriptionStatus: types.SubscriptionStatusActive,
		SubscriptionType:   types.SubscriptionTypeStandalone,
		CurrentPeriodStart: now,
		CurrentPeriodEnd:   now.AddDate(0, 1, 0),
		StartDate:          now,
	}
	s.Require().NoError(s.GetStores().SubscriptionRepo.Create(ctx, sub))
	return sub
}

// createParentSubWithChild creates a parent customer, a child customer, promotes the
// parent subscription to type=parent, and creates a live inherited subscription for the child.
// Returns (parentCustomer, childCustomer, parentSub, inheritedSub).
func (s *SubscriptionModificationServiceSuite) createParentSubWithChild(parentExtID, childExtID string) (*customer.Customer, *customer.Customer, *subscription.Subscription, *subscription.Subscription) {
	ctx := s.GetContext()

	parent := s.createCustomer(parentExtID)
	child := s.createCustomer(childExtID)
	parentSub := s.createActiveSub(parent.ID)

	_, err := s.service.Execute(ctx, parentSub.ID, dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeInheritance,
		InheritanceParams: &dto.SubModifyInheritanceRequest{
			ExternalCustomerIDsToInheritSubscription: []string{child.ExternalID},
		},
	})
	s.Require().NoError(err)

	filter := types.NewNoLimitSubscriptionFilter()
	filter.CustomerID = child.ID
	subs, err := s.GetStores().SubscriptionRepo.List(ctx, filter)
	s.Require().NoError(err)
	s.Require().Len(subs, 1)
	inheritedSub := subs[0]

	updatedParent, err := s.GetStores().SubscriptionRepo.Get(ctx, parentSub.ID)
	s.Require().NoError(err)

	return parent, child, updatedParent, inheritedSub
}

// createGroupedChild returns a parent subscription and a grouped_invoicing child billed on it.
func (s *SubscriptionModificationServiceSuite) createGroupedChild(parentCustomerID, childCustomerID string) (*subscription.Subscription, *subscription.Subscription) {
	ctx := s.GetContext()

	parent := s.createActiveSub(parentCustomerID)
	parent.SubscriptionType = types.SubscriptionTypeParent
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, parent))

	child := s.createActiveSub(childCustomerID)
	child.SubscriptionType = types.SubscriptionTypeGroupedInvoicing
	child.ParentSubscriptionID = lo.ToPtr(parent.ID)
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, child))

	return parent, child
}

func (s *SubscriptionModificationServiceSuite) createFixedLineItem(subID, customerID string, qty decimal.Decimal, cadence types.InvoiceCadence) *subscription.SubscriptionLineItem {
	ctx := s.GetContext()
	now := s.GetNow()
	p := s.createFixedPrice(decimal.NewFromInt(10), cadence)
	li := &subscription.SubscriptionLineItem{
		ID:             types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
		BaseModel:      types.GetDefaultBaseModel(ctx),
		SubscriptionID: subID,
		CustomerID:     customerID,
		PriceID:        p.ID,
		PriceType:      types.PRICE_TYPE_FIXED,
		Quantity:       qty,
		Currency:       "USD",
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: cadence,
		StartDate:      now,
		EntityType:     types.SubscriptionLineItemEntityTypePlan,
	}
	s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))
	return li
}

// createFixedPrice inserts a Price record into PriceRepo and returns it.
// Used by proration tests that need GetPrice to succeed.
func (s *SubscriptionModificationServiceSuite) createFixedPrice(
	amount decimal.Decimal,
	cadence types.InvoiceCadence,
) *price.Price {
	ctx := s.GetContext()
	p := &price.Price{
		ID:             types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
		BaseModel:      types.GetDefaultBaseModel(ctx),
		Amount:         amount,
		Currency:       "USD",
		Type:           types.PRICE_TYPE_FIXED,
		BillingModel:   types.BILLING_MODEL_FLAT_FEE,
		BillingCadence: types.BILLING_CADENCE_RECURRING,
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: cadence,
	}
	s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, p))
	return p
}

// createFixedLineItemWithPrice creates a SubscriptionLineItem tied to a specific PriceID.
// Use this instead of createFixedLineItem when proration tests require GetPrice to resolve.
func (s *SubscriptionModificationServiceSuite) createFixedLineItemWithPrice(
	subID, customerID string,
	qty decimal.Decimal,
	cadence types.InvoiceCadence,
	priceID string,
) *subscription.SubscriptionLineItem {
	ctx := s.GetContext()
	now := s.GetNow()
	li := &subscription.SubscriptionLineItem{
		ID:             types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
		BaseModel:      types.GetDefaultBaseModel(ctx),
		SubscriptionID: subID,
		CustomerID:     customerID,
		PriceID:        priceID,
		PriceType:      types.PRICE_TYPE_FIXED,
		Quantity:       qty,
		Currency:       "USD",
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: cadence,
		StartDate:      now,
		EntityType:     types.SubscriptionLineItemEntityTypePlan,
	}
	s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))
	return li
}

// setSubPeriod overrides CurrentPeriodStart and CurrentPeriodEnd on the subscription
// stored in SubRepo. Use in math-regression tests that need a deterministic calendar month.
func (s *SubscriptionModificationServiceSuite) setSubPeriod(subID string, start, end time.Time) {
	ctx := s.GetContext()
	sub, err := s.GetStores().SubscriptionRepo.Get(ctx, subID)
	s.Require().NoError(err)
	sub.CurrentPeriodStart = start
	sub.CurrentPeriodEnd = end
	sub.BillingAnchor = start
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
}

func (s *SubscriptionModificationServiceSuite) checkoutParamsRazorpay() *dto.CheckoutParams {
	return &dto.CheckoutParams{
		PaymentParams: dto.PaymentParams{
			PaymentProvider: types.CheckoutPaymentProviderRazorpay,
		},
	}
}

// seedPendingModifyCheckout inserts a pending modify_subscription session for the given sub.
func (s *SubscriptionModificationServiceSuite) seedPendingModifyCheckout(
	customerID, subscriptionID string,
	idempotencyKey *string,
) *domainCheckout.CheckoutSession {
	ctx := s.GetContext()
	session := &domainCheckout.CheckoutSession{
		ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CHECKOUT_SESSION),
		EnvironmentID:   types.GetEnvironmentID(ctx),
		CustomerID:      customerID,
		Action:          types.CheckoutActionModifySubscription,
		CheckoutStatus:  types.CheckoutStatusPending,
		PaymentProvider: types.CheckoutPaymentProviderRazorpay,
		Configuration: domainCheckout.ToJSONBCheckoutConfiguration(types.CheckoutConfiguration{
			ModifySubscriptionParams: &types.ModifySubscriptionParams{
				SubscriptionID: subscriptionID,
				LineItemModifications: []types.ModifySubscriptionLineItem{
					{LineItemID: "subs_line_placeholder", Quantity: lo.ToPtr(decimal.NewFromInt(1))},
				},
			},
		}),
		IdempotencyKey: idempotencyKey,
		ExpiresAt:      time.Now().UTC().Add(time.Hour),
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().CheckoutSessionRepo.Create(ctx, session))
	return session
}

// ─────────────────────────────────────────────
// Advance proration tests
// ─────────────────────────────────────────────

// TestExecuteQuantityChange_Advance verifies invoice creation for upgrades,
// wallet credit for downgrades, and same-quantity no-ops on ADVANCE (in-advance) line items.
func (s *SubscriptionModificationServiceSuite) TestExecuteQuantityChange_Advance() {
	type tc struct {
		name               string
		oldQty             decimal.Decimal
		newQty             decimal.Decimal
		effectiveDayOffset int                      // days after periodStart; -1 = special sentinel (periodEnd - 1s)
		wantLineItems      int                      // expected len(ChangedResources.LineItems)
		wantInvoiceAction  dto.ChangedInvoiceAction // "created", "wallet_credit", or "" (no invoice)
		wantNoOp           bool                     // old line item EndDate must remain zero
	}
	cases := []tc{
		{
			name:               "upgrade_midperiod",
			oldQty:             decimal.NewFromInt(1),
			newQty:             decimal.NewFromInt(3),
			effectiveDayOffset: 15,
			wantLineItems:      2,
			wantInvoiceAction:  dto.ChangedInvoiceActionCreated,
		},
		{
			name:               "downgrade_midperiod",
			oldQty:             decimal.NewFromInt(3),
			newQty:             decimal.NewFromInt(1),
			effectiveDayOffset: 15,
			wantLineItems:      2,
			wantInvoiceAction:  dto.ChangedInvoiceActionWalletCredit,
		},
		{
			name:               "upgrade_at_period_start",
			oldQty:             decimal.NewFromInt(1),
			newQty:             decimal.NewFromInt(3),
			effectiveDayOffset: 0,
			wantLineItems:      2,
			wantInvoiceAction:  dto.ChangedInvoiceActionCreated,
		},
		{
			name:               "upgrade_near_period_end",
			oldQty:             decimal.NewFromInt(1),
			newQty:             decimal.NewFromInt(3),
			effectiveDayOffset: -1, // sentinel: periodEnd - 1 second
			wantLineItems:      2,
			wantInvoiceAction:  "", // proration amount rounds to 0 at 1s before period end
		},
		{
			name:               "same_quantity_noop",
			oldQty:             decimal.NewFromInt(5),
			newQty:             decimal.NewFromInt(5),
			effectiveDayOffset: 5,
			wantLineItems:      0,
			wantInvoiceAction:  "",
			wantNoOp:           true,
		},
	}

	for _, tc := range cases {
		s.Run(tc.name, func() {
			ctx := s.GetContext()
			periodStart := s.GetNow()
			periodEnd := periodStart.AddDate(0, 1, 0)

			var effectiveDate time.Time
			switch tc.effectiveDayOffset {
			case -1:
				effectiveDate = periodEnd.Add(-time.Second)
			default:
				effectiveDate = periodStart.AddDate(0, 0, tc.effectiveDayOffset)
			}

			cust := s.createCustomer("adv-" + tc.name)
			sub := s.createActiveSub(cust.ID)

			priceAmount := decimal.NewFromInt(50)
			p := s.createFixedPrice(priceAmount, types.InvoiceCadenceAdvance)
			li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, tc.oldQty, types.InvoiceCadenceAdvance, p.ID)

			req := dto.ExecuteSubscriptionModifyRequest{
				Type: dto.SubscriptionModifyTypeQuantityChange,
				QuantityChangeParams: &dto.SubModifyQuantityChangeRequest{
					LineItems: []dto.LineItemQuantityChange{
						{ID: li.ID, Quantity: tc.newQty, EffectiveDate: &effectiveDate},
					},
				},
			}
			resp, err := s.service.Execute(ctx, sub.ID, req)
			s.Require().NoError(err)
			s.Require().NotNil(resp)

			s.Len(resp.ChangedResources.LineItems, tc.wantLineItems)

			if tc.wantNoOp {
				// Old line item must be untouched
				orig, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, li.ID)
				s.Require().NoError(err)
				s.True(orig.EndDate.IsZero(), "EndDate must remain zero for no-op")
				s.Empty(resp.ChangedResources.Invoices)
				return
			}

			if tc.wantInvoiceAction == "" {
				s.Empty(resp.ChangedResources.Invoices,
					"expected no proration invoice or wallet credit (tc=%s)", tc.name)
				return
			}

			s.Require().Len(resp.ChangedResources.Invoices, 1)
			inv := resp.ChangedResources.Invoices[0]
			s.Equal(tc.wantInvoiceAction, inv.Action)
			s.NotEqual(dto.ChangedInvoiceStatusFromPaymentStatus(types.PaymentStatusFailed), inv.Status)

			if tc.wantInvoiceAction == dto.ChangedInvoiceActionCreated {
				// Fetch real invoice and verify amount is positive and approximately correct
				realInv, fetchErr := s.GetStores().InvoiceRepo.Get(ctx, inv.ID)
				s.Require().NoError(fetchErr)
				s.True(realInv.AmountDue.GreaterThan(decimal.Zero),
					"invoice amount must be positive for upgrade, got %s", realInv.AmountDue.String())

				// Derive expected amount using same second-based formula as the service
				effectivePeriodEnd := periodEnd.Add(-time.Second)
				totalSec := effectivePeriodEnd.Sub(periodStart).Seconds()
				remainingSec := effectivePeriodEnd.Sub(effectiveDate).Seconds()
				if remainingSec < 0 {
					remainingSec = 0
				}
				coeff := decimal.NewFromFloat(remainingSec / totalSec)
				qtyDelta := tc.newQty.Sub(tc.oldQty)
				expectedAmt := qtyDelta.Mul(priceAmount).Mul(coeff)
				tolerance := decimal.NewFromFloat(0.01)
				diff := realInv.AmountDue.Sub(expectedAmt).Abs()
				s.True(diff.LessThanOrEqual(tolerance),
					"invoice amount %s should be ≈ %s (diff=%s)",
					realInv.AmountDue.String(), expectedAmt.String(), diff.String())
				s.Require().NotNil(inv.Invoice, "execute upgrade should include full invoice in changed_resources")
			}

			if tc.wantInvoiceAction == dto.ChangedInvoiceActionWalletCredit {
				s.Equal(dto.ChangedInvoiceStatusWalletIssued, inv.Status)
				s.Require().NotNil(inv.WalletTransaction, "execute downgrade should include wallet transaction")
				wallets, err := s.GetStores().WalletRepo.GetWalletsByCustomerID(ctx, cust.ID)
				s.Require().NoError(err)
				s.Require().NotEmpty(wallets, "a PRE_PAID wallet must exist after downgrade credit")
				var totalBalance decimal.Decimal
				for _, w := range wallets {
					totalBalance = totalBalance.Add(w.Balance)
				}
				s.True(totalBalance.GreaterThan(decimal.Zero),
					"wallet balance must be positive after downgrade credit")
			}
		})
	}
}

// TestExecuteQuantityChange_DistinctLineItems_SameEffectiveDate verifies that upgrading
// two different ADVANCE line items at the same effective_date each creates its own
// proration charge invoice (operation-scoped idempotency keys; not one-per-period).
func (s *SubscriptionModificationServiceSuite) TestExecuteQuantityChange_DistinctLineItems_SameEffectiveDate() {
	ctx := s.GetContext()
	periodStart := s.GetNow()
	periodEnd := periodStart.AddDate(0, 1, 0)
	effectiveDate := periodStart.AddDate(0, 0, 15)

	cust := s.createCustomer("distinct-li-same-eff")
	sub := s.createActiveSub(cust.ID)
	s.setSubPeriod(sub.ID, periodStart, periodEnd)

	priceA := s.createFixedPrice(decimal.NewFromInt(50), types.InvoiceCadenceAdvance)
	priceB := s.createFixedPrice(decimal.NewFromInt(40), types.InvoiceCadenceAdvance)
	liA := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, priceA.ID)
	liB := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, priceB.ID)

	respA, err := s.service.Execute(ctx, sub.ID, dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeQuantityChange,
		QuantityChangeParams: &dto.SubModifyQuantityChangeRequest{
			LineItems: []dto.LineItemQuantityChange{
				{ID: liA.ID, Quantity: decimal.NewFromInt(3), EffectiveDate: &effectiveDate},
			},
		},
	})
	s.Require().NoError(err)
	s.Require().Len(respA.ChangedResources.Invoices, 1)
	s.Equal(dto.ChangedInvoiceActionCreated, respA.ChangedResources.Invoices[0].Action)
	invA, err := s.GetStores().InvoiceRepo.Get(ctx, respA.ChangedResources.Invoices[0].ID)
	s.Require().NoError(err)
	s.Require().NotNil(invA.IdempotencyKey)
	s.NotEqual(types.InvoiceStatusDraft, invA.InvoiceStatus)

	respB, err := s.service.Execute(ctx, sub.ID, dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeQuantityChange,
		QuantityChangeParams: &dto.SubModifyQuantityChangeRequest{
			LineItems: []dto.LineItemQuantityChange{
				{ID: liB.ID, Quantity: decimal.NewFromInt(2), EffectiveDate: &effectiveDate},
			},
		},
	})
	s.Require().NoError(err, "second distinct line-item upgrade at same effective_date must succeed")
	s.Require().Len(respB.ChangedResources.Invoices, 1)
	s.Equal(dto.ChangedInvoiceActionCreated, respB.ChangedResources.Invoices[0].Action)
	invB, err := s.GetStores().InvoiceRepo.Get(ctx, respB.ChangedResources.Invoices[0].ID)
	s.Require().NoError(err)
	s.Require().NotNil(invB.IdempotencyKey)
	s.NotEqual(*invA.IdempotencyKey, *invB.IdempotencyKey)
	s.NotEqual(invA.ID, invB.ID)
}

// TestProrationChargeIdempotencyKey_StableAndDistinct covers the hashed charge key helper.
func (s *SubscriptionModificationServiceSuite) TestProrationChargeIdempotencyKey_StableAndDistinct() {
	subID := "sub_test"
	t1 := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 4, 16, 12, 0, 0, 0, time.UTC)

	k1 := prorationChargeIdempotencyKey(subID, []prorationChargeKeyPart{newProrationChargeKeyPart("li_a", t1)})
	k1Again := prorationChargeIdempotencyKey(subID, []prorationChargeKeyPart{newProrationChargeKeyPart("li_a", t1)})
	k2 := prorationChargeIdempotencyKey(subID, []prorationChargeKeyPart{newProrationChargeKeyPart("li_b", t1)})
	s.Equal(k1, k1Again)
	s.NotEqual(k1, k2)
	s.True(strings.HasPrefix(k1, "proration_charge-"))
	s.LessOrEqual(len(k1), 100)

	batchAB := prorationChargeIdempotencyKey(subID, []prorationChargeKeyPart{
		newProrationChargeKeyPart("li_a", t1),
		newProrationChargeKeyPart("li_b", t2),
	})
	batchBA := prorationChargeIdempotencyKey(subID, []prorationChargeKeyPart{
		newProrationChargeKeyPart("li_b", t2),
		newProrationChargeKeyPart("li_a", t1),
	})
	s.Equal(batchAB, batchBA, "batch fingerprint must be order-independent")
	s.NotEqual(k1, batchAB)
}

// ─────────────────────────────────────────────
// Arrear tests
// ─────────────────────────────────────────────

// TestExecuteQuantityChange_Arrear verifies that ARREAR line items are versioned
// (old item ended, new item created) but no proration invoice or wallet credit is issued.
func (s *SubscriptionModificationServiceSuite) TestExecuteQuantityChange_Arrear() {
	type tc struct {
		name          string
		oldQty        decimal.Decimal
		newQty        decimal.Decimal
		wantLineItems int
		wantNoOp      bool
	}
	cases := []tc{
		{name: "increase_arrear", oldQty: decimal.NewFromInt(1), newQty: decimal.NewFromInt(5), wantLineItems: 2},
		{name: "decrease_arrear", oldQty: decimal.NewFromInt(5), newQty: decimal.NewFromInt(1), wantLineItems: 2},
		{name: "same_qty_arrear", oldQty: decimal.NewFromInt(3), newQty: decimal.NewFromInt(3), wantLineItems: 0, wantNoOp: true},
	}

	for _, tc := range cases {
		s.Run(tc.name, func() {
			ctx := s.GetContext()
			effectiveDate := s.GetNow().AddDate(0, 0, 5)

			cust := s.createCustomer("arr-" + tc.name)
			sub := s.createActiveSub(cust.ID)
			p := s.createFixedPrice(decimal.NewFromInt(30), types.InvoiceCadenceArrear)
			li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, tc.oldQty, types.InvoiceCadenceArrear, p.ID)

			req := dto.ExecuteSubscriptionModifyRequest{
				Type: dto.SubscriptionModifyTypeQuantityChange,
				QuantityChangeParams: &dto.SubModifyQuantityChangeRequest{
					LineItems: []dto.LineItemQuantityChange{
						{ID: li.ID, Quantity: tc.newQty, EffectiveDate: &effectiveDate},
					},
				},
			}
			resp, err := s.service.Execute(ctx, sub.ID, req)
			s.Require().NoError(err)
			s.Require().NotNil(resp)

			s.Len(resp.ChangedResources.LineItems, tc.wantLineItems)
			s.Empty(resp.ChangedResources.Invoices, "ARREAR items must never generate a proration invoice")

			if !tc.wantNoOp {
				// Old line item must have EndDate set
				old, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, li.ID)
				s.Require().NoError(err)
				s.False(old.EndDate.IsZero(), "old line item EndDate should be set after versioning")

				// Verify the new line item exists with updated quantity
				var newLIID string
				for _, cli := range resp.ChangedResources.LineItems {
					if cli.ChangeAction == dto.ChangedLineItemActionCreated {
						newLIID = cli.ID
					}
				}
				s.Require().NotEmpty(newLIID, "a 'created' line item entry must exist")
				newLI, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, newLIID)
				s.Require().NoError(err)
				s.True(tc.newQty.Equal(newLI.Quantity), "new line item quantity mismatch")
			}

			// No wallet balance should exist (no credit issued)
			wallets, err := s.GetStores().WalletRepo.GetWalletsByCustomerID(ctx, cust.ID)
			s.Require().NoError(err)
			var totalBalance decimal.Decimal
			for _, w := range wallets {
				totalBalance = totalBalance.Add(w.Balance)
			}
			s.True(totalBalance.IsZero(), "no wallet credit should be issued for ARREAR items")
		})
	}
}

// ─────────────────────────────────────────────
// Effective-date validation tests
// ─────────────────────────────────────────────

// TestExecuteQuantityChange_EffectiveDateValidation tests all boundary conditions
// for the effective_date parameter.
func (s *SubscriptionModificationServiceSuite) TestExecuteQuantityChange_EffectiveDateValidation() {
	type tc struct {
		name      string
		buildDate func(start, end time.Time) time.Time
		wantError bool
	}
	cases := []tc{
		{
			name:      "before_period_start",
			buildDate: func(start, end time.Time) time.Time { return start.Add(-time.Nanosecond) },
			wantError: true,
		},
		{
			name:      "at_period_start",
			buildDate: func(start, end time.Time) time.Time { return start },
			wantError: false,
		},
		{
			name:      "at_period_end",
			buildDate: func(start, end time.Time) time.Time { return end },
			wantError: false,
		},
		{
			name:      "after_period_end",
			buildDate: func(start, end time.Time) time.Time { return end.Add(time.Nanosecond) },
			wantError: true,
		},
		{
			name:      "one_ns_before_end",
			buildDate: func(start, end time.Time) time.Time { return end.Add(-time.Nanosecond) },
			wantError: false,
		},
		{
			name:      "future_within_period",
			buildDate: func(start, end time.Time) time.Time { return start.AddDate(0, 0, 10) },
			wantError: false,
		},
	}

	for _, tc := range cases {
		s.Run(tc.name, func() {
			ctx := s.GetContext()
			periodStart := s.GetNow()
			periodEnd := periodStart.AddDate(0, 1, 0)

			effectiveDate := tc.buildDate(periodStart, periodEnd)

			cust := s.createCustomer("effdt-" + tc.name)
			sub := s.createActiveSub(cust.ID)
			// Use a simple ARREAR item — cadence doesn't affect date validation
			li := s.createFixedLineItem(sub.ID, cust.ID, decimal.NewFromInt(2), types.InvoiceCadenceArrear)

			newQty := decimal.NewFromInt(4)
			req := dto.ExecuteSubscriptionModifyRequest{
				Type: dto.SubscriptionModifyTypeQuantityChange,
				QuantityChangeParams: &dto.SubModifyQuantityChangeRequest{
					LineItems: []dto.LineItemQuantityChange{
						{ID: li.ID, Quantity: newQty, EffectiveDate: &effectiveDate},
					},
				},
			}
			_, err := s.service.Execute(ctx, sub.ID, req)
			if tc.wantError {
				s.Require().Error(err, "expected validation error for %s", tc.name)
			} else {
				s.Require().NoError(err, "expected no error for %s", tc.name)
				// Verify versioning occurred for success cases
				old, getErr := s.GetStores().SubscriptionLineItemRepo.Get(ctx, li.ID)
				s.Require().NoError(getErr)
				s.False(old.EndDate.IsZero(), "old line item must be ended after valid quantity change")
			}
		})
	}
}

// ─────────────────────────────────────────────
// Inheritance tests
// ─────────────────────────────────────────────

// TestExecuteInheritance_Success verifies that a standalone subscription is promoted to parent
// and a child inherited subscription is created for the given external customer.
func (s *SubscriptionModificationServiceSuite) TestExecuteInheritance_Success() {
	ctx := s.GetContext()

	parent := s.createCustomer("ext-parent-001")
	child := s.createCustomer("ext-child-001")
	sub := s.createActiveSub(parent.ID)

	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeInheritance,
		InheritanceParams: &dto.SubModifyInheritanceRequest{
			ExternalCustomerIDsToInheritSubscription: []string{child.ExternalID},
		},
	}

	resp, err := s.service.Execute(ctx, sub.ID, req)
	s.Require().NoError(err)
	s.Require().NotNil(resp)

	// Two changed subscriptions: parent updated + child created
	s.Require().Len(resp.ChangedResources.Subscriptions, 2)

	actions := make(map[string]int)
	for _, cs := range resp.ChangedResources.Subscriptions {
		actions[string(cs.Action)]++
	}
	s.Equal(1, actions[string(dto.ChangedSubscriptionActionUpdated)], "expected one 'updated' entry")
	s.Equal(1, actions[string(dto.ChangedSubscriptionActionCreated)], "expected one 'created' entry")

	// The parent subscription type should now be "parent"
	updatedSub, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
	s.Require().NoError(err)
	s.Equal(types.SubscriptionTypeParent, updatedSub.SubscriptionType)
}

// TestExecuteInheritance_DuplicateChildRejected verifies that adding the same child twice
// returns an error on the second call.
func (s *SubscriptionModificationServiceSuite) TestExecuteInheritance_DuplicateChildRejected() {
	ctx := s.GetContext()

	parent := s.createCustomer("ext-parent-002")
	child := s.createCustomer("ext-child-002")
	sub := s.createActiveSub(parent.ID)

	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeInheritance,
		InheritanceParams: &dto.SubModifyInheritanceRequest{
			ExternalCustomerIDsToInheritSubscription: []string{child.ExternalID},
		},
	}

	// First call should succeed
	_, err := s.service.Execute(ctx, sub.ID, req)
	s.Require().NoError(err)

	// Second call with same child should fail
	_, err = s.service.Execute(ctx, sub.ID, req)
	s.Require().Error(err)
}

// TestExecuteInheritance_RepeatedExternalIDCreatesOneChild verifies that an external id listed
// twice in one request gives the child a single inherited subscription.
func (s *SubscriptionModificationServiceSuite) TestExecuteInheritance_RepeatedExternalIDCreatesOneChild() {
	ctx := s.GetContext()

	parent := s.createCustomer("ext-parent-repeat")
	child := s.createCustomer("ext-child-repeat")
	sub := s.createActiveSub(parent.ID)

	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeInheritance,
		InheritanceParams: &dto.SubModifyInheritanceRequest{
			ExternalCustomerIDsToInheritSubscription: []string{child.ExternalID, child.ExternalID},
		},
	}

	_, err := s.service.Execute(ctx, sub.ID, req)
	s.Require().NoError(err)

	filter := types.NewNoLimitSubscriptionFilter()
	filter.CustomerID = child.ID
	filter.SubscriptionTypes = []types.SubscriptionType{types.SubscriptionTypeInherited}
	inherited, err := s.GetStores().SubscriptionRepo.List(ctx, filter)
	s.Require().NoError(err)
	s.Len(inherited, 1)
}

// TestExecuteInheritance_ChecksChildUnderHierarchyLock verifies that the last read of the child's
// subscriptions, which the one-parent rule is decided on, runs while the child is locked, and
// that the parent subscription row is locked before any hierarchy lock.
func (s *SubscriptionModificationServiceSuite) TestExecuteInheritance_ChecksChildUnderHierarchyLock() {
	ctx := s.GetContext()

	parent := s.createCustomer("ext-parent-locked")
	child := s.createCustomer("ext-child-locked")
	sub := s.createActiveSub(parent.ID)

	locks := newHierarchyLockRecorder(s.GetDB())
	childReads := &customerSubscriptionReadRecorder{
		Repository: s.GetStores().SubscriptionRepo,
		locks:      locks,
		customerID: child.ID,
	}
	params := s.buildServiceParams()
	params.DB = locks
	params.SubRepo = childReads
	svc := NewSubscriptionModificationService(params)

	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeInheritance,
		InheritanceParams: &dto.SubModifyInheritanceRequest{
			ExternalCustomerIDsToInheritSubscription: []string{child.ExternalID},
		},
	}

	_, err := svc.Execute(ctx, sub.ID, req)
	s.Require().NoError(err)
	s.True(childReads.lastReadUnderLock(), "one-parent check must run while the child is locked")
	s.Empty(locks.heldKeys, "locks are released when the transaction ends")

	// A plan change locks the subscription row and then the hierarchy; the same order here
	// keeps the two from deadlocking.
	s.Require().NotEmpty(locks.lockOrder)
	s.Equal("subscription_row:"+sub.ID, locks.lockOrder[0])
}

// TestExecuteInheritance_ChildHasStandaloneSubRejected verifies that a customer with an
// existing standalone subscription cannot be added as a child via the modification path.
func (s *SubscriptionModificationServiceSuite) TestExecuteInheritance_ChildHasStandaloneSubRejected() {
	ctx := s.GetContext()

	parent := s.createCustomer("ext-parent-standalone-guard")
	child := s.createCustomer("ext-child-standalone-guard")

	parentSub := s.createActiveSub(parent.ID)
	// Child already has its own standalone subscription
	_ = s.createActiveSub(child.ID)

	_, err := s.service.Execute(ctx, parentSub.ID, dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeInheritance,
		InheritanceParams: &dto.SubModifyInheritanceRequest{
			ExternalCustomerIDsToInheritSubscription: []string{child.ExternalID},
		},
	})
	s.Require().Error(err)
	s.Contains(err.Error(), "standalone or parent subscriptions")
}

// TestExecuteInheritance_SameParentCanReInheritChild verifies that the SAME parent customer
// CAN inherit the same child via a second subscription (different subscription, same parent customer).
func (s *SubscriptionModificationServiceSuite) TestExecuteInheritance_SameParentCanReInheritChild() {
	ctx := s.GetContext()

	parent := s.createCustomer("ext-parent-reinherit-ok")
	child := s.createCustomer("ext-child-reinherit-ok")

	subA := s.createActiveSub(parent.ID)
	subB := s.createActiveSub(parent.ID)

	// subA inherits child — succeeds
	_, err := s.service.Execute(ctx, subA.ID, dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeInheritance,
		InheritanceParams: &dto.SubModifyInheritanceRequest{
			ExternalCustomerIDsToInheritSubscription: []string{child.ExternalID},
		},
	})
	s.Require().NoError(err)

	// subB (same parent customer) also inherits same child — must also succeed
	_, err = s.service.Execute(ctx, subB.ID, dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeInheritance,
		InheritanceParams: &dto.SubModifyInheritanceRequest{
			ExternalCustomerIDsToInheritSubscription: []string{child.ExternalID},
		},
	})
	s.Require().NoError(err)
}

// TestExecuteInheritance_ChildAlreadyHasParentRejected verifies that a child customer
// cannot be added under a second parent if it already has an active inherited subscription.
func (s *SubscriptionModificationServiceSuite) TestExecuteInheritance_ChildAlreadyHasParentRejected() {
	ctx := s.GetContext()

	parentA := s.createCustomer("ext-parent-a-dup")
	parentB := s.createCustomer("ext-parent-b-dup")
	child := s.createCustomer("ext-child-dup")

	subA := s.createActiveSub(parentA.ID)
	subB := s.createActiveSub(parentB.ID)

	// Parent A inherits child successfully
	_, err := s.service.Execute(ctx, subA.ID, dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeInheritance,
		InheritanceParams: &dto.SubModifyInheritanceRequest{
			ExternalCustomerIDsToInheritSubscription: []string{child.ExternalID},
		},
	})
	s.Require().NoError(err)

	// Parent B tries to inherit the same child — must be rejected
	_, err = s.service.Execute(ctx, subB.ID, dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeInheritance,
		InheritanceParams: &dto.SubModifyInheritanceRequest{
			ExternalCustomerIDsToInheritSubscription: []string{child.ExternalID},
		},
	})
	s.Require().Error(err)
	s.Contains(err.Error(), "already has a parent")
}

// TestExecuteInheritance_InheritedSubCannotAddChildren verifies that calling Execute on
// an inherited subscription returns an error.
func (s *SubscriptionModificationServiceSuite) TestExecuteInheritance_InheritedSubCannotAddChildren() {
	ctx := s.GetContext()

	parent := s.createCustomer("ext-parent-003")
	child := s.createCustomer("ext-child-003")
	grandchild := s.createCustomer("ext-grandchild-003")

	parentSub := s.createActiveSub(parent.ID)

	// Create the first inheritance (parent -> child)
	_, err := s.service.Execute(ctx, parentSub.ID, dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeInheritance,
		InheritanceParams: &dto.SubModifyInheritanceRequest{
			ExternalCustomerIDsToInheritSubscription: []string{child.ExternalID},
		},
	})
	s.Require().NoError(err)

	// Find the inherited (child) subscription
	filter := types.NewNoLimitSubscriptionFilter()
	filter.CustomerID = child.ID
	subs, err := s.GetStores().SubscriptionRepo.List(ctx, filter)
	s.Require().NoError(err)
	s.Require().Len(subs, 1)
	childSub := subs[0]
	s.Equal(types.SubscriptionTypeInherited, childSub.SubscriptionType)

	// Attempting to add children to an inherited subscription should fail
	_, err = s.service.Execute(ctx, childSub.ID, dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeInheritance,
		InheritanceParams: &dto.SubModifyInheritanceRequest{
			ExternalCustomerIDsToInheritSubscription: []string{grandchild.ExternalID},
		},
	})
	s.Require().Error(err)
}

func (s *SubscriptionModificationServiceSuite) TestExecuteInheritance_RejectedWhenParentHasAutoInvoiceThreshold() {
	ctx := s.GetContext()

	parent := s.createCustomer("ext-parent-thresh-guard")
	child := s.createCustomer("ext-child-thresh-guard")
	sub := s.createActiveSub(parent.ID)
	th := decimal.RequireFromString("42")
	sub.AutoInvoiceThreshold = &th
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))

	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeInheritance,
		InheritanceParams: &dto.SubModifyInheritanceRequest{
			ExternalCustomerIDsToInheritSubscription: []string{child.ExternalID},
		},
	}

	_, err := s.service.Execute(ctx, sub.ID, req)
	s.Require().Error(err)
	s.Contains(strings.ToLower(err.Error()), "auto_invoice_threshold")

	_, err = s.service.Preview(ctx, sub.ID, req)
	s.Require().Error(err)
	s.Contains(strings.ToLower(err.Error()), "auto_invoice_threshold")
}

func (s *SubscriptionModificationServiceSuite) TestExecuteInheritance_AllowedWhenAutoInvoiceThresholdZero() {
	ctx := s.GetContext()

	parent := s.createCustomer("ext-parent-zero-thresh-ok")
	child := s.createCustomer("ext-child-zero-thresh-ok")
	sub := s.createActiveSub(parent.ID)
	z := decimal.Zero
	sub.AutoInvoiceThreshold = &z
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))

	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeInheritance,
		InheritanceParams: &dto.SubModifyInheritanceRequest{
			ExternalCustomerIDsToInheritSubscription: []string{child.ExternalID},
		},
	}

	_, err := s.service.Preview(ctx, sub.ID, req)
	s.Require().NoError(err)

	_, err = s.service.Execute(ctx, sub.ID, req)
	s.Require().NoError(err)
}

// TestExecuteRemoveInheritance_Success verifies that a child's inherited subscription
// gets cancel_at set to the parent's CurrentPeriodEnd and cancel_at_period_end=true,
// while the parent stays as type=parent.
func (s *SubscriptionModificationServiceSuite) TestExecuteRemoveInheritance_Success() {
	ctx := s.GetContext()
	_, child, parentSub, inheritedSub := s.createParentSubWithChild("ext-rp-001", "ext-rc-001")

	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeInheritance,
		InheritanceParams: &dto.SubModifyInheritanceRequest{
			Action:                      dto.InheritanceActionRemove,
			ExternalCustomerIDsToRemove: []string{child.ExternalID},
		},
	}

	resp, err := s.service.Execute(ctx, parentSub.ID, req)
	s.Require().NoError(err)
	s.Require().NotNil(resp)

	// One changed subscription: the inherited child marked for removal
	s.Require().Len(resp.ChangedResources.Subscriptions, 1)
	s.Equal(dto.ChangedSubscriptionActionUpdated, resp.ChangedResources.Subscriptions[0].Action)
	s.Equal(inheritedSub.ID, resp.ChangedResources.Subscriptions[0].ID)

	// Inherited sub should have cancel_at = parent's period end, status still active
	updated, err := s.GetStores().SubscriptionRepo.Get(ctx, inheritedSub.ID)
	s.Require().NoError(err)
	s.Equal(types.SubscriptionStatusActive, updated.SubscriptionStatus)
	s.True(updated.CancelAtPeriodEnd)
	s.Require().NotNil(updated.CancelAt)
	s.Equal(parentSub.CurrentPeriodEnd.UTC(), updated.CancelAt.UTC())

	// Parent stays type=parent
	refreshedParent, err := s.GetStores().SubscriptionRepo.Get(ctx, parentSub.ID)
	s.Require().NoError(err)
	s.Equal(types.SubscriptionTypeParent, refreshedParent.SubscriptionType)
}

// TestExecuteRemoveInheritance_NotParent verifies that calling remove on a non-parent
// subscription returns an error.
func (s *SubscriptionModificationServiceSuite) TestExecuteRemoveInheritance_NotParent() {
	ctx := s.GetContext()
	parent := s.createCustomer("ext-rp-002")
	standaloneSubOwner := s.createActiveSub(parent.ID)

	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeInheritance,
		InheritanceParams: &dto.SubModifyInheritanceRequest{
			Action:                      dto.InheritanceActionRemove,
			ExternalCustomerIDsToRemove: []string{"some-ext-id"},
		},
	}

	_, err := s.service.Execute(ctx, standaloneSubOwner.ID, req)
	s.Require().Error(err)
	s.Contains(err.Error(), "not a parent subscription")
}

// TestExecuteRemoveInheritance_ChildNotFound verifies that removing a child
// that has no inherited sub under this parent returns an error.
func (s *SubscriptionModificationServiceSuite) TestExecuteRemoveInheritance_ChildNotFound() {
	ctx := s.GetContext()
	_, _, parentSub, _ := s.createParentSubWithChild("ext-rp-003", "ext-rc-003")
	unrelated := s.createCustomer("ext-unrelated-003")

	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeInheritance,
		InheritanceParams: &dto.SubModifyInheritanceRequest{
			Action:                      dto.InheritanceActionRemove,
			ExternalCustomerIDsToRemove: []string{unrelated.ExternalID},
		},
	}

	_, err := s.service.Execute(ctx, parentSub.ID, req)
	s.Require().Error(err)
	s.Contains(err.Error(), "inherited subscription not found")
}

// TestExecuteRemoveInheritance_AlreadyScheduled verifies that calling remove twice
// on the same child returns an error on the second call.
func (s *SubscriptionModificationServiceSuite) TestExecuteRemoveInheritance_AlreadyScheduled() {
	ctx := s.GetContext()
	_, child, parentSub, _ := s.createParentSubWithChild("ext-rp-004", "ext-rc-004")

	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeInheritance,
		InheritanceParams: &dto.SubModifyInheritanceRequest{
			Action:                      dto.InheritanceActionRemove,
			ExternalCustomerIDsToRemove: []string{child.ExternalID},
		},
	}

	// First call should succeed
	_, err := s.service.Execute(ctx, parentSub.ID, req)
	s.Require().NoError(err)

	// Second call should fail
	_, err = s.service.Execute(ctx, parentSub.ID, req)
	s.Require().Error(err)
	s.Contains(err.Error(), "already scheduled for removal")
}

// TestPreviewRemoveInheritance_Success verifies that preview returns the expected
// changed subscriptions without writing to the database.
func (s *SubscriptionModificationServiceSuite) TestPreviewRemoveInheritance_Success() {
	ctx := s.GetContext()
	_, child, parentSub, inheritedSub := s.createParentSubWithChild("ext-rp-005", "ext-rc-005")

	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeInheritance,
		InheritanceParams: &dto.SubModifyInheritanceRequest{
			Action:                      dto.InheritanceActionRemove,
			ExternalCustomerIDsToRemove: []string{child.ExternalID},
		},
	}

	resp, err := s.service.Preview(ctx, parentSub.ID, req)
	s.Require().NoError(err)
	s.Require().NotNil(resp)

	// Should show one changed subscription with effective date = parent period end
	s.Require().Len(resp.ChangedResources.Subscriptions, 1)
	cs := resp.ChangedResources.Subscriptions[0]
	s.Equal(inheritedSub.ID, cs.ID)
	s.Equal(dto.ChangedSubscriptionActionUpdated, cs.Action)
	s.Require().NotNil(cs.CurrentPeriodEnd)
	s.Equal(parentSub.CurrentPeriodEnd.UTC(), cs.CurrentPeriodEnd.UTC())

	// Preview must NOT have written to the DB
	notChanged, err := s.GetStores().SubscriptionRepo.Get(ctx, inheritedSub.ID)
	s.Require().NoError(err)
	s.Nil(notChanged.CancelAt, "preview must not persist cancel_at")
	s.False(notChanged.CancelAtPeriodEnd, "preview must not persist cancel_at_period_end")
}

// ─────────────────────────────────────────────
// Quantity change tests
// ─────────────────────────────────────────────

// TestExecuteQuantityChange_VersionsLineItem verifies that after Execute, the old line item
// has EndDate set and a new one is created with the updated quantity.
func (s *SubscriptionModificationServiceSuite) TestExecuteQuantityChange_VersionsLineItem() {
	ctx := s.GetContext()

	cust := s.createCustomer("ext-qty-001")
	sub := s.createActiveSub(cust.ID)
	oldQty := decimal.NewFromInt(5)
	li := s.createFixedLineItem(sub.ID, cust.ID, oldQty, types.InvoiceCadenceArrear)

	newQty := decimal.NewFromInt(10)
	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeQuantityChange,
		QuantityChangeParams: &dto.SubModifyQuantityChangeRequest{
			LineItems: []dto.LineItemQuantityChange{
				{ID: li.ID, Quantity: newQty},
			},
		},
	}

	resp, err := s.service.Execute(ctx, sub.ID, req)
	s.Require().NoError(err)
	s.Require().NotNil(resp)

	// Response should have exactly 2 changed line items (ended + created)
	s.Require().Len(resp.ChangedResources.LineItems, 2)

	actions := make(map[string]int)
	for _, cli := range resp.ChangedResources.LineItems {
		actions[string(cli.ChangeAction)]++
	}
	s.Equal(1, actions[string(dto.ChangedLineItemActionEnded)], "expected one 'ended' entry")
	s.Equal(1, actions[string(dto.ChangedLineItemActionCreated)], "expected one 'created' entry")

	// Verify old line item has EndDate set in the store
	oldLI, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, li.ID)
	s.Require().NoError(err)
	s.False(oldLI.EndDate.IsZero(), "old line item EndDate should be set after execute")

	// Verify new line item exists with updated quantity
	var newLIID string
	for _, cli := range resp.ChangedResources.LineItems {
		if cli.ChangeAction == dto.ChangedLineItemActionCreated {
			newLIID = cli.ID
		}
	}
	s.Require().NotEmpty(newLIID)
	newLI, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, newLIID)
	s.Require().NoError(err)
	s.True(newQty.Equal(newLI.Quantity), "new line item should have updated quantity")
}

// TestExecuteQuantityChange_PreservesFiniteEndDate verifies that a replacement line item
// keeps the source item's finite EndDate (not cleared to open-ended).
func (s *SubscriptionModificationServiceSuite) TestExecuteQuantityChange_PreservesFiniteEndDate() {
	ctx := s.GetContext()
	periodStart := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	periodEnd := periodStart.AddDate(0, 1, 0)
	lineEnd := periodStart.Add(20 * 24 * time.Hour)
	effectiveDate := periodStart.Add(10 * 24 * time.Hour)

	cust := s.createCustomer("ext-qty-finite-end")
	sub := s.createActiveSub(cust.ID)
	s.setSubPeriod(sub.ID, periodStart, periodEnd)

	li := s.createFixedLineItem(sub.ID, cust.ID, decimal.NewFromInt(5), types.InvoiceCadenceArrear)
	stored, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, li.ID)
	s.Require().NoError(err)
	stored.StartDate = periodStart
	stored.EndDate = lineEnd
	s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Update(ctx, stored))

	resp, err := s.service.Execute(ctx, sub.ID, dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeQuantityChange,
		QuantityChangeParams: &dto.SubModifyQuantityChangeRequest{
			LineItems: []dto.LineItemQuantityChange{
				{ID: li.ID, Quantity: decimal.NewFromInt(8), EffectiveDate: &effectiveDate},
			},
		},
	})
	s.Require().NoError(err)
	s.Require().NotNil(resp)

	var newLIID string
	for _, cli := range resp.ChangedResources.LineItems {
		if cli.ChangeAction == dto.ChangedLineItemActionCreated {
			newLIID = cli.ID
		}
	}
	s.Require().NotEmpty(newLIID)

	newLI, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, newLIID)
	s.Require().NoError(err)
	s.True(newLI.EndDate.Equal(lineEnd), "replacement must keep original finite EndDate; got %v want %v", newLI.EndDate, lineEnd)
	s.True(newLI.StartDate.Equal(effectiveDate))
}

// TestExecuteQuantityChange_WrongSubscriptionRejected verifies that providing a line item
// from a different subscription returns an error.
func (s *SubscriptionModificationServiceSuite) TestExecuteQuantityChange_WrongSubscriptionRejected() {
	ctx := s.GetContext()

	cust := s.createCustomer("ext-qty-002")
	sub1 := s.createActiveSub(cust.ID)
	sub2 := s.createActiveSub(cust.ID)

	// Create a line item belonging to sub2
	li := s.createFixedLineItem(sub2.ID, cust.ID, decimal.NewFromInt(3), types.InvoiceCadenceArrear)

	// Execute against sub1 with sub2's line item
	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeQuantityChange,
		QuantityChangeParams: &dto.SubModifyQuantityChangeRequest{
			LineItems: []dto.LineItemQuantityChange{
				{ID: li.ID, Quantity: decimal.NewFromInt(7)},
			},
		},
	}

	_, err := s.service.Execute(ctx, sub1.ID, req)
	s.Require().Error(err)
}

// TestPreviewQuantityChange_DoesNotPersist verifies that after Preview, the original line item
// is unchanged (EndDate still zero).
func (s *SubscriptionModificationServiceSuite) TestPreviewQuantityChange_DoesNotPersist() {
	ctx := s.GetContext()

	cust := s.createCustomer("ext-qty-003")
	sub := s.createActiveSub(cust.ID)
	li := s.createFixedLineItem(sub.ID, cust.ID, decimal.NewFromInt(5), types.InvoiceCadenceArrear)

	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeQuantityChange,
		QuantityChangeParams: &dto.SubModifyQuantityChangeRequest{
			LineItems: []dto.LineItemQuantityChange{
				{ID: li.ID, Quantity: decimal.NewFromInt(10)},
			},
		},
	}

	resp, err := s.service.Preview(ctx, sub.ID, req)
	s.Require().NoError(err)
	s.Require().NotNil(resp)

	// Original line item should be untouched in store
	origLI, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, li.ID)
	s.Require().NoError(err)
	s.True(origLI.EndDate.IsZero(), "Preview must not persist changes; EndDate should still be zero")
}

// TestExecuteQuantityChange_InvalidRequestRejected verifies that empty LineItems or a
// negative quantity are rejected with validation errors.
func (s *SubscriptionModificationServiceSuite) TestExecuteQuantityChange_InvalidRequestRejected() {
	ctx := s.GetContext()

	cust := s.createCustomer("ext-qty-004")
	sub := s.createActiveSub(cust.ID)
	li := s.createFixedLineItem(sub.ID, cust.ID, decimal.NewFromInt(5), types.InvoiceCadenceArrear)

	// Empty line items slice
	_, err := s.service.Execute(ctx, sub.ID, dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeQuantityChange,
		QuantityChangeParams: &dto.SubModifyQuantityChangeRequest{
			LineItems: []dto.LineItemQuantityChange{},
		},
	})
	s.Require().Error(err, "empty LineItems should be rejected")

	// Negative quantity
	_, err = s.service.Execute(ctx, sub.ID, dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeQuantityChange,
		QuantityChangeParams: &dto.SubModifyQuantityChangeRequest{
			LineItems: []dto.LineItemQuantityChange{
				{ID: li.ID, Quantity: decimal.NewFromInt(-1)},
			},
		},
	})
	s.Require().Error(err, "negative quantity should be rejected")
	s.Contains(err.Error(), "non-negative")
}

// TestExecuteQuantityChange_EffectiveDateOutsideLineItemWindowRejected verifies that
// effective_date must fall within each line item's active window [StartDate, lineEnd),
// where an open-ended line item uses the subscription's current period end.
func (s *SubscriptionModificationServiceSuite) TestExecuteQuantityChange_EffectiveDateOutsideLineItemWindowRejected() {
	ctx := s.GetContext()
	periodStart := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	periodEnd := periodStart.AddDate(0, 1, 0)

	cust := s.createCustomer("ext-qty-line-window-exec")
	sub := s.createActiveSub(cust.ID)
	s.setSubPeriod(sub.ID, periodStart, periodEnd)

	li := s.createFixedLineItem(sub.ID, cust.ID, decimal.NewFromInt(5), types.InvoiceCadenceArrear)
	stored, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, li.ID)
	s.Require().NoError(err)
	lineStart := periodStart.Add(10 * 24 * time.Hour)
	stored.StartDate = lineStart
	s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Update(ctx, stored))

	effectiveBeforeLine := periodStart.Add(5 * 24 * time.Hour)
	_, err = s.service.Execute(ctx, sub.ID, dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeQuantityChange,
		QuantityChangeParams: &dto.SubModifyQuantityChangeRequest{
			LineItems: []dto.LineItemQuantityChange{
				{ID: li.ID, Quantity: (decimal.NewFromInt(8)), EffectiveDate: &effectiveBeforeLine},
			},
		},
	})
	s.Require().Error(err, "effective date before line item start should be rejected")

	stored2, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, li.ID)
	s.Require().NoError(err)
	stored2.StartDate = periodStart
	stored2.EndDate = periodStart.Add(15 * 24 * time.Hour)
	s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Update(ctx, stored2))

	effectiveAfterLineEnd := periodStart.Add(20 * 24 * time.Hour)
	_, err = s.service.Execute(ctx, sub.ID, dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeQuantityChange,
		QuantityChangeParams: &dto.SubModifyQuantityChangeRequest{
			LineItems: []dto.LineItemQuantityChange{
				{ID: li.ID, Quantity: (decimal.NewFromInt(9)), EffectiveDate: &effectiveAfterLineEnd},
			},
		},
	})
	s.Require().Error(err, "effective date at or after line item end should be rejected")
}

// TestPreviewQuantityChange_EffectiveDateOutsideLineItemWindowRejected mirrors
// TestExecuteQuantityChange_EffectiveDateOutsideLineItemWindowRejected for Preview.
func (s *SubscriptionModificationServiceSuite) TestPreviewQuantityChange_EffectiveDateOutsideLineItemWindowRejected() {
	ctx := s.GetContext()
	periodStart := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	periodEnd := periodStart.AddDate(0, 1, 0)

	cust := s.createCustomer("ext-qty-line-window-preview")
	sub := s.createActiveSub(cust.ID)
	s.setSubPeriod(sub.ID, periodStart, periodEnd)

	li := s.createFixedLineItem(sub.ID, cust.ID, decimal.NewFromInt(5), types.InvoiceCadenceArrear)
	stored, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, li.ID)
	s.Require().NoError(err)
	lineStart := periodStart.Add(10 * 24 * time.Hour)
	stored.StartDate = lineStart
	s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Update(ctx, stored))

	effectiveBeforeLine := periodStart.Add(5 * 24 * time.Hour)
	_, err = s.service.Preview(ctx, sub.ID, dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeQuantityChange,
		QuantityChangeParams: &dto.SubModifyQuantityChangeRequest{
			LineItems: []dto.LineItemQuantityChange{
				{ID: li.ID, Quantity: (decimal.NewFromInt(8)), EffectiveDate: &effectiveBeforeLine},
			},
		},
	})
	s.Require().Error(err, "effective date before line item start should be rejected (preview)")

	stored2, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, li.ID)
	s.Require().NoError(err)
	stored2.StartDate = periodStart
	stored2.EndDate = periodStart.Add(15 * 24 * time.Hour)
	s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Update(ctx, stored2))

	effectiveAfterLineEnd := periodStart.Add(20 * 24 * time.Hour)
	_, err = s.service.Preview(ctx, sub.ID, dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeQuantityChange,
		QuantityChangeParams: &dto.SubModifyQuantityChangeRequest{
			LineItems: []dto.LineItemQuantityChange{
				{ID: li.ID, Quantity: (decimal.NewFromInt(9)), EffectiveDate: &effectiveAfterLineEnd},
			},
		},
	})
	s.Require().Error(err, "effective date at or after line item end should be rejected (preview)")
}

// ─────────────────────────────────────────────
// Multi-line-item tests
// ─────────────────────────────────────────────

// TestExecuteQuantityChange_MultiLineItem_MixedCadence verifies that in a single Execute
// call with one ADVANCE and one ARREAR line item, the ADVANCE item generates a proration
// invoice while the ARREAR item does not.
func (s *SubscriptionModificationServiceSuite) TestExecuteQuantityChange_MultiLineItem_MixedCadence() {
	ctx := s.GetContext()
	effectiveDate := s.GetNow().AddDate(0, 0, 10)

	cust := s.createCustomer("multi-mixed-001")
	sub := s.createActiveSub(cust.ID)

	advPrice := s.createFixedPrice(decimal.NewFromInt(50), types.InvoiceCadenceAdvance)
	arrPrice := s.createFixedPrice(decimal.NewFromInt(30), types.InvoiceCadenceArrear)

	advLI := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, advPrice.ID)
	arrLI := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(2), types.InvoiceCadenceArrear, arrPrice.ID)

	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeQuantityChange,
		QuantityChangeParams: &dto.SubModifyQuantityChangeRequest{
			LineItems: []dto.LineItemQuantityChange{
				{ID: advLI.ID, Quantity: (decimal.NewFromInt(3)), EffectiveDate: &effectiveDate},
				{ID: arrLI.ID, Quantity: (decimal.NewFromInt(5)), EffectiveDate: &effectiveDate},
			},
		},
	}
	resp, err := s.service.Execute(ctx, sub.ID, req)
	s.Require().NoError(err)
	s.Require().NotNil(resp)

	s.Len(resp.ChangedResources.LineItems, 4)

	s.Require().Len(resp.ChangedResources.Invoices, 1)
	s.Equal(dto.ChangedInvoiceActionCreated, resp.ChangedResources.Invoices[0].Action)
	s.NotEqual(dto.ChangedInvoiceStatusFromPaymentStatus(types.PaymentStatusFailed), resp.ChangedResources.Invoices[0].Status)
	s.Require().NotNil(resp.ChangedResources.Invoices[0].Invoice)
}

// TestExecuteQuantityChange_MultiLineItem_AtomicRollback verifies that a batch aborts
// when a line item ID cannot be resolved. The invalid change is listed first so the
// service never mutates the valid line item; note that MockPostgresClient.WithTx does not
// simulate SQL rollback, so "valid row then missing row" ordering cannot assert full
// atomicity in this suite (that behavior depends on a real postgres transaction).
func (s *SubscriptionModificationServiceSuite) TestExecuteQuantityChange_MultiLineItem_AtomicRollback() {
	ctx := s.GetContext()
	effectiveDate := s.GetNow().AddDate(0, 0, 5)

	cust := s.createCustomer("multi-rollback-001")
	sub := s.createActiveSub(cust.ID)

	p := s.createFixedPrice(decimal.NewFromInt(50), types.InvoiceCadenceAdvance)
	li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(2), types.InvoiceCadenceAdvance, p.ID)

	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeQuantityChange,
		QuantityChangeParams: &dto.SubModifyQuantityChangeRequest{
			LineItems: []dto.LineItemQuantityChange{
				{ID: "nonexistent-id-xyz", Quantity: (decimal.NewFromInt(3)), EffectiveDate: &effectiveDate},
				{ID: li.ID, Quantity: (decimal.NewFromInt(5)), EffectiveDate: &effectiveDate},
			},
		},
	}
	_, err := s.service.Execute(ctx, sub.ID, req)
	s.Require().Error(err, "should fail when a line item ID in the batch is invalid")

	orig, getErr := s.GetStores().SubscriptionLineItemRepo.Get(ctx, li.ID)
	s.Require().NoError(getErr)
	s.True(orig.EndDate.IsZero(), "line item must not be ended when the batch aborts before processing it")

	filter := types.NewNoLimitInvoiceFilter()
	filter.SubscriptionID = sub.ID
	invoices, listErr := s.GetStores().InvoiceRepo.List(ctx, filter)
	s.Require().NoError(listErr)
	s.Empty(invoices, "no invoices should exist when the batch fails before proration")
}

// ─────────────────────────────────────────────
// Preview tests (table-driven)
// ─────────────────────────────────────────────

// TestPreviewQuantityChange verifies that Preview returns the correct placeholder IDs
// and status values, and that no persistent store is mutated.
func (s *SubscriptionModificationServiceSuite) TestPreviewQuantityChange() {
	type tc struct {
		name              string
		oldQty            decimal.Decimal
		newQty            decimal.Decimal
		cadence           types.InvoiceCadence
		wantLineItems     int
		wantInvoiceID     string
		wantInvoiceStatus string
	}
	cases := []tc{
		{
			name:              "upgrade_advance",
			oldQty:            decimal.NewFromInt(1),
			newQty:            decimal.NewFromInt(3),
			cadence:           types.InvoiceCadenceAdvance,
			wantLineItems:     2,
			wantInvoiceID:     "(preview-invoice)",
			wantInvoiceStatus: "preview",
		},
		{
			name:              "downgrade_advance",
			oldQty:            decimal.NewFromInt(3),
			newQty:            decimal.NewFromInt(1),
			cadence:           types.InvoiceCadenceAdvance,
			wantLineItems:     2,
			wantInvoiceID:     "(preview-wallet-credit)",
			wantInvoiceStatus: "preview",
		},
		{
			name:          "same_qty",
			oldQty:        decimal.NewFromInt(5),
			newQty:        decimal.NewFromInt(5),
			cadence:       types.InvoiceCadenceAdvance,
			wantLineItems: 0,
			wantInvoiceID: "",
		},
		{
			name:          "arrear_increase",
			oldQty:        decimal.NewFromInt(1),
			newQty:        decimal.NewFromInt(5),
			cadence:       types.InvoiceCadenceArrear,
			wantLineItems: 2,
			wantInvoiceID: "",
		},
	}

	for _, tc := range cases {
		s.Run(tc.name, func() {
			ctx := s.GetContext()
			effectiveDate := s.GetNow().AddDate(0, 0, 10)

			cust := s.createCustomer("prev-" + tc.name)
			sub := s.createActiveSub(cust.ID)
			p := s.createFixedPrice(decimal.NewFromInt(50), tc.cadence)
			li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, tc.oldQty, tc.cadence, p.ID)

			req := dto.ExecuteSubscriptionModifyRequest{
				Type: dto.SubscriptionModifyTypeQuantityChange,
				QuantityChangeParams: &dto.SubModifyQuantityChangeRequest{
					LineItems: []dto.LineItemQuantityChange{
						{ID: li.ID, Quantity: (tc.newQty), EffectiveDate: &effectiveDate},
					},
				},
			}
			resp, err := s.service.Preview(ctx, sub.ID, req)
			s.Require().NoError(err)
			s.Require().NotNil(resp)

			s.Len(resp.ChangedResources.LineItems, tc.wantLineItems)

			orig, getErr := s.GetStores().SubscriptionLineItemRepo.Get(ctx, li.ID)
			s.Require().NoError(getErr)
			s.True(orig.EndDate.IsZero(),
				"Preview must not mutate the line item EndDate (tc=%s)", tc.name)

			filter := types.NewNoLimitInvoiceFilter()
			filter.SubscriptionID = sub.ID
			invoices, listErr := s.GetStores().InvoiceRepo.List(ctx, filter)
			s.Require().NoError(listErr)
			s.Empty(invoices, "Preview must not persist any invoice (tc=%s)", tc.name)

			wallets, _ := s.GetStores().WalletRepo.GetWalletsByCustomerID(ctx, cust.ID)
			var totalBal decimal.Decimal
			for _, w := range wallets {
				totalBal = totalBal.Add(w.Balance)
			}
			s.True(totalBal.IsZero(), "Preview must not create wallet credits (tc=%s)", tc.name)

			if tc.wantInvoiceID == "" {
				s.Empty(resp.ChangedResources.Invoices,
					"expected no invoice entry in response (tc=%s)", tc.name)
			} else {
				s.Require().Len(resp.ChangedResources.Invoices, 1)
				inv := resp.ChangedResources.Invoices[0]
				s.Equal(tc.wantInvoiceID, inv.ID)
				s.Equal(dto.ChangedInvoiceStatus(tc.wantInvoiceStatus), inv.Status)
				switch tc.wantInvoiceID {
				case "(preview-invoice)":
					s.Require().NotNil(inv.Invoice, "preview upgrade should include synthetic invoice")
					s.Require().NotNil(inv.Invoice.SubscriptionID)
					s.Equal(sub.ID, *inv.Invoice.SubscriptionID)
					s.Equal(cust.ID, inv.Invoice.CustomerID)
				case "(preview-wallet-credit)":
					s.Require().NotNil(inv.WalletTransaction, "preview downgrade should include synthetic wallet tx")
					s.Equal(cust.ID, inv.WalletTransaction.CustomerID)
				}
			}
		})
	}
}

// ─────────────────────────────────────────────
// Proration math regression tests
// ─────────────────────────────────────────────

// TestProrationMath_Upgrade pins upgrade proration to a deterministic value using a
// fixed 31-day billing period (January 2026).
func (s *SubscriptionModificationServiceSuite) TestProrationMath_Upgrade() {
	periodStart := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	periodEnd := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	effectivePeriodEnd := periodEnd.Add(-time.Second)

	type tc struct {
		name          string
		oldQty        decimal.Decimal
		newQty        decimal.Decimal
		pricePerUnit  decimal.Decimal
		effectiveDate time.Time
	}
	cases := []tc{
		{
			name:          "15_days_remaining",
			oldQty:        decimal.NewFromInt(1),
			newQty:        decimal.NewFromInt(3),
			pricePerUnit:  decimal.NewFromInt(50),
			effectiveDate: time.Date(2026, 1, 16, 0, 0, 0, 0, time.UTC),
		},
		{
			name:          "1_day_remaining",
			oldQty:        decimal.NewFromInt(1),
			newQty:        decimal.NewFromInt(2),
			pricePerUnit:  decimal.NewFromInt(100),
			effectiveDate: time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC),
		},
		{
			name:          "full_period",
			oldQty:        decimal.NewFromInt(1),
			newQty:        decimal.NewFromInt(3),
			pricePerUnit:  decimal.NewFromInt(50),
			effectiveDate: periodStart,
		},
	}

	for _, tc := range cases {
		s.Run(tc.name, func() {
			ctx := s.GetContext()

			totalSec := decimal.NewFromFloat(effectivePeriodEnd.Sub(periodStart).Seconds())
			remainingSec := decimal.NewFromFloat(effectivePeriodEnd.Sub(tc.effectiveDate).Seconds())
			if remainingSec.LessThan(decimal.Zero) {
				remainingSec = decimal.Zero
			}
			coeff := remainingSec.Div(totalSec)
			qtyDelta := tc.newQty.Sub(tc.oldQty)
			expectedAmt := qtyDelta.Mul(tc.pricePerUnit).Mul(coeff)

			cust := s.createCustomer("math-" + tc.name)
			sub := s.createActiveSub(cust.ID)
			s.setSubPeriod(sub.ID, periodStart, periodEnd)

			p := s.createFixedPrice(tc.pricePerUnit, types.InvoiceCadenceAdvance)
			li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, tc.oldQty, types.InvoiceCadenceAdvance, p.ID)
			storedLI, updErr := s.GetStores().SubscriptionLineItemRepo.Get(ctx, li.ID)
			s.Require().NoError(updErr)
			storedLI.StartDate = periodStart
			storedLI.EndDate = time.Time{}
			s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Update(ctx, storedLI))

			req := dto.ExecuteSubscriptionModifyRequest{
				Type: dto.SubscriptionModifyTypeQuantityChange,
				QuantityChangeParams: &dto.SubModifyQuantityChangeRequest{
					LineItems: []dto.LineItemQuantityChange{
						{ID: li.ID, Quantity: (tc.newQty), EffectiveDate: &tc.effectiveDate},
					},
				},
			}
			resp, err := s.service.Execute(ctx, sub.ID, req)
			s.Require().NoError(err)
			s.Require().NotNil(resp)
			s.Require().Len(resp.ChangedResources.Invoices, 1)

			inv := resp.ChangedResources.Invoices[0]
			s.Equal(dto.ChangedInvoiceActionCreated, inv.Action)
			s.NotEqual(dto.ChangedInvoiceStatusFromPaymentStatus(types.PaymentStatusFailed), inv.Status)
			s.Require().NotNil(inv.Invoice)

			realInv, fetchErr := s.GetStores().InvoiceRepo.Get(ctx, inv.ID)
			s.Require().NoError(fetchErr)

			tolerance := decimal.NewFromFloat(0.01)
			diff := realInv.AmountDue.Sub(expectedAmt).Abs()
			s.True(diff.LessThanOrEqual(tolerance),
				"invoice amount %s should be ≈ %s (diff=%s, tc=%s)",
				realInv.AmountDue.String(), expectedAmt.String(), diff.String(), tc.name)
		})
	}
}

// ─────────────────────────────────────────────
// Guard condition tests
// ─────────────────────────────────────────────

// TestExecuteQuantityChange_NonFixedPriceRejected verifies that attempting to change
// the quantity of a USAGE-type line item returns a validation error.
func (s *SubscriptionModificationServiceSuite) TestExecuteQuantityChange_NonFixedPriceRejected() {
	ctx := s.GetContext()
	effectiveDate := s.GetNow().AddDate(0, 0, 5)

	cust := s.createCustomer("guard-usage-001")
	sub := s.createActiveSub(cust.ID)

	li := &subscription.SubscriptionLineItem{
		ID:             types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
		BaseModel:      types.GetDefaultBaseModel(ctx),
		SubscriptionID: sub.ID,
		CustomerID:     cust.ID,
		PriceID:        types.GenerateUUID(),
		PriceType:      types.PRICE_TYPE_USAGE,
		Quantity:       decimal.NewFromInt(1),
		Currency:       "USD",
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear,
		StartDate:      s.GetNow(),
		EntityType:     types.SubscriptionLineItemEntityTypePlan,
	}
	s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))

	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeQuantityChange,
		QuantityChangeParams: &dto.SubModifyQuantityChangeRequest{
			LineItems: []dto.LineItemQuantityChange{
				{ID: li.ID, Quantity: (decimal.NewFromInt(3)), EffectiveDate: &effectiveDate},
			},
		},
	}
	_, err := s.service.Execute(ctx, sub.ID, req)
	s.Require().Error(err)
	s.Contains(err.Error(), "not a fixed-price item")
}

// TestExecuteQuantityChange_InactiveLineItemRejected verifies that attempting to change
// the quantity of a non-published line item returns a validation error.
func (s *SubscriptionModificationServiceSuite) TestExecuteQuantityChange_InactiveLineItemRejected() {
	ctx := s.GetContext()
	effectiveDate := s.GetNow().AddDate(0, 0, 5)

	cust := s.createCustomer("guard-inactive-001")
	sub := s.createActiveSub(cust.ID)

	li := &subscription.SubscriptionLineItem{
		ID:             types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
		BaseModel:      types.GetDefaultBaseModel(ctx),
		SubscriptionID: sub.ID,
		CustomerID:     cust.ID,
		PriceID:        types.GenerateUUID(),
		PriceType:      types.PRICE_TYPE_FIXED,
		Quantity:       decimal.NewFromInt(2),
		Currency:       "USD",
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear,
		StartDate:      s.GetNow(),
		EntityType:     types.SubscriptionLineItemEntityTypePlan,
	}
	s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))

	li.Status = types.StatusArchived
	s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Update(ctx, li))

	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeQuantityChange,
		QuantityChangeParams: &dto.SubModifyQuantityChangeRequest{
			LineItems: []dto.LineItemQuantityChange{
				{ID: li.ID, Quantity: (decimal.NewFromInt(5)), EffectiveDate: &effectiveDate},
			},
		},
	}
	_, err := s.service.Execute(ctx, sub.ID, req)
	s.Require().Error(err)
	s.Contains(err.Error(), "not active")
}

// ─────────────────────────────────────────────
// Validation tests
// ─────────────────────────────────────────────

// TestExecute_UnknownTypeRejected verifies that an unknown modification type returns a
// validation error.
func (s *SubscriptionModificationServiceSuite) TestExecute_UnknownTypeRejected() {
	ctx := s.GetContext()

	cust := s.createCustomer("ext-unknown-001")
	sub := s.createActiveSub(cust.ID)

	_, err := s.service.Execute(ctx, sub.ID, dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyType("unknown"),
	})
	s.Require().Error(err)
}

// ─────────────────────────────────────────────
// Sub-feature: Trial End Modification
// ─────────────────────────────────────────────

func (s *SubscriptionModificationServiceSuite) createTrialingSub(customerID string) *subscription.Subscription {
	ctx := s.GetContext()
	now := s.GetNow()
	p := s.createPlan()
	trialStart := now
	trialEnd := now.AddDate(0, 0, 14)
	sub := &subscription.Subscription{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION),
		BaseModel:          types.GetDefaultBaseModel(ctx),
		CustomerID:         customerID,
		PlanID:             p.ID,
		Currency:           "USD",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		BillingAnchor:      now,
		SubscriptionStatus: types.SubscriptionStatusTrialing,
		SubscriptionType:   types.SubscriptionTypeStandalone,
		CurrentPeriodStart: trialStart,
		CurrentPeriodEnd:   trialEnd,
		StartDate:          now,
		TrialStart:         &trialStart,
		TrialEnd:           &trialEnd,
	}
	s.Require().NoError(s.GetStores().SubscriptionRepo.Create(ctx, sub))
	return sub
}

func (s *SubscriptionModificationServiceSuite) TestTrialEnd_RejectsNonTrialingSub() {
	ctx := s.GetContext()
	cust := s.createCustomer("ext-trial-001")
	sub := s.createActiveSub(cust.ID)

	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeTrialEnd,
		TrialEndParams: &dto.SubModifyTrialEndRequest{
			Action: dto.TrialEndActionImmediate,
		},
	}
	_, err := s.service.Execute(ctx, sub.ID, req)
	s.Require().Error(err)
	s.Contains(err.Error(), "not in trialing status")
}

func (s *SubscriptionModificationServiceSuite) TestTrialEnd_PreviewRejectsNonTrialing() {
	ctx := s.GetContext()
	cust := s.createCustomer("ext-trial-002")
	sub := s.createActiveSub(cust.ID)

	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeTrialEnd,
		TrialEndParams: &dto.SubModifyTrialEndRequest{
			Action: dto.TrialEndActionImmediate,
		},
	}
	_, err := s.service.Preview(ctx, sub.ID, req)
	s.Require().Error(err)
	s.Contains(err.Error(), "not in trialing status")
}

func (s *SubscriptionModificationServiceSuite) TestTrialEnd_ValidationMissingParams() {
	ctx := s.GetContext()
	cust := s.createCustomer("ext-trial-003")
	sub := s.createTrialingSub(cust.ID)

	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeTrialEnd,
	}
	_, err := s.service.Execute(ctx, sub.ID, req)
	s.Require().Error(err)
	s.Contains(err.Error(), "trial_end_params is required")
}

func (s *SubscriptionModificationServiceSuite) TestTrialEnd_ScheduledDateRequiresDate() {
	ctx := s.GetContext()
	cust := s.createCustomer("ext-trial-004")
	sub := s.createTrialingSub(cust.ID)

	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeTrialEnd,
		TrialEndParams: &dto.SubModifyTrialEndRequest{
			Action: dto.TrialEndActionScheduledDate,
		},
	}
	_, err := s.service.Execute(ctx, sub.ID, req)
	s.Require().Error(err)
	s.Contains(err.Error(), "new_trial_end is required")
}

func (s *SubscriptionModificationServiceSuite) TestTrialEnd_ScheduledDateRejectsPast() {
	ctx := s.GetContext()
	cust := s.createCustomer("ext-trial-005")
	sub := s.createTrialingSub(cust.ID)

	pastDate := time.Now().UTC().Add(-24 * time.Hour)
	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeTrialEnd,
		TrialEndParams: &dto.SubModifyTrialEndRequest{
			Action:      dto.TrialEndActionScheduledDate,
			NewTrialEnd: &pastDate,
		},
	}
	_, err := s.service.Execute(ctx, sub.ID, req)
	s.Require().Error(err)
	s.Contains(err.Error(), "new_trial_end must be in the future")
}

func (s *SubscriptionModificationServiceSuite) TestTrialEnd_ScheduledDateExtend() {
	ctx := s.GetContext()
	cust := s.createCustomer("ext-trial-006")
	sub := s.createTrialingSub(cust.ID)
	originalTrialEnd := *sub.TrialEnd

	newEnd := originalTrialEnd.AddDate(0, 0, 7)
	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeTrialEnd,
		TrialEndParams: &dto.SubModifyTrialEndRequest{
			Action:      dto.TrialEndActionScheduledDate,
			NewTrialEnd: &newEnd,
		},
	}
	resp, err := s.service.Execute(ctx, sub.ID, req)
	s.Require().NoError(err)
	s.Require().NotNil(resp)

	// Verify subscription was updated
	updated, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
	s.Require().NoError(err)
	s.Equal(types.SubscriptionStatusTrialing, updated.SubscriptionStatus)
	s.True(updated.TrialEnd.Equal(newEnd))
	s.True(updated.CurrentPeriodEnd.Equal(newEnd))

	// Verify changed resources
	s.Require().Len(resp.ChangedResources.Subscriptions, 1)
	s.Equal(sub.ID, resp.ChangedResources.Subscriptions[0].ID)
	s.Equal(dto.ChangedSubscriptionActionUpdated, resp.ChangedResources.Subscriptions[0].Action)
}

func (s *SubscriptionModificationServiceSuite) TestTrialEnd_ScheduledDateReduce() {
	ctx := s.GetContext()
	cust := s.createCustomer("ext-trial-007")
	sub := s.createTrialingSub(cust.ID)

	// Reduce by 7 days but still in the future
	newEnd := time.Now().UTC().Add(24 * time.Hour)
	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeTrialEnd,
		TrialEndParams: &dto.SubModifyTrialEndRequest{
			Action:      dto.TrialEndActionScheduledDate,
			NewTrialEnd: &newEnd,
		},
	}
	resp, err := s.service.Execute(ctx, sub.ID, req)
	s.Require().NoError(err)
	s.Require().NotNil(resp)

	updated, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
	s.Require().NoError(err)
	s.Equal(types.SubscriptionStatusTrialing, updated.SubscriptionStatus)
	s.True(updated.TrialEnd.Equal(newEnd))
	s.True(updated.CurrentPeriodEnd.Equal(newEnd))
}

func (s *SubscriptionModificationServiceSuite) TestTrialEnd_PreviewScheduledDate() {
	ctx := s.GetContext()
	cust := s.createCustomer("ext-trial-008")
	sub := s.createTrialingSub(cust.ID)
	originalTrialEnd := *sub.TrialEnd

	newEnd := originalTrialEnd.AddDate(0, 0, 7)
	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeTrialEnd,
		TrialEndParams: &dto.SubModifyTrialEndRequest{
			Action:      dto.TrialEndActionScheduledDate,
			NewTrialEnd: &newEnd,
		},
	}
	resp, err := s.service.Preview(ctx, sub.ID, req)
	s.Require().NoError(err)
	s.Require().NotNil(resp)

	// Preview should NOT mutate the subscription
	unchanged, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
	s.Require().NoError(err)
	s.True(unchanged.TrialEnd.Equal(originalTrialEnd))

	s.Require().Len(resp.ChangedResources.Subscriptions, 1)
	s.Equal(dto.ChangedSubscriptionActionUpdated, resp.ChangedResources.Subscriptions[0].Action)
}

func (s *SubscriptionModificationServiceSuite) TestTrialEnd_PreviewImmediate() {
	ctx := s.GetContext()
	cust := s.createCustomer("ext-trial-009")
	sub := s.createTrialingSub(cust.ID)
	originalTrialEnd := *sub.TrialEnd

	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeTrialEnd,
		TrialEndParams: &dto.SubModifyTrialEndRequest{
			Action: dto.TrialEndActionImmediate,
		},
	}
	resp, err := s.service.Preview(ctx, sub.ID, req)
	s.Require().NoError(err)
	s.Require().NotNil(resp)

	// Preview should NOT mutate the subscription
	unchanged, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
	s.Require().NoError(err)
	s.True(unchanged.TrialEnd.Equal(originalTrialEnd))
	s.Equal(types.SubscriptionStatusTrialing, unchanged.SubscriptionStatus)
}

func (s *SubscriptionModificationServiceSuite) TestTrialEnd_RejectsInheritedSub() {
	ctx := s.GetContext()
	cust := s.createCustomer("ext-trial-010")
	now := s.GetNow()
	p := s.createPlan()
	trialStart := now
	trialEnd := now.AddDate(0, 0, 14)
	sub := &subscription.Subscription{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION),
		BaseModel:          types.GetDefaultBaseModel(ctx),
		CustomerID:         cust.ID,
		PlanID:             p.ID,
		Currency:           "USD",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		BillingAnchor:      now,
		SubscriptionStatus: types.SubscriptionStatusTrialing,
		SubscriptionType:   types.SubscriptionTypeInherited,
		CurrentPeriodStart: trialStart,
		CurrentPeriodEnd:   trialEnd,
		StartDate:          now,
		TrialStart:         &trialStart,
		TrialEnd:           &trialEnd,
	}
	s.Require().NoError(s.GetStores().SubscriptionRepo.Create(ctx, sub))

	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeTrialEnd,
		TrialEndParams: &dto.SubModifyTrialEndRequest{
			Action: dto.TrialEndActionImmediate,
		},
	}
	_, err := s.service.Execute(ctx, sub.ID, req)
	s.Require().Error(err)
	s.Contains(err.Error(), "inherited subscription")
}

// TestCompleteModifySubscriptionCheckout_AppliesRequestAndFinalizes covers D4:
// payment success rebuilds the request from checkout config, applies LIs, finalizes
// the existing DRAFT invoice, and marks the session completed. No proration recalc.
func (s *SubscriptionModificationServiceSuite) TestCompleteModifySubscriptionCheckout_AppliesRequestAndFinalizes() {
	ctx := s.GetContext()
	periodStart := s.GetNow()
	effectiveDate := periodStart.AddDate(0, 0, 15)

	cust := s.createCustomer("payfirst-complete")
	sub := s.createActiveSub(cust.ID)
	priceAmount := decimal.NewFromInt(50)
	p := s.createFixedPrice(priceAmount, types.InvoiceCadenceAdvance)
	li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, p.ID)

	modSvc := s.service.(*subscriptionModificationService)
	request, err := modSvc.buildQuantityChangeRequest(ctx, sub.ID, &dto.SubModifyQuantityChangeRequest{
		LineItems: []dto.LineItemQuantityChange{
			{ID: li.ID, Quantity: decimal.NewFromInt(3), EffectiveDate: &effectiveDate},
		},
	})
	s.Require().NoError(err)

	proration, err := modSvc.calculateProration(ctx, request)
	s.Require().NoError(err)
	s.Require().True(proration.GetNetAmount().GreaterThan(decimal.Zero))

	draftInv, err := modSvc.createAggregatedProrationDraftInvoice(ctx, request.GetSubscription(), proration)
	s.Require().NoError(err)
	s.Require().NotNil(draftInv)

	params := s.buildServiceParams()
	checkoutSvc := &checkoutSessionService{ServiceParams: params}
	payResp, err := checkoutSvc.createCheckoutPayment(ctx, &draftInv.Invoice, types.CheckoutPaymentProviderRazorpay)
	s.Require().NoError(err)

	invID := draftInv.ID
	payID := payResp.ID
	session := &domainCheckout.CheckoutSession{
		ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CHECKOUT_SESSION),
		EnvironmentID:   types.GetEnvironmentID(ctx),
		CustomerID:      cust.ID,
		Action:          types.CheckoutActionModifySubscription,
		CheckoutStatus:  types.CheckoutStatusPending,
		PaymentProvider: types.CheckoutPaymentProviderRazorpay,
		Configuration: domainCheckout.ToJSONBCheckoutConfiguration(types.CheckoutConfiguration{
			ModifySubscriptionParams: request.toModifySubscriptionParams(),
		}),
		CheckoutInvoiceID: &invID,
		CheckoutPaymentID: &payID,
		ExpiresAt:         time.Now().UTC().Add(time.Hour),
		BaseModel:         types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().CheckoutSessionRepo.Create(ctx, session))

	before, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, li.ID)
	s.Require().NoError(err)
	s.True(before.EndDate.IsZero(), "line items must stay unchanged until checkout completes")

	err = checkoutSvc.CompleteCheckoutSession(ctx, session.ID, &types.CheckoutProviderResult{
		ProviderPaymentIntentID: "pay_test_complete_001",
	})
	s.Require().NoError(err)

	after, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, li.ID)
	s.Require().NoError(err)
	s.True(after.EndDate.Equal(effectiveDate), "old line item should end at effective_date")

	_, lineItems, err := s.GetStores().SubscriptionRepo.GetWithLineItems(ctx, sub.ID)
	s.Require().NoError(err)
	var newLI *subscription.SubscriptionLineItem
	for _, item := range lineItems {
		if item.ID != li.ID && item.Quantity.Equal(decimal.NewFromInt(3)) {
			newLI = item
			break
		}
	}
	s.Require().NotNil(newLI, "expected a new line item with quantity 3")
	s.True(newLI.StartDate.Equal(effectiveDate))

	invSvc := NewInvoiceService(params)
	finalInv, err := invSvc.GetInvoice(ctx, invID)
	s.Require().NoError(err)
	s.Equal(types.InvoiceStatusFinalized, finalInv.InvoiceStatus)

	paySvc := NewPaymentService(params)
	finalPay, err := paySvc.GetPayment(ctx, dto.GetPaymentRequest{ID: payID})
	s.Require().NoError(err)
	s.Equal(types.PaymentStatusSucceeded, finalPay.PaymentStatus)

	completed, err := s.GetStores().CheckoutSessionRepo.Get(ctx, session.ID)
	s.Require().NoError(err)
	s.Equal(types.CheckoutStatusCompleted, completed.CheckoutStatus)

	// Second complete is a no-op error (terminal session).
	err = checkoutSvc.CompleteCheckoutSession(ctx, session.ID, &types.CheckoutProviderResult{
		ProviderPaymentIntentID: "pay_test_complete_001",
	})
	s.Require().Error(err)
	s.True(ierr.IsAlreadyExists(err), "expected ErrAlreadyExists on terminal session retry, got %v", err)
}

// ─────────────────────────────────────────────
// Pay-first quantity change tests
// ─────────────────────────────────────────────

func (s *SubscriptionModificationServiceSuite) TestExecuteQuantityChange_CheckoutIgnoredOnCredit() {
	ctx := s.GetContext()
	effectiveDate := s.GetNow().AddDate(0, 0, 15)

	cust := s.createCustomer("payfirst-credit-ignore")
	sub := s.createActiveSub(cust.ID)
	p := s.createFixedPrice(decimal.NewFromInt(50), types.InvoiceCadenceAdvance)
	li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(5), types.InvoiceCadenceAdvance, p.ID)

	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeQuantityChange,
		QuantityChangeParams: &dto.SubModifyQuantityChangeRequest{
			LineItems: []dto.LineItemQuantityChange{
				{ID: li.ID, Quantity: decimal.NewFromInt(2), EffectiveDate: &effectiveDate},
			},
		},
		Checkout: s.checkoutParamsRazorpay(),
	}
	resp, err := s.service.Execute(ctx, sub.ID, req)
	s.Require().NoError(err)
	s.Require().NotNil(resp)
	s.Nil(resp.CheckoutSession, "checkout must be ignored when batch nets to a credit")

	s.Require().Len(resp.ChangedResources.LineItems, 2)
	s.Require().Len(resp.ChangedResources.Invoices, 1)
	s.Equal(dto.ChangedInvoiceActionWalletCredit, resp.ChangedResources.Invoices[0].Action)

	ended, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, li.ID)
	s.Require().NoError(err)
	s.False(ended.EndDate.IsZero(), "pay-later path must apply LI changes immediately")

	sessions, err := s.GetStores().CheckoutSessionRepo.List(ctx, &types.CheckoutSessionFilter{
		QueryFilter: types.NewNoLimitQueryFilter(),
		CustomerIDs: []string{cust.ID},
		Actions:     []types.CheckoutAction{types.CheckoutActionModifySubscription},
	})
	s.Require().NoError(err)
	s.Empty(sessions, "no checkout session should be created for credit path")
}

func (s *SubscriptionModificationServiceSuite) TestExecuteQuantityChange_CheckoutRejectedEmptyProvider() {
	ctx := s.GetContext()
	effectiveDate := s.GetNow().AddDate(0, 0, 15)

	cust := s.createCustomer("payfirst-empty-provider")
	sub := s.createActiveSub(cust.ID)
	p := s.createFixedPrice(decimal.NewFromInt(50), types.InvoiceCadenceAdvance)
	li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, p.ID)

	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeQuantityChange,
		QuantityChangeParams: &dto.SubModifyQuantityChangeRequest{
			LineItems: []dto.LineItemQuantityChange{
				{ID: li.ID, Quantity: decimal.NewFromInt(3), EffectiveDate: &effectiveDate},
			},
		},
		Checkout: &dto.CheckoutParams{},
	}
	_, err := s.service.Execute(ctx, sub.ID, req)
	s.Require().Error(err)
	s.True(ierr.IsValidation(err), "expected validation error, got %v", err)
	s.Contains(err.Error(), "PaymentProvider")

	orig, getErr := s.GetStores().SubscriptionLineItemRepo.Get(ctx, li.ID)
	s.Require().NoError(getErr)
	s.True(orig.EndDate.IsZero(), "LI must be unchanged when checkout validation fails")
}

func (s *SubscriptionModificationServiceSuite) TestExecuteQuantityChange_PayFirstConcurrentGuard() {
	ctx := s.GetContext()
	effectiveDate := s.GetNow().AddDate(0, 0, 15)

	cust := s.createCustomer("payfirst-concurrent")
	sub := s.createActiveSub(cust.ID)
	p := s.createFixedPrice(decimal.NewFromInt(50), types.InvoiceCadenceAdvance)
	li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, p.ID)

	s.seedPendingModifyCheckout(cust.ID, sub.ID, nil)

	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeQuantityChange,
		QuantityChangeParams: &dto.SubModifyQuantityChangeRequest{
			LineItems: []dto.LineItemQuantityChange{
				{ID: li.ID, Quantity: decimal.NewFromInt(3), EffectiveDate: &effectiveDate},
			},
		},
		Checkout: s.checkoutParamsRazorpay(),
	}
	_, err := s.service.Execute(ctx, sub.ID, req)
	s.Require().Error(err)
	s.True(ierr.IsAlreadyExists(err), "expected concurrent guard AlreadyExists, got %v", err)

	orig, getErr := s.GetStores().SubscriptionLineItemRepo.Get(ctx, li.ID)
	s.Require().NoError(getErr)
	s.True(orig.EndDate.IsZero())

	filter := types.NewNoLimitInvoiceFilter()
	filter.SubscriptionID = sub.ID
	invoices, listErr := s.GetStores().InvoiceRepo.List(ctx, filter)
	s.Require().NoError(listErr)
	s.Empty(invoices, "guard must reject before creating a proration draft")
}

// seedPendingAddAddonCheckout inserts a pending add_addon session for the given sub. The
// subscription id lives under add_addon_params, a different JSON path from the one quantity
// change writes, so this only blocks anything if the config filter ORs both paths.
func (s *SubscriptionModificationServiceSuite) seedPendingAddAddonCheckout(
	customerID, subscriptionID string,
) *domainCheckout.CheckoutSession {
	ctx := s.GetContext()
	session := &domainCheckout.CheckoutSession{
		ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CHECKOUT_SESSION),
		EnvironmentID:   types.GetEnvironmentID(ctx),
		CustomerID:      customerID,
		Action:          types.CheckoutActionAddAddon,
		CheckoutStatus:  types.CheckoutStatusPending,
		PaymentProvider: types.CheckoutPaymentProviderRazorpay,
		Configuration: domainCheckout.ToJSONBCheckoutConfiguration(types.CheckoutConfiguration{
			AddAddonParams: &types.AddAddonParams{
				SubscriptionID: subscriptionID,
				Addons: []types.AddAddonRef{{
					AssociationID: "addon_assoc_placeholder",
					AddonID:       "addon_placeholder",
					Cadence:       types.AddonCadenceRecurring,
					StartDate:     s.GetNow(),
				}},
			},
		}),
		ExpiresAt: time.Now().UTC().Add(time.Hour),
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().CheckoutSessionRepo.Create(ctx, session))
	return session
}

// The two payment-gated subscription flows must mutually exclude: a quantity change executing
// while an addon attach is awaiting payment would invalidate the amount locked on that addon's
// draft invoice. This is a deliberate behaviour change for the existing modify flow.
func (s *SubscriptionModificationServiceSuite) TestExecuteQuantityChange_BlockedByPendingAddAddonCheckout() {
	ctx := s.GetContext()
	effectiveDate := s.GetNow().AddDate(0, 0, 15)

	cust := s.createCustomer("payfirst-blocked-by-addon")
	sub := s.createActiveSub(cust.ID)
	p := s.createFixedPrice(decimal.NewFromInt(50), types.InvoiceCadenceAdvance)
	li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, p.ID)

	s.seedPendingAddAddonCheckout(cust.ID, sub.ID)

	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeQuantityChange,
		QuantityChangeParams: &dto.SubModifyQuantityChangeRequest{
			LineItems: []dto.LineItemQuantityChange{
				{ID: li.ID, Quantity: decimal.NewFromInt(3), EffectiveDate: &effectiveDate},
			},
		},
		Checkout: s.checkoutParamsRazorpay(),
	}
	_, err := s.service.Execute(ctx, sub.ID, req)
	s.Require().Error(err)
	s.True(ierr.IsAlreadyExists(err), "pending add_addon session must block a quantity change, got %v", err)

	orig, getErr := s.GetStores().SubscriptionLineItemRepo.Get(ctx, li.ID)
	s.Require().NoError(getErr)
	s.True(orig.EndDate.IsZero())

	filter := types.NewNoLimitInvoiceFilter()
	filter.SubscriptionID = sub.ID
	invoices, listErr := s.GetStores().InvoiceRepo.List(ctx, filter)
	s.Require().NoError(listErr)
	s.Empty(invoices, "guard must reject before creating a proration draft")
}

// A pending addon session on a *different* subscription must not block this one — the guard
// widening must not degrade into "any outstanding session anywhere blocks everything".
func (s *SubscriptionModificationServiceSuite) TestExecuteQuantityChange_UnrelatedPendingAddAddonDoesNotBlock() {
	ctx := s.GetContext()
	effectiveDate := s.GetNow().AddDate(0, 0, 15)

	cust := s.createCustomer("payfirst-unrelated-addon")
	sub := s.createActiveSub(cust.ID)
	otherSub := s.createActiveSub(cust.ID)
	p := s.createFixedPrice(decimal.NewFromInt(50), types.InvoiceCadenceAdvance)
	li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, p.ID)

	s.seedPendingAddAddonCheckout(cust.ID, otherSub.ID)

	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeQuantityChange,
		QuantityChangeParams: &dto.SubModifyQuantityChangeRequest{
			LineItems: []dto.LineItemQuantityChange{
				{ID: li.ID, Quantity: decimal.NewFromInt(3), EffectiveDate: &effectiveDate},
			},
		},
		Checkout: s.checkoutParamsRazorpay(),
	}
	_, err := s.service.Execute(ctx, sub.ID, req)
	s.False(err != nil && ierr.IsAlreadyExists(err),
		"a pending addon session on another subscription must not trip the guard, got %v", err)
}

func (s *SubscriptionModificationServiceSuite) TestCreateAggregatedProrationDraft_MixedChargeAndCredit() {
	ctx := s.GetContext()
	effectiveDate := s.GetNow().AddDate(0, 0, 15)

	cust := s.createCustomer("payfirst-mixed-net")
	sub := s.createActiveSub(cust.ID)
	upPrice := s.createFixedPrice(decimal.NewFromInt(100), types.InvoiceCadenceAdvance)
	downPrice := s.createFixedPrice(decimal.NewFromInt(10), types.InvoiceCadenceAdvance)
	upLI := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, upPrice.ID)
	downLI := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(10), types.InvoiceCadenceAdvance, downPrice.ID)

	modSvc := s.service.(*subscriptionModificationService)
	request, err := modSvc.buildQuantityChangeRequest(ctx, sub.ID, &dto.SubModifyQuantityChangeRequest{
		LineItems: []dto.LineItemQuantityChange{
			{ID: upLI.ID, Quantity: decimal.NewFromInt(5), EffectiveDate: &effectiveDate},
			{ID: downLI.ID, Quantity: decimal.NewFromInt(8), EffectiveDate: &effectiveDate},
		},
	})
	s.Require().NoError(err)

	proration, err := modSvc.calculateProration(ctx, request)
	s.Require().NoError(err)
	s.True(proration.GetNetCharge().GreaterThan(decimal.Zero))
	s.True(proration.GetNetCredit().GreaterThan(decimal.Zero))
	s.True(proration.GetNetAmount().GreaterThan(decimal.Zero), "upgrade should dominate so net > 0")

	draft, err := modSvc.createAggregatedProrationDraftInvoice(ctx, request.GetSubscription(), proration)
	s.Require().NoError(err)
	s.Require().NotNil(draft)
	s.Equal(types.InvoiceStatusDraft, draft.InvoiceStatus)

	expectedNet := proration.GetNetAmount()
	diff := draft.AmountDue.Sub(expectedNet).Abs()
	s.True(diff.LessThanOrEqual(decimal.NewFromFloat(0.01)),
		"draft amount_due %s should equal net %s", draft.AmountDue, expectedNet)

	lineItems, err := s.GetStores().InvoiceLineItemRepo.ListByInvoiceID(ctx, draft.ID)
	s.Require().NoError(err)
	s.GreaterOrEqual(len(lineItems), 2, "mixed batch should keep per-LI charge and credit lines")

	var hasPos, hasNeg bool
	for _, li := range lineItems {
		if li.Amount.GreaterThan(decimal.Zero) {
			hasPos = true
		}
		if li.Amount.LessThan(decimal.Zero) {
			hasNeg = true
		}
	}
	s.True(hasPos, "expected a positive charge line")
	s.True(hasNeg, "expected a negative credit line")
}

func (s *SubscriptionModificationServiceSuite) TestCompleteModifySubscriptionCheckout_IdempotentApply() {
	ctx := s.GetContext()
	periodStart := s.GetNow()
	effectiveDate := periodStart.AddDate(0, 0, 15)

	cust := s.createCustomer("payfirst-idempotent-apply")
	sub := s.createActiveSub(cust.ID)
	p := s.createFixedPrice(decimal.NewFromInt(50), types.InvoiceCadenceAdvance)
	li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, p.ID)

	modSvc := s.service.(*subscriptionModificationService)
	request, err := modSvc.buildQuantityChangeRequest(ctx, sub.ID, &dto.SubModifyQuantityChangeRequest{
		LineItems: []dto.LineItemQuantityChange{
			{ID: li.ID, Quantity: decimal.NewFromInt(3), EffectiveDate: &effectiveDate},
		},
	})
	s.Require().NoError(err)
	proration, err := modSvc.calculateProration(ctx, request)
	s.Require().NoError(err)
	draftInv, err := modSvc.createAggregatedProrationDraftInvoice(ctx, request.GetSubscription(), proration)
	s.Require().NoError(err)

	params := s.buildServiceParams()
	checkoutSvc := &checkoutSessionService{ServiceParams: params}
	payResp, err := checkoutSvc.createCheckoutPayment(ctx, &draftInv.Invoice, types.CheckoutPaymentProviderRazorpay)
	s.Require().NoError(err)

	invID := draftInv.ID
	payID := payResp.ID
	session := &domainCheckout.CheckoutSession{
		ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CHECKOUT_SESSION),
		EnvironmentID:   types.GetEnvironmentID(ctx),
		CustomerID:      cust.ID,
		Action:          types.CheckoutActionModifySubscription,
		CheckoutStatus:  types.CheckoutStatusPending,
		PaymentProvider: types.CheckoutPaymentProviderRazorpay,
		Configuration: domainCheckout.ToJSONBCheckoutConfiguration(types.CheckoutConfiguration{
			ModifySubscriptionParams: request.toModifySubscriptionParams(),
		}),
		CheckoutInvoiceID: &invID,
		CheckoutPaymentID: &payID,
		ExpiresAt:         time.Now().UTC().Add(time.Hour),
		BaseModel:         types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().CheckoutSessionRepo.Create(ctx, session))

	s.Require().NoError(checkoutSvc.CompleteCheckoutSession(ctx, session.ID, &types.CheckoutProviderResult{
		ProviderPaymentIntentID: "pay_idempotent_001",
	}))

	_, afterFirst, err := s.GetStores().SubscriptionRepo.GetWithLineItems(ctx, sub.ID)
	s.Require().NoError(err)
	openCount := 0
	for _, item := range afterFirst {
		if item.PriceID == p.ID && item.EndDate.IsZero() {
			openCount++
		}
	}
	s.Equal(1, openCount, "exactly one open LI after first complete")

	// Re-apply the same request — must not create another open LI.
	rebuilt, err := modSvc.requestFromModifySubscriptionParams(ctx, request.toModifySubscriptionParams())
	s.Require().NoError(err)
	_, err = modSvc.applyQuantityChange(ctx, rebuilt)
	s.Require().NoError(err)

	_, afterSecond, err := s.GetStores().SubscriptionRepo.GetWithLineItems(ctx, sub.ID)
	s.Require().NoError(err)
	openCount = 0
	for _, item := range afterSecond {
		if item.PriceID == p.ID && item.EndDate.IsZero() {
			openCount++
		}
	}
	s.Equal(1, openCount, "idempotent re-apply must not create a second open LI")
}

func (s *SubscriptionModificationServiceSuite) TestCompleteModifySubscriptionCheckout_RejectsInactiveSubscription() {
	ctx := s.GetContext()
	periodStart := s.GetNow()
	effectiveDate := periodStart.AddDate(0, 0, 15)

	cust := s.createCustomer("payfirst-inactive-sub")
	sub := s.createActiveSub(cust.ID)
	p := s.createFixedPrice(decimal.NewFromInt(50), types.InvoiceCadenceAdvance)
	li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, p.ID)

	modSvc := s.service.(*subscriptionModificationService)
	request, err := modSvc.buildQuantityChangeRequest(ctx, sub.ID, &dto.SubModifyQuantityChangeRequest{
		LineItems: []dto.LineItemQuantityChange{
			{ID: li.ID, Quantity: decimal.NewFromInt(3), EffectiveDate: &effectiveDate},
		},
	})
	s.Require().NoError(err)
	proration, err := modSvc.calculateProration(ctx, request)
	s.Require().NoError(err)
	draftInv, err := modSvc.createAggregatedProrationDraftInvoice(ctx, request.GetSubscription(), proration)
	s.Require().NoError(err)

	params := s.buildServiceParams()
	checkoutSvc := &checkoutSessionService{ServiceParams: params}
	payResp, err := checkoutSvc.createCheckoutPayment(ctx, &draftInv.Invoice, types.CheckoutPaymentProviderRazorpay)
	s.Require().NoError(err)

	invID := draftInv.ID
	payID := payResp.ID
	session := &domainCheckout.CheckoutSession{
		ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CHECKOUT_SESSION),
		EnvironmentID:   types.GetEnvironmentID(ctx),
		CustomerID:      cust.ID,
		Action:          types.CheckoutActionModifySubscription,
		CheckoutStatus:  types.CheckoutStatusPending,
		PaymentProvider: types.CheckoutPaymentProviderRazorpay,
		Configuration: domainCheckout.ToJSONBCheckoutConfiguration(types.CheckoutConfiguration{
			ModifySubscriptionParams: request.toModifySubscriptionParams(),
		}),
		CheckoutInvoiceID: &invID,
		CheckoutPaymentID: &payID,
		ExpiresAt:         time.Now().UTC().Add(time.Hour),
		BaseModel:         types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().CheckoutSessionRepo.Create(ctx, session))

	// Cancel subscription after pay-first execute intent was saved.
	sub.SubscriptionStatus = types.SubscriptionStatusCancelled
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))

	err = checkoutSvc.CompleteCheckoutSession(ctx, session.ID, &types.CheckoutProviderResult{
		ProviderPaymentIntentID: "pay_inactive_001",
	})
	s.Require().Error(err)
	s.Contains(err.Error(), "not active")

	orig, getErr := s.GetStores().SubscriptionLineItemRepo.Get(ctx, li.ID)
	s.Require().NoError(getErr)
	s.True(orig.EndDate.IsZero(), "LI must not change when complete revalidation fails")

	pending, err := s.GetStores().CheckoutSessionRepo.Get(ctx, session.ID)
	s.Require().NoError(err)
	s.Equal(types.CheckoutStatusPending, pending.CheckoutStatus)
}

func (s *SubscriptionModificationServiceSuite) TestSettlePayFirst_ArchivesDraftWhenSessionCreateFails() {
	ctx := s.GetContext()
	effectiveDate := s.GetNow().AddDate(0, 0, 15)

	cust := s.createCustomer("payfirst-orphan-draft")
	sub := s.createActiveSub(cust.ID)
	p := s.createFixedPrice(decimal.NewFromInt(50), types.InvoiceCadenceAdvance)
	li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, p.ID)

	// Same customer + idempotency key, but different subscription in config so the
	// concurrent guard does not fire — only session Create's idempotency check fails
	// after the draft invoice is created.
	idempKey := "payfirst-orphan-idemp-key"
	otherSubID := types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION)
	s.seedPendingModifyCheckout(cust.ID, otherSubID, &idempKey)

	modSvc := s.service.(*subscriptionModificationService)
	request, err := modSvc.buildQuantityChangeRequest(ctx, sub.ID, &dto.SubModifyQuantityChangeRequest{
		LineItems: []dto.LineItemQuantityChange{
			{ID: li.ID, Quantity: decimal.NewFromInt(3), EffectiveDate: &effectiveDate},
		},
	})
	s.Require().NoError(err)
	proration, err := modSvc.calculateProration(ctx, request)
	s.Require().NoError(err)
	s.Require().True(proration.GetNetAmount().GreaterThan(decimal.Zero))

	checkout := s.checkoutParamsRazorpay()
	checkout.IdempotencyKey = &idempKey

	_, err = modSvc.settlePayFirst(ctx, request, proration, checkout)
	s.Require().Error(err)
	s.True(ierr.IsAlreadyExists(err), "expected session create AlreadyExists, got %v", err)

	// Asserted on the row's status rather than its absence: the repository soft deletes, so an
	// "is it gone" check would pass whether or not the cleanup ran.
	filter := types.NewNoLimitInvoiceFilter()
	filter.SubscriptionID = sub.ID
	invoices, listErr := s.GetStores().InvoiceRepo.List(ctx, filter)
	s.Require().NoError(listErr)
	// Required non-empty first: a bare loop over an empty list asserts nothing and would pass
	// whether or not the draft was ever created.
	s.Require().NotEmpty(invoices, "the draft invoice is created before the session, so it must exist")
	for _, inv := range invoices {
		s.Equal(types.StatusDeleted, inv.Status,
			"draft invoice must be archived when session create fails")
	}

	orig, getErr := s.GetStores().SubscriptionLineItemRepo.Get(ctx, li.ID)
	s.Require().NoError(getErr)
	s.True(orig.EndDate.IsZero())
}

func (s *SubscriptionModificationServiceSuite) TestQuantityChange_GroupedChildRejected() {
	ctx := s.GetContext()
	parentCust, childCust := s.createCustomer("qty-grp-parent"), s.createCustomer("qty-grp-child")
	_, child := s.createGroupedChild(parentCust.ID, childCust.ID)
	li := s.createFixedLineItem(child.ID, childCust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance)

	req := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeQuantityChange,
		QuantityChangeParams: &dto.SubModifyQuantityChangeRequest{
			LineItems: []dto.LineItemQuantityChange{{ID: li.ID, Quantity: decimal.NewFromInt(3)}},
		},
	}

	_, err := s.service.Execute(ctx, child.ID, req)
	s.True(ierr.IsValidation(err), "execute must reject quantity_change on a grouped child: %v", err)

	_, err = s.service.Preview(ctx, child.ID, req)
	s.True(ierr.IsValidation(err), "preview must reject quantity_change on a grouped child: %v", err)
}

func (s *SubscriptionModificationServiceSuite) TestCheckoutPayerID() {
	ctx := s.GetContext()
	sp := s.buildServiceParams()

	parentCust, childCust := s.createCustomer("payer-parent"), s.createCustomer("payer-child")
	billedCust := s.createCustomer("payer-billed")
	parent, child := s.createGroupedChild(parentCust.ID, childCust.ID)
	standalone := s.createActiveSub(childCust.ID)

	delegated := s.createActiveSub(childCust.ID)
	delegated.InvoicingCustomerID = lo.ToPtr(billedCust.ID)

	cases := []struct {
		name string
		sub  *subscription.Subscription
		want string
	}{
		{"standalone pays for itself", standalone, childCust.ID},
		{"delegated invoicing keeps its own customer", delegated, childCust.ID},
		{"grouped child is paid by the parent", child, parentCust.ID},
		{"parent pays for itself", parent, parentCust.ID},
	}
	for _, tc := range cases {
		s.Run(tc.name, func() {
			got, err := checkoutPayerID(ctx, sp, tc.sub)
			s.Require().NoError(err)
			s.Equal(tc.want, got)
		})
	}

	s.Run("grouped child of a delegated parent is paid by the parent's invoicing customer", func() {
		parent.InvoicingCustomerID = lo.ToPtr(billedCust.ID)
		s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, parent))

		got, err := checkoutPayerID(ctx, sp, child)
		s.Require().NoError(err)
		s.Equal(billedCust.ID, got)
	})
}

// ─────────────────────────────────────────────
// Markup modification tests
// ─────────────────────────────────────────────

// createUsageCharge puts a usage price on the subscription's plan and a line item on it that started a day ago.
func (s *SubscriptionModificationServiceSuite) createUsageCharge(sub *subscription.Subscription) *price.Price {
	ctx := s.GetContext()
	m := &meter.Meter{
		ID:        types.GenerateUUIDWithPrefix(types.UUID_PREFIX_METER),
		Name:      "Markup meter",
		EventName: "markup_event",
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().MeterRepo.CreateMeter(ctx, m))

	p := &price.Price{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
		Amount:             decimal.NewFromInt(1),
		Currency:           sub.Currency,
		Type:               types.PRICE_TYPE_USAGE,
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           sub.PlanID,
		MeterID:            m.ID,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, p))

	s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, &subscription.SubscriptionLineItem{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
		SubscriptionID:     sub.ID,
		CustomerID:         sub.CustomerID,
		EntityID:           sub.PlanID,
		EntityType:         types.SubscriptionLineItemEntityTypePlan,
		PriceID:            p.ID,
		PriceType:          types.PRICE_TYPE_USAGE,
		MeterID:            m.ID,
		Currency:           sub.Currency,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		StartDate:          time.Now().UTC().Add(-24 * time.Hour),
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}))
	return p
}

func markupRequest(action dto.SubModifyMarkupAction, percent string) dto.ExecuteSubscriptionModifyRequest {
	params := &dto.SubModifyMarkupParams{Action: action}
	if percent != "" {
		params.MarkupPercent = lo.ToPtr(decimal.RequireFromString(percent))
	}
	return dto.ExecuteSubscriptionModifyRequest{Type: dto.SubscriptionModifyTypeMarkup, MarkupParams: params}
}

// markupOpenPrice returns the price the subscription's only open line item bills, and how many line items it has.
func (s *SubscriptionModificationServiceSuite) markupOpenPrice(subID string) (*price.Price, int) {
	_, items, err := s.GetStores().SubscriptionRepo.GetWithLineItems(s.GetContext(), subID)
	s.Require().NoError(err)
	open := lo.Filter(items, func(li *subscription.SubscriptionLineItem, _ int) bool { return li.EndDate.IsZero() })
	s.Require().Len(open, 1)
	p, err := s.GetStores().PriceRepo.Get(s.GetContext(), open[0].PriceID)
	s.Require().NoError(err)
	return p, len(items)
}

func (s *SubscriptionModificationServiceSuite) TestMarkupModification_SetChangeAndRemove() {
	ctx := s.GetContext()
	sub := s.createActiveSub(s.createCustomer("markup-flow").ID)
	planPrice := s.createUsageCharge(sub)

	resp, err := s.service.Execute(ctx, sub.ID, markupRequest(dto.SubModifyMarkupActionSet, "25"))
	s.Require().NoError(err)
	s.Equal("25", resp.Subscription.MarkupPercent.String())
	s.Len(resp.ChangedResources.LineItems, 2)
	billed, lines := s.markupOpenPrice(sub.ID)
	s.Equal(2, lines)
	s.Equal(types.PRICE_ENTITY_TYPE_SUBSCRIPTION, billed.EntityType)
	s.Equal(planPrice.ID, billed.OverriddenPriceID)
	s.Equal("1.25", billed.Amount.String())

	_, err = s.service.Execute(ctx, sub.ID, markupRequest(dto.SubModifyMarkupActionSet, "30"))
	s.Require().NoError(err)
	billed, lines = s.markupOpenPrice(sub.ID)
	s.Equal(3, lines)
	s.Equal(planPrice.ID, billed.OverriddenPriceID, "the new rate is built on the plan price, not on the previous marked-up price")
	s.Equal("1.3", billed.Amount.String())

	resp, err = s.service.Execute(ctx, sub.ID, markupRequest(dto.SubModifyMarkupActionRemove, ""))
	s.Require().NoError(err)
	s.Nil(resp.Subscription.MarkupPercent)
	billed, lines = s.markupOpenPrice(sub.ID)
	s.Equal(4, lines)
	s.Equal(planPrice.ID, billed.ID)

	_, err = s.service.Execute(ctx, sub.ID, markupRequest(dto.SubModifyMarkupActionRemove, ""))
	s.Require().Error(err)
	s.Contains(err.Error(), "subscription has no markup")
}

func (s *SubscriptionModificationServiceSuite) TestMarkupModification_PreviewWritesNothing() {
	ctx := s.GetContext()
	sub := s.createActiveSub(s.createCustomer("markup-preview").ID)
	planPrice := s.createUsageCharge(sub)

	resp, err := s.service.Preview(ctx, sub.ID, markupRequest(dto.SubModifyMarkupActionSet, "25"))
	s.Require().NoError(err)
	s.Require().Len(resp.ChangedResources.LineItems, 2, "the ended line and the line that takes over, as on execute")
	s.Equal(dto.ChangedLineItemActionEnded, resp.ChangedResources.LineItems[0].ChangeAction)
	s.Equal(dto.ChangedLineItemActionCreated, resp.ChangedResources.LineItems[1].ChangeAction)
	billed, lines := s.markupOpenPrice(sub.ID)
	s.Equal(1, lines)
	s.Equal(planPrice.ID, billed.ID)
}

func (s *SubscriptionModificationServiceSuite) TestMarkupModification_SamePercentageRefused() {
	ctx := s.GetContext()
	sub := s.createActiveSub(s.createCustomer("markup-same").ID)
	s.createUsageCharge(sub)

	_, err := s.service.Execute(ctx, sub.ID, markupRequest(dto.SubModifyMarkupActionSet, "25"))
	s.Require().NoError(err)
	first, lines := s.markupOpenPrice(sub.ID)

	_, err = s.service.Execute(ctx, sub.ID, markupRequest(dto.SubModifyMarkupActionSet, "25.00"))
	s.Require().Error(err)
	s.True(ierr.IsValidation(err))
	billed, after := s.markupOpenPrice(sub.ID)
	s.Equal(lines, after)
	s.Equal(first.ID, billed.ID)
}

func (s *SubscriptionModificationServiceSuite) TestMarkupModification_HandTypedOverrideLeftAlone() {
	ctx := s.GetContext()
	sub := s.createActiveSub(s.createCustomer("markup-override").ID)
	planPrice := s.createUsageCharge(sub)

	override := *planPrice
	override.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE)
	override.EntityType = types.PRICE_ENTITY_TYPE_SUBSCRIPTION
	override.EntityID = sub.ID
	override.ParentPriceID = planPrice.ID
	override.Amount = decimal.NewFromInt(3)
	s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, &override))
	_, items, err := s.GetStores().SubscriptionRepo.GetWithLineItems(ctx, sub.ID)
	s.Require().NoError(err)
	items[0].PriceID = override.ID
	s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Update(ctx, items[0]))

	resp, err := s.service.Execute(ctx, sub.ID, markupRequest(dto.SubModifyMarkupActionSet, "25"))
	s.Require().NoError(err)
	s.Equal("25", resp.Subscription.MarkupPercent.String())
	s.Empty(resp.ChangedResources.LineItems)
	billed, lines := s.markupOpenPrice(sub.ID)
	s.Equal(1, lines)
	s.Equal(override.ID, billed.ID)
}

func (s *SubscriptionModificationServiceSuite) TestMarkupModification_NotStartedLineMovesFromItsStart() {
	ctx := s.GetContext()
	sub := s.createActiveSub(s.createCustomer("markup-future").ID)
	planPrice := s.createUsageCharge(sub)
	_, items, err := s.GetStores().SubscriptionRepo.GetWithLineItems(ctx, sub.ID)
	s.Require().NoError(err)
	start := time.Now().UTC().Add(48 * time.Hour)
	items[0].StartDate = start
	s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Update(ctx, items[0]))

	resp, err := s.service.Execute(ctx, sub.ID, markupRequest(dto.SubModifyMarkupActionSet, "25"))
	s.Require().NoError(err)
	s.Require().Len(resp.ChangedResources.LineItems, 2)
	s.Equal(start, lo.FromPtr(resp.ChangedResources.LineItems[1].StartDate), "the new version starts where the line did")
	billed, _ := s.markupOpenPrice(sub.ID)
	s.Equal(planPrice.ID, billed.OverriddenPriceID)
	s.Equal("1.25", billed.Amount.String())
}

func (s *SubscriptionModificationServiceSuite) TestMarkupModification_RefusedWhileALineHasAScheduledVersion() {
	ctx := s.GetContext()
	sub := s.createActiveSub(s.createCustomer("markup-scheduled").ID)
	s.createUsageCharge(sub)
	_, items, err := s.GetStores().SubscriptionRepo.GetWithLineItems(ctx, sub.ID)
	s.Require().NoError(err)
	current := items[0]
	scheduled := *current
	scheduled.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM)
	scheduled.StartDate = time.Now().UTC().Add(48 * time.Hour)
	scheduled.PredecessorLineItemID = lo.ToPtr(current.ID)
	s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, &scheduled))
	current.EndDate = scheduled.StartDate
	current.SuccessorLineItemID = lo.ToPtr(scheduled.ID)
	s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Update(ctx, current))

	_, err = s.service.Execute(ctx, sub.ID, markupRequest(dto.SubModifyMarkupActionSet, "25"))
	s.Require().Error(err)
	s.True(ierr.IsValidation(err))
	got, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
	s.Require().NoError(err)
	s.Nil(got.MarkupPercent, "the markup is not written when a line cannot move")
}

// A phase with no line items linked to it still makes the subscription phased.
func (s *SubscriptionModificationServiceSuite) TestMarkupModification_RefusedOnPhasedSubscription() {
	ctx := s.GetContext()
	sub := s.createActiveSub(s.createCustomer("markup-phased").ID)
	planPrice := s.createUsageCharge(sub)
	s.Require().NoError(s.GetStores().SubscriptionPhaseRepo.Create(ctx, &subscription.SubscriptionPhase{
		ID:             types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_PHASE),
		SubscriptionID: sub.ID,
		StartDate:      sub.StartDate,
		EnvironmentID:  types.GetEnvironmentID(ctx),
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}))

	_, err := s.service.Execute(ctx, sub.ID, markupRequest(dto.SubModifyMarkupActionSet, "25"))
	s.Require().Error(err)
	s.Contains(err.Error(), "subscription has phases")
	billed, _ := s.markupOpenPrice(sub.ID)
	s.Equal(planPrice.ID, billed.ID)
}

func (s *SubscriptionModificationServiceSuite) TestMarkupModification_RefusedWhilePlanIsAhead() {
	ctx := s.GetContext()
	sub := s.createActiveSub(s.createCustomer("markup-behind").ID)
	planPrice := s.createUsageCharge(sub)
	planPrice.Sequence = 5
	s.Require().NoError(s.GetStores().PriceRepo.Update(ctx, planPrice, false))

	_, err := s.service.Execute(ctx, sub.ID, markupRequest(dto.SubModifyMarkupActionSet, "25"))
	s.Require().Error(err)
	s.Contains(err.Error(), "plan prices have changed since the subscription was last synced")
	billed, lines := s.markupOpenPrice(sub.ID)
	s.Equal(1, lines)
	s.Equal(planPrice.ID, billed.ID)
}

func (s *SubscriptionModificationServiceSuite) TestMarkupModification_PeriodEnd() {
	ctx := s.GetContext()
	sub := s.createActiveSub(s.createCustomer("markup-period-end").ID)
	s.createUsageCharge(sub)
	req := markupRequest(dto.SubModifyMarkupActionSet, "25")
	req.MarkupParams.ChangeAt = lo.ToPtr(types.ScheduleTypePeriodEnd)
	svc := s.service.(*subscriptionModificationService).subscriptionService
	preview, err := s.service.Preview(ctx, sub.ID, req)
	s.Require().NoError(err)
	s.Require().Equal(&sub.CurrentPeriodEnd, preview.ScheduledAt)
	resp, err := s.service.Execute(ctx, sub.ID, req)
	s.Require().NoError(err)
	s.Require().NotNil(resp.ScheduleID)
	s.Nil(resp.Subscription.MarkupPercent)
	s.Empty(resp.ChangedResources.LineItems)
	_, err = s.service.Execute(ctx, sub.ID, req)
	s.Error(err)
	s.Require().NoError(svc.ProcessPendingMarkupChanges(ctx, sub, nil, sub.CurrentPeriodStart))
	s.Nil(sub.MarkupPercent)
	for range 2 {
		s.Require().NoError(svc.ProcessPendingMarkupChanges(ctx, sub, nil, sub.CurrentPeriodEnd))
	}
	s.Require().NotNil(sub.MarkupPercent)
	s.Equal("25", sub.MarkupPercent.String())
	_, lines := s.markupOpenPrice(sub.ID)
	s.Equal(2, lines)
	schedule, err := svc.SubScheduleRepo.Get(ctx, *resp.ScheduleID)
	s.Require().NoError(err)
	s.Equal(types.ScheduleStatusExecuted, schedule.Status)
}

func (s *SubscriptionModificationServiceSuite) TestMarkupModification_RevalidateAtRenewal() {
	ctx := s.GetContext()
	sub := s.createActiveSub(s.createCustomer("markup-renewal-sync").ID)
	planPrice := s.createUsageCharge(sub)
	req := markupRequest(dto.SubModifyMarkupActionSet, "15")
	req.MarkupParams.ChangeAt = lo.ToPtr(types.ScheduleTypePeriodEnd)
	resp, err := s.service.Execute(ctx, sub.ID, req)
	s.Require().NoError(err)
	planPrice.Sequence = 5
	s.Require().NoError(s.GetStores().PriceRepo.Update(ctx, planPrice, false))
	svc := s.service.(*subscriptionModificationService).subscriptionService
	s.Require().NoError(svc.ProcessPendingMarkupChanges(ctx, sub, nil, sub.CurrentPeriodEnd))
	schedule, err := svc.SubScheduleRepo.Get(ctx, *resp.ScheduleID)
	s.Require().NoError(err)
	s.Equal(types.ScheduleStatusFailed, schedule.Status)
	s.NotNil(schedule.ErrorMessage)
	s.Nil(sub.MarkupPercent)
	billed, lines := s.markupOpenPrice(sub.ID)
	s.Equal(1, lines)
	s.Equal(planPrice.ID, billed.ID)
}

func (s *SubscriptionModificationServiceSuite) TestMarkupModification_CancelScheduledRemoval() {
	ctx := s.GetContext()
	sub := s.createActiveSub(s.createCustomer("markup-cancel").ID)
	s.createUsageCharge(sub)
	_, err := s.service.Execute(ctx, sub.ID, markupRequest(dto.SubModifyMarkupActionSet, "25"))
	s.Require().NoError(err)
	req := markupRequest(dto.SubModifyMarkupActionRemove, "")
	req.MarkupParams.ChangeAt = lo.ToPtr(types.ScheduleTypePeriodEnd)
	resp, err := s.service.Execute(ctx, sub.ID, req)
	s.Require().NoError(err)
	svc := s.service.(*subscriptionModificationService).subscriptionService
	s.Require().NoError(NewSubscriptionScheduleService(svc.ServiceParams, nil).Cancel(ctx, *resp.ScheduleID))
	s.Require().NoError(svc.ProcessPendingMarkupChanges(ctx, sub, nil, sub.CurrentPeriodEnd))
	stored, err := svc.SubRepo.Get(ctx, sub.ID)
	s.Require().NoError(err)
	s.Equal("25", stored.MarkupPercent.String())
	_, lines := s.markupOpenPrice(sub.ID)
	s.Equal(2, lines)
}

func (s *SubscriptionModificationServiceSuite) TestMarkupModification_BindingPriceAtBoundary() {
	ctx := s.GetContext()
	sub := s.createActiveSub(s.createCustomer("markup-binding").ID)
	p := s.createUsageCharge(sub)
	_, err := s.GetStores().CommitmentRepo.Create(ctx, &commitment.Commitment{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_COMMITMENT), SubscriptionID: sub.ID, CustomerID: sub.CustomerID,
		ScopeEntityType: types.CommitmentScopePrice, ScopeEntityID: p.ID, Binding: true,
		StartDate: sub.StartDate, EndDate: &sub.CurrentPeriodEnd, CommitmentStatus: types.CommitmentStatusActive,
		BaseModel: types.GetDefaultBaseModel(ctx), EnvironmentID: types.GetEnvironmentID(ctx),
	})
	s.Require().NoError(err)
	req := markupRequest(dto.SubModifyMarkupActionSet, "25")
	_, err = s.service.Preview(ctx, sub.ID, req)
	s.Require().Error(err)
	req.MarkupParams.ChangeAt = lo.ToPtr(types.ScheduleTypePeriodEnd)
	_, err = s.service.Execute(ctx, sub.ID, req)
	s.Require().NoError(err, "the commitment ends at the requested boundary")
}
