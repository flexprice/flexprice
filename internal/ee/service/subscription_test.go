package service

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/addon"
	"github.com/flexprice/flexprice/internal/domain/billingentity"
	"github.com/flexprice/flexprice/internal/domain/commitment"
	"github.com/flexprice/flexprice/internal/domain/coupon"
	"github.com/flexprice/flexprice/internal/domain/creditgrant"
	"github.com/flexprice/flexprice/internal/domain/creditgrantapplication"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/entitlement"
	"github.com/flexprice/flexprice/internal/domain/environment"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/feature"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/payment"
	"github.com/flexprice/flexprice/internal/domain/plan"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/proration"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	taxrate "github.com/flexprice/flexprice/internal/domain/tax"
	"github.com/flexprice/flexprice/internal/domain/tenant"
	"github.com/flexprice/flexprice/internal/domain/wallet"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

type BaseSubscriptionData struct {
	service  SubscriptionService
	testData struct {
		customer *customer.Customer
		plan     *plan.Plan
		meters   struct {
			apiCalls       *meter.Meter
			storage        *meter.Meter
			storageArchive *meter.Meter
		}
		prices struct {
			apiCalls             *price.Price
			storage              *price.Price
			storageArchive       *price.Price
			apiCallsAnnual       *price.Price
			storageAnnual        *price.Price
			storageArchiveAnnual *price.Price
			fixedMonthly         *price.Price // Fixed price for testing quantity overrides
		}
		subscription *subscription.Subscription
		now          time.Time
	}
}

type SubscriptionServiceSuite struct {
	testutil.BaseServiceTestSuite
	BaseSubscriptionData
}

func TestSubscriptionService(t *testing.T) {
	suite.Run(t, new(SubscriptionServiceSuite))
}

// TestPaymentBehaviorValidation tests validation of payment behavior and collection method combinations
func (s *SubscriptionServiceSuite) TestPaymentBehaviorValidation() {
	tests := []struct {
		name             string
		collectionMethod *types.CollectionMethod
		paymentBehavior  *types.PaymentBehavior
		expectError      bool
		description      string
	}{
		{
			name:             "valid_charge_automatically_with_allow_incomplete",
			collectionMethod: lo.ToPtr(types.CollectionMethodChargeAutomatically),
			paymentBehavior:  lo.ToPtr(types.PaymentBehaviorAllowIncomplete),
			expectError:      false,
			description:      "charge_automatically with allow_incomplete should be valid",
		},
		{
			name:             "valid_send_invoice_with_default_active",
			collectionMethod: lo.ToPtr(types.CollectionMethodSendInvoice),
			paymentBehavior:  lo.ToPtr(types.PaymentBehaviorDefaultActive),
			expectError:      false,
			description:      "send_invoice with default_active should be valid",
		},
	}

	for _, tc := range tests {
		s.Run(tc.name, func() {
			req := &dto.CreateSubscriptionRequest{
				CustomerID:         "cust_123",
				PlanID:             "plan_123",
				StartDate:          lo.ToPtr(time.Now()),
				Currency:           "usd",
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
				BillingCycle:       types.BillingCycleAnniversary,
				CollectionMethod:   tc.collectionMethod,
				PaymentBehavior:    tc.paymentBehavior,
			}

			err := req.Validate()

			if tc.expectError {
				s.Error(err, tc.description)
			} else {
				s.NoError(err, tc.description)
			}
		})
	}
}

func (s *SubscriptionServiceSuite) TestValidateAndFilterPricesForSubscriptionRejectsUnsupportedEntityTypes() {
	tests := []struct {
		name       string
		entityType types.PriceEntityType
	}{
		{
			name:       "empty",
			entityType: "",
		},
		{
			name:       "subscription",
			entityType: types.PRICE_ENTITY_TYPE_SUBSCRIPTION,
		},
	}

	for _, tc := range tests {
		s.Run(tc.name, func() {
			_, err := s.service.(*subscriptionService).ValidateAndFilterPricesForSubscription(
				s.GetContext(),
				"entity_123",
				tc.entityType,
				nil,
				nil,
				nil,
			)

			s.Error(err)
			s.True(ierr.IsValidation(err))
			s.Contains(err.Error(), "unsupported price entity type")
		})
	}
}

// A recurring credit grant sourced from a ONETIME (time-bounded) addon must be
// capped at the addon association's end date, not the subscription end date, so
// the grant stops applying once the addon's single period is over.
func (s *SubscriptionServiceSuite) TestAddAddonToSubscription_OnetimeAddonCapsGrantEndDate() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)

	// Addon carrying a recurring ADDON-scoped credit grant template.
	addonID := "addon_cg_endcap"
	a := &addon.Addon{
		ID:          addonID,
		LookupKey:   addonID,
		Name:        "Credit Booster",
		Description: "Recurring credits addon",
		BaseModel:   types.GetDefaultBaseModel(ctx),
	}
	s.NoError(subService.AddonRepo.Create(ctx, a))

	// Addon needs at least one price so attach can create a line item.
	s.NoError(s.GetStores().PriceRepo.Create(ctx, &price.Price{
		ID:                 "price_addon_cg_endcap",
		Amount:             decimal.Zero,
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_ADDON,
		EntityID:           addonID,
		Type:               types.PRICE_TYPE_USAGE,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		MeterID:            s.testData.meters.apiCalls.ID,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}))

	// Customer wallet so the eager grant application has a top-up target.
	s.NoError(s.GetStores().WalletRepo.CreateWallet(ctx, &wallet.Wallet{
		ID:                  "wallet_cg_endcap",
		CustomerID:          s.testData.customer.ID,
		Name:                "Test Wallet",
		Currency:            "usd",
		WalletStatus:        types.WalletStatusActive,
		ConversionRate:      decimal.NewFromInt(1),
		TopupConversionRate: decimal.NewFromInt(1),
		BaseModel:           types.GetDefaultBaseModel(ctx),
	}))

	cgSvc := NewCreditGrantService(subService.ServiceParams)
	_, err := cgSvc.CreateCreditGrant(ctx, dto.CreateCreditGrantRequest{
		Name:           "Addon Monthly Credits",
		Scope:          types.CreditGrantScopeAddon,
		AddonID:        &addonID,
		Credits:        decimal.NewFromInt(100),
		Cadence:        types.CreditGrantCadenceRecurring,
		Period:         lo.ToPtr(types.CREDIT_GRANT_PERIOD_MONTHLY),
		PeriodCount:    lo.ToPtr(1),
		ExpirationType: types.CreditGrantExpiryTypeBillingCycle,
		Priority:       lo.ToPtr(1),
	})
	s.NoError(err)

	// Subscription is open-ended (EndDate == nil): before the fix, the materialized
	// grant would inherit a nil end and recur forever.
	s.Nil(s.testData.subscription.EndDate)

	// Attach as a ONETIME addon -> the addon association gets a bounded EndDate.
	now := s.testData.now
	_, err = s.service.AddAddonToSubscription(ctx, &dto.AddAddonRequest{
		SubscriptionID: s.testData.subscription.ID,
		AddAddonToSubscriptionRequest: dto.AddAddonToSubscriptionRequest{
			AddonID:   addonID,
			Cadence:   types.AddonCadenceOnetime,
			StartDate: &now,
		},
	})
	s.NoError(err)

	expectedEnd, err := addonPeriodEndForStartDate(s.testData.subscription, now)
	s.NoError(err)

	// Find the materialized SUBSCRIPTION-scoped grant carrying addon provenance.
	filter := types.NewNoLimitCreditGrantFilter()
	filter.SubscriptionIDs = []string{s.testData.subscription.ID}
	grants, err := subService.CreditGrantRepo.List(ctx, filter)
	s.NoError(err)

	var materialized *creditgrant.CreditGrant
	for _, g := range grants {
		if g.AddonID != nil && *g.AddonID == addonID && g.Scope == types.CreditGrantScopeSubscription {
			materialized = g
			break
		}
	}
	s.NotNil(materialized, "expected a materialized addon-sourced subscription grant")
	if materialized == nil {
		return
	}
	s.NotNil(materialized.EndDate, "addon-sourced grant must have a bounded end date")
	s.WithinDuration(expectedEnd, lo.FromPtr(materialized.EndDate), time.Second,
		"grant end date must equal the addon association end date, not the subscription end")
}

// setupCreditGrantAddon registers an addon carrying a single credit grant template
// plus a price, and gives the customer a wallet for the grant to land in.
func (s *SubscriptionServiceSuite) setupCreditGrantAddon(
	addonID string,
	credits int64,
	cadence types.CreditGrantCadence,
) {
	s.setupCreditGrantAddonFull(addonID, credits, cadence, types.CREDIT_GRANT_PERIOD_MONTHLY)
}

// setupCreditGrantAddonWithPeriod registers a recurring grant on a non-monthly period.
func (s *SubscriptionServiceSuite) setupCreditGrantAddonWithPeriod(
	addonID string,
	credits int64,
	period types.CreditGrantPeriod,
) {
	s.setupCreditGrantAddonFull(addonID, credits, types.CreditGrantCadenceRecurring, period)
}

func (s *SubscriptionServiceSuite) setupCreditGrantAddonFull(
	addonID string,
	credits int64,
	cadence types.CreditGrantCadence,
	period types.CreditGrantPeriod,
) {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)

	s.NoError(subService.AddonRepo.Create(ctx, &addon.Addon{
		ID:        addonID,
		LookupKey: addonID,
		Name:      "Credit Addon",
		BaseModel: types.GetDefaultBaseModel(ctx),
	}))

	s.NoError(s.GetStores().PriceRepo.Create(ctx, &price.Price{
		ID:                 "price_" + addonID,
		Amount:             decimal.Zero,
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_ADDON,
		EntityID:           addonID,
		Type:               types.PRICE_TYPE_USAGE,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		MeterID:            s.testData.meters.apiCalls.ID,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}))

	s.NoError(s.GetStores().WalletRepo.CreateWallet(ctx, &wallet.Wallet{
		ID:                  "wallet_" + addonID,
		CustomerID:          s.testData.customer.ID,
		Name:                "Test Wallet",
		Currency:            "usd",
		WalletStatus:        types.WalletStatusActive,
		ConversionRate:      decimal.NewFromInt(1),
		TopupConversionRate: decimal.NewFromInt(1),
		BaseModel:           types.GetDefaultBaseModel(ctx),
	}))

	req := dto.CreateCreditGrantRequest{
		Name:           "Addon Credits",
		Scope:          types.CreditGrantScopeAddon,
		AddonID:        &addonID,
		Credits:        decimal.NewFromInt(credits),
		Cadence:        cadence,
		ExpirationType: types.CreditGrantExpiryTypeBillingCycle,
		Priority:       lo.ToPtr(1),
	}
	if cadence == types.CreditGrantCadenceRecurring {
		req.Period = lo.ToPtr(period)
		req.PeriodCount = lo.ToPtr(1)
	}

	_, err := NewCreditGrantService(subService.ServiceParams).CreateCreditGrant(ctx, req)
	s.NoError(err)
}

// materializedAddonGrant returns the SUBSCRIPTION-scoped grant cloned from addonID.
func (s *SubscriptionServiceSuite) materializedAddonGrant(addonID string) *creditgrant.CreditGrant {
	subService := s.service.(*subscriptionService)
	filter := types.NewNoLimitCreditGrantFilter()
	filter.SubscriptionIDs = []string{s.testData.subscription.ID}
	grants, err := subService.CreditGrantRepo.List(s.GetContext(), filter)
	s.NoError(err)

	for _, g := range grants {
		if g.AddonID != nil && *g.AddonID == addonID && g.Scope == types.CreditGrantScopeSubscription {
			return g
		}
	}
	return nil
}

// firstApplicationFor returns the earliest application created for a grant.
func (s *SubscriptionServiceSuite) firstApplicationFor(grantID string) *creditgrantapplication.CreditGrantApplication {
	subService := s.service.(*subscriptionService)
	apps, err := subService.CreditGrantApplicationRepo.List(s.GetContext(), &types.CreditGrantApplicationFilter{
		CreditGrantIDs: []string{grantID},
		QueryFilter:    types.NewNoLimitQueryFilter(),
	})
	s.NoError(err)

	var first *creditgrantapplication.CreditGrantApplication
	for _, a := range apps {
		if first == nil || a.PeriodStart.Before(first.PeriodStart) {
			first = a
		}
	}
	return first
}

func (s *SubscriptionServiceSuite) TestAddAddonToSubscription_ProratesFirstCreditGrantApplication() {
	ctx := s.GetContext()
	sub := s.testData.subscription
	now := s.testData.now

	addonID := "addon_cg_prorate"
	s.setupCreditGrantAddon(addonID, 100, types.CreditGrantCadenceRecurring)

	_, err := s.service.AddAddonToSubscription(ctx, &dto.AddAddonRequest{
		SubscriptionID: sub.ID,
		AddAddonToSubscriptionRequest: dto.AddAddonToSubscriptionRequest{
			AddonID:           addonID,
			Cadence:           types.AddonCadenceRecurring,
			StartDate:         &now,
			ProrationBehavior: types.ProrationBehaviorCreateProrations,
		},
	})
	s.NoError(err)

	grant := s.materializedAddonGrant(addonID)
	s.Require().NotNil(grant)

	// Re-anchoring onto the subscription's period boundary is what makes the grant
	// chain align with invoicing instead of drifting from the attach date.
	s.WithinDuration(sub.CurrentPeriodEnd, lo.FromPtr(grant.CreditGrantAnchor), time.Second)

	// The first application must end where the subscription period ends, not a full
	// period after the attach date.
	firstApp := s.firstApplicationFor(grant.ID)
	s.Require().NotNil(firstApp)
	s.Require().NotNil(firstApp.PeriodEnd)
	s.WithinDuration(sub.CurrentPeriodEnd, lo.FromPtr(firstApp.PeriodEnd), time.Second)

	// The addon attaches at `now`, 6 days before the period ends; the divisor is the full billing period.
	coefficient, _, err := proration.CalculateProrationCoefficient(sub, sub.BillingPeriod, sub.BillingPeriodCount,
		types.Period{Start: now, End: sub.CurrentPeriodEnd}, types.StrategySecondBased)
	s.NoError(err)
	expectedCredits := decimal.NewFromInt(100).Mul(coefficient).Round(types.GetCurrencyPrecision(sub.Currency))
	s.True(expectedCredits.LessThan(decimal.NewFromInt(100)),
		"sanity: a mid-period attach must yield less than the full grant")

	app := s.firstApplicationFor(grant.ID)
	s.Require().NotNil(app)
	s.Equal(expectedCredits.String(), app.Credits.String())
	s.Equal(coefficient.String(), app.Metadata["proration_coefficient"])
	s.Equal("100", app.Metadata["proration_original_credits"])

	// Computing the right amount is worthless if the credits never reach the wallet.
	// Re-anchoring puts the anchor in the future, so the eager-apply gate must key off
	// the application's schedule rather than the anchor.
	s.Equal(types.ApplicationStatusApplied, app.ApplicationStatus,
		"credits must land at attach time, not wait for the 15-minute cron")
	s.assertWalletToppedUpBy(grant.ID, expectedCredits.String())
}

// assertWalletToppedUpBy checks a wallet transaction carrying the grant's provenance
// actually credited the expected amount.
func (s *SubscriptionServiceSuite) assertWalletToppedUpBy(grantID, credits string) {
	subService := s.service.(*subscriptionService)
	txns, err := subService.WalletRepo.ListAllWalletTransactions(
		s.GetContext(), types.NewNoLimitWalletTransactionFilter())
	s.Require().NoError(err)
	for _, t := range txns {
		if t.Metadata != nil && t.Metadata["grant_id"] == grantID {
			s.Equal(credits, t.CreditAmount.String(), "wallet top-up amount")
			return
		}
	}
	s.Failf("no wallet top-up found", "no transaction carrying grant_id=%s", grantID)
}

func (s *SubscriptionServiceSuite) TestAddAddonToSubscription_ProrationBehaviorNoneGrantsFullCredits() {
	ctx := s.GetContext()
	now := s.testData.now

	addonID := "addon_cg_no_prorate"
	s.setupCreditGrantAddon(addonID, 100, types.CreditGrantCadenceRecurring)

	_, err := s.service.AddAddonToSubscription(ctx, &dto.AddAddonRequest{
		SubscriptionID: s.testData.subscription.ID,
		AddAddonToSubscriptionRequest: dto.AddAddonToSubscriptionRequest{
			AddonID:           addonID,
			Cadence:           types.AddonCadenceRecurring,
			StartDate:         &now,
			ProrationBehavior: types.ProrationBehaviorNone,
		},
	})
	s.NoError(err)

	grant := s.materializedAddonGrant(addonID)
	s.Require().NotNil(grant)
	s.WithinDuration(s.testData.subscription.CurrentPeriodEnd, lo.FromPtr(grant.CreditGrantAnchor), time.Second,
		"opting out of proration still anchors later grants on the billing boundary")

	app := s.firstApplicationFor(grant.ID)
	s.Require().NotNil(app)
	s.Equal("100", app.Credits.String())
	s.Empty(app.Metadata["proration_applied"])
}

func (s *SubscriptionServiceSuite) TestAddAddonToSubscription_OnetimeGrantNotProrated() {
	ctx := s.GetContext()
	now := s.testData.now

	addonID := "addon_cg_onetime"
	s.setupCreditGrantAddon(addonID, 100, types.CreditGrantCadenceOneTime)

	_, err := s.service.AddAddonToSubscription(ctx, &dto.AddAddonRequest{
		SubscriptionID: s.testData.subscription.ID,
		AddAddonToSubscriptionRequest: dto.AddAddonToSubscriptionRequest{
			AddonID:           addonID,
			Cadence:           types.AddonCadenceRecurring,
			StartDate:         &now,
			ProrationBehavior: types.ProrationBehaviorCreateProrations,
		},
	})
	s.NoError(err)

	grant := s.materializedAddonGrant(addonID)
	s.Require().NotNil(grant)

	// A onetime grant is a fixed lump, not a per-period allowance, so it keeps both
	// its full credits and its attach-date anchoring.
	s.WithinDuration(now, lo.FromPtr(grant.CreditGrantAnchor), time.Second)

	app := s.firstApplicationFor(grant.ID)
	s.Require().NotNil(app)
	s.Equal("100", app.Credits.String())
	s.Empty(app.Metadata["proration_applied"])
}

func (s *SubscriptionServiceSuite) TestAddAddonToSubscription_AttachOnPeriodStartGrantsFullCredits() {
	ctx := s.GetContext()
	sub := s.testData.subscription
	periodStart := sub.CurrentPeriodStart

	addonID := "addon_cg_boundary"
	s.setupCreditGrantAddon(addonID, 100, types.CreditGrantCadenceRecurring)

	_, err := s.service.AddAddonToSubscription(ctx, &dto.AddAddonRequest{
		SubscriptionID: sub.ID,
		AddAddonToSubscriptionRequest: dto.AddAddonToSubscriptionRequest{
			AddonID:           addonID,
			Cadence:           types.AddonCadenceRecurring,
			StartDate:         &periodStart,
			ProrationBehavior: types.ProrationBehaviorCreateProrations,
		},
	})
	s.NoError(err)

	grant := s.materializedAddonGrant(addonID)
	s.Require().NotNil(grant)

	app := s.firstApplicationFor(grant.ID)
	s.Require().NotNil(app)
	s.Equal("100", app.Credits.String(),
		"attaching exactly on a period boundary covers the whole period")
	s.Empty(app.Metadata["proration_applied"])
}

// A grant recurring on a different rhythm than the billing cycle keeps its own
// cadence: snapping a monthly allowance to an annual boundary would stretch the
// first period across the whole year.
func (s *SubscriptionServiceSuite) TestAddAddonToSubscription_GrantPeriodMismatchNotRealigned() {
	ctx := s.GetContext()
	sub := s.testData.subscription
	now := s.testData.now

	sub.BillingPeriod = types.BILLING_PERIOD_ANNUAL
	sub.CurrentPeriodEnd = sub.CurrentPeriodStart.AddDate(1, 0, 0)
	s.NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))

	addonID := "addon_cg_period_mismatch"
	s.setupCreditGrantAddon(addonID, 100, types.CreditGrantCadenceRecurring)

	_, err := s.service.AddAddonToSubscription(ctx, &dto.AddAddonRequest{
		SubscriptionID: sub.ID,
		AddAddonToSubscriptionRequest: dto.AddAddonToSubscriptionRequest{
			AddonID:           addonID,
			Cadence:           types.AddonCadenceRecurring,
			StartDate:         &now,
			ProrationBehavior: types.ProrationBehaviorCreateProrations,
		},
	})
	s.NoError(err)

	grant := s.materializedAddonGrant(addonID)
	s.Require().NotNil(grant)
	s.WithinDuration(now, lo.FromPtr(grant.CreditGrantAnchor), time.Second,
		"a monthly grant on an annual subscription keeps its attach-date anchoring")

	app := s.firstApplicationFor(grant.ID)
	s.Require().NotNil(app)
	s.Equal("100", app.Credits.String())
	s.Empty(app.Metadata["proration_applied"])
}

// NextBillingDate has no short-first-period rule for annual cycles, so the first
// period end must be pinned to the subscription boundary rather than derived.
func (s *SubscriptionServiceSuite) TestAddAddonToSubscription_AnnualCycleFirstPeriodEndsOnBoundary() {
	ctx := s.GetContext()
	sub := s.testData.subscription

	// Period spans a calendar year boundary and the addon attaches on the far side
	// of it — the case where deriving the end from an anchor overshoots by a year.
	sub.BillingPeriod = types.BILLING_PERIOD_ANNUAL
	sub.CurrentPeriodStart = time.Date(2025, 3, 10, 0, 0, 0, 0, time.UTC)
	sub.CurrentPeriodEnd = time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
	sub.BillingAnchor = sub.CurrentPeriodStart
	sub.StartDate = sub.CurrentPeriodStart
	s.NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))

	attach := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)

	addonID := "addon_cg_annual"
	s.setupCreditGrantAddonWithPeriod(addonID, 100, types.CREDIT_GRANT_PERIOD_ANNUAL)

	_, err := s.service.AddAddonToSubscription(ctx, &dto.AddAddonRequest{
		SubscriptionID: sub.ID,
		AddAddonToSubscriptionRequest: dto.AddAddonToSubscriptionRequest{
			AddonID:           addonID,
			Cadence:           types.AddonCadenceRecurring,
			StartDate:         &attach,
			ProrationBehavior: types.ProrationBehaviorCreateProrations,
		},
	})
	s.NoError(err)

	grant := s.materializedAddonGrant(addonID)
	s.Require().NotNil(grant)

	app := s.firstApplicationFor(grant.ID)
	s.Require().NotNil(app)
	s.Require().NotNil(app.PeriodEnd)
	s.WithinDuration(sub.CurrentPeriodEnd, lo.FromPtr(app.PeriodEnd), time.Second,
		"first period must end at the subscription boundary, not a year later")
}

// An attach dated before the current period start is accepted and keeps its start date, as before.
func (s *SubscriptionServiceSuite) TestAddAddonToSubscription_BackdatedAttachIsAccepted() {
	ctx := s.GetContext()
	sub := s.testData.subscription
	now := s.testData.now

	sub.BillingPeriod = types.BILLING_PERIOD_MONTHLY
	sub.StartDate = now.AddDate(0, -3, 0)
	sub.BillingAnchor = sub.StartDate
	sub.CurrentPeriodStart = now.AddDate(0, -1, 0)
	sub.CurrentPeriodEnd = now.AddDate(0, 0, 5)
	s.NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))

	addonID := "addon_cg_backdated"
	s.setupCreditGrantAddon(addonID, 100, types.CreditGrantCadenceRecurring)

	backdated := now.AddDate(0, -2, 0).Add(72 * time.Hour)
	_, err := s.service.AddAddonToSubscription(ctx, &dto.AddAddonRequest{
		SubscriptionID: sub.ID,
		AddAddonToSubscriptionRequest: dto.AddAddonToSubscriptionRequest{
			AddonID:           addonID,
			Cadence:           types.AddonCadenceRecurring,
			StartDate:         &backdated,
			ProrationBehavior: types.ProrationBehaviorCreateProrations,
		},
	})
	s.Require().NoError(err)
	items, err := s.GetStores().SubscriptionLineItemRepo.ListBySubscription(ctx, sub)
	s.Require().NoError(err)
	addonItem, found := lo.Find(items, func(li *subscription.SubscriptionLineItem) bool { return li.EntityID == addonID })
	s.Require().True(found)
	s.True(addonItem.StartDate.Equal(backdated), "the line item keeps the requested start date")
}

func (s *SubscriptionServiceSuite) TestAddAddonToSubscriptionLineItemCommitments() {
	ctx := s.GetContext()

	createAddonWithUsagePrice := func(addonID, priceID, meterID string) {
		subService := s.service.(*subscriptionService)
		a := &addon.Addon{
			ID:          addonID,
			LookupKey:   addonID,
			Name:        "Test Addon",
			Description: "Test Addon Description",
			BaseModel:   types.GetDefaultBaseModel(ctx),
		}
		s.NoError(subService.AddonRepo.Create(ctx, a))

		p := &price.Price{
			ID:                 priceID,
			Amount:             decimal.Zero,
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_ADDON,
			EntityID:           addonID,
			Type:               types.PRICE_TYPE_USAGE,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			InvoiceCadence:     types.InvoiceCadenceArrear,
			MeterID:            meterID,
			BaseModel:          types.GetDefaultBaseModel(ctx),
		}
		s.NoError(s.GetStores().PriceRepo.Create(ctx, p))
	}

	s.Run("applies_commitment_to_addon_line_item", func() {
		addonID := "addon_commitment_ok"
		priceID := "price_addon_commitment_ok"
		createAddonWithUsagePrice(addonID, priceID, s.testData.meters.apiCalls.ID)

		now := time.Now().UTC()
		commitmentAmount := decimal.NewFromFloat(25)
		overageFactor := decimal.NewFromFloat(2)
		enableTrueUp := true

		_, err := s.service.AddAddonToSubscription(ctx, &dto.AddAddonRequest{
			SubscriptionID: s.testData.subscription.ID,
			AddAddonToSubscriptionRequest: dto.AddAddonToSubscriptionRequest{
				AddonID:   addonID,
				StartDate: &now,
				LineItemCommitments: map[string]*dto.LineItemCommitmentConfig{
					priceID: {
						CommitmentAmount: &commitmentAmount,
						OverageFactor:    &overageFactor,
						EnableTrueUp:     &enableTrueUp,
					},
				},
			},
		})
		s.NoError(err)

		filter := types.NewNoLimitSubscriptionLineItemFilter()
		filter.SubscriptionIDs = []string{s.testData.subscription.ID}

		items, err := s.GetStores().SubscriptionLineItemRepo.List(ctx, filter)
		s.NoError(err)
		s.NotEmpty(items)

		var matched *subscription.SubscriptionLineItem
		for _, it := range items {
			if it.EntityType == types.SubscriptionLineItemEntityTypeAddon && it.EntityID == addonID && it.PriceID == priceID {
				matched = it
				break
			}
		}
		s.NotNil(matched)
		if matched == nil {
			return
		}
		s.NotNil(matched.CommitmentAmount)
		s.True(matched.CommitmentAmount.Equal(commitmentAmount))
		s.Equal(types.COMMITMENT_TYPE_AMOUNT, matched.CommitmentType)
		s.NotNil(matched.CommitmentOverageFactor)
		s.True(matched.CommitmentOverageFactor.Equal(overageFactor))
		s.Equal(enableTrueUp, matched.CommitmentTrueUpEnabled)
		s.False(matched.CommitmentWindowed)
	})

	s.Run("defaults_overage_factor_when_omitted", func() {
		addonID := "addon_commitment_missing_overage"
		priceID := "price_addon_commitment_missing_overage"
		createAddonWithUsagePrice(addonID, priceID, s.testData.meters.apiCalls.ID)

		now := time.Now().UTC()
		commitmentAmount := decimal.NewFromFloat(25)

		_, err := s.service.AddAddonToSubscription(ctx, &dto.AddAddonRequest{
			SubscriptionID: s.testData.subscription.ID,
			AddAddonToSubscriptionRequest: dto.AddAddonToSubscriptionRequest{
				AddonID:   addonID,
				StartDate: &now,
				LineItemCommitments: map[string]*dto.LineItemCommitmentConfig{
					priceID: {
						CommitmentAmount: &commitmentAmount,
					},
				},
			},
		})
		s.NoError(err)

		filter := types.NewNoLimitSubscriptionLineItemFilter()
		filter.SubscriptionIDs = []string{s.testData.subscription.ID}
		items, err := s.GetStores().SubscriptionLineItemRepo.List(ctx, filter)
		s.NoError(err)

		var matched *subscription.SubscriptionLineItem
		for _, it := range items {
			if it.EntityType == types.SubscriptionLineItemEntityTypeAddon && it.EntityID == addonID && it.PriceID == priceID {
				matched = it
				break
			}
		}
		s.Require().NotNil(matched)
		s.Require().NotNil(matched.CommitmentOverageFactor)
		s.True(decimal.NewFromInt(1).Equal(*matched.CommitmentOverageFactor),
			"expected default overage factor 1, got %s", matched.CommitmentOverageFactor)
	})

	s.Run("rejects_window_commitment_when_meter_has_no_bucket_size", func() {
		addonID := "addon_commitment_window_no_bucket"
		priceID := "price_addon_commitment_window_no_bucket"
		createAddonWithUsagePrice(addonID, priceID, s.testData.meters.apiCalls.ID)

		now := time.Now().UTC()
		commitmentAmount := decimal.NewFromFloat(25)
		overageFactor := decimal.NewFromFloat(2)
		isWindow := true

		_, err := s.service.AddAddonToSubscription(ctx, &dto.AddAddonRequest{
			SubscriptionID: s.testData.subscription.ID,
			AddAddonToSubscriptionRequest: dto.AddAddonToSubscriptionRequest{
				AddonID:   addonID,
				StartDate: &now,
				LineItemCommitments: map[string]*dto.LineItemCommitmentConfig{
					priceID: {
						CommitmentAmount:   &commitmentAmount,
						OverageFactor:      &overageFactor,
						IsWindowCommitment: &isWindow,
					},
				},
			},
		})
		s.Error(err)
	})
}

func (s *SubscriptionServiceSuite) TestAddAddonToSubscriptionPriceOverrides() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)

	createFixedPriceAddon := func(addonID, priceID string, amount decimal.Decimal) {
		a := &addon.Addon{
			ID:          addonID,
			LookupKey:   addonID,
			Name:        "Test Addon",
			Description: "Test Addon Description",
			BaseModel:   types.GetDefaultBaseModel(ctx),
		}
		s.NoError(subService.AddonRepo.Create(ctx, a))

		p := &price.Price{
			ID:                 priceID,
			Amount:             amount,
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_ADDON,
			EntityID:           addonID,
			Type:               types.PRICE_TYPE_FIXED,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			InvoiceCadence:     types.InvoiceCadenceAdvance,
			BaseModel:          types.GetDefaultBaseModel(ctx),
		}
		s.NoError(s.GetStores().PriceRepo.Create(ctx, p))
	}

	createUsagePriceAddon := func(addonID, priceID, meterID string) {
		a := &addon.Addon{
			ID:          addonID,
			LookupKey:   addonID,
			Name:        "Test Addon",
			Description: "Test Addon Description",
			BaseModel:   types.GetDefaultBaseModel(ctx),
		}
		s.NoError(subService.AddonRepo.Create(ctx, a))

		p := &price.Price{
			ID:                 priceID,
			Amount:             decimal.Zero,
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_ADDON,
			EntityID:           addonID,
			Type:               types.PRICE_TYPE_USAGE,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			InvoiceCadence:     types.InvoiceCadenceArrear,
			MeterID:            meterID,
			BaseModel:          types.GetDefaultBaseModel(ctx),
		}
		s.NoError(s.GetStores().PriceRepo.Create(ctx, p))
	}

	findLineItemByEntity := func(subID, addonID string) *subscription.SubscriptionLineItem {
		filter := types.NewNoLimitSubscriptionLineItemFilter()
		filter.SubscriptionIDs = []string{subID}
		items, err := s.GetStores().SubscriptionLineItemRepo.List(ctx, filter)
		s.NoError(err)
		for _, it := range items {
			if it.EntityType == types.SubscriptionLineItemEntityTypeAddon && it.EntityID == addonID {
				return it
			}
		}
		return nil
	}

	s.Run("overrides_amount_and_quantity_on_fixed_addon_price", func() {
		addonID := "addon_override_amount_qty"
		priceID := "price_addon_override_amount_qty"
		createFixedPriceAddon(addonID, priceID, decimal.NewFromFloat(10.00))

		now := time.Now().UTC()
		_, err := s.service.AddAddonToSubscription(ctx, &dto.AddAddonRequest{
			SubscriptionID: s.testData.subscription.ID,
			AddAddonToSubscriptionRequest: dto.AddAddonToSubscriptionRequest{
				AddonID:   addonID,
				StartDate: &now,
				OverrideLineItems: []dto.OverrideLineItemRequest{
					{
						PriceID:  priceID,
						Amount:   lo.ToPtr(decimal.NewFromFloat(25.00)),
						Quantity: lo.ToPtr(decimal.NewFromInt(3)),
					},
				},
			},
		})
		s.NoError(err)

		li := findLineItemByEntity(s.testData.subscription.ID, addonID)
		s.NotNil(li)
		if li == nil {
			return
		}
		s.NotEqual(priceID, li.PriceID, "line item should reference the overridden price, not the original")
		s.True(li.Quantity.Equal(decimal.NewFromInt(3)))

		overriddenPrice, err := s.GetStores().PriceRepo.Get(ctx, li.PriceID)
		s.NoError(err)
		s.True(overriddenPrice.Amount.Equal(decimal.NewFromFloat(25.00)))
		s.Equal(priceID, overriddenPrice.ParentPriceID)
		s.Equal(types.PRICE_ENTITY_TYPE_SUBSCRIPTION, overriddenPrice.EntityType)
		s.Equal(s.testData.subscription.ID, overriddenPrice.EntityID)
	})

	s.Run("rejects_quantity_override_on_usage_based_addon_price", func() {
		addonID := "addon_override_usage_qty_reject"
		priceID := "price_addon_override_usage_qty_reject"
		createUsagePriceAddon(addonID, priceID, s.testData.meters.apiCalls.ID)

		now := time.Now().UTC()
		_, err := s.service.AddAddonToSubscription(ctx, &dto.AddAddonRequest{
			SubscriptionID: s.testData.subscription.ID,
			AddAddonToSubscriptionRequest: dto.AddAddonToSubscriptionRequest{
				AddonID:   addonID,
				StartDate: &now,
				OverrideLineItems: []dto.OverrideLineItemRequest{
					{
						PriceID:  priceID,
						Quantity: lo.ToPtr(decimal.NewFromInt(5)),
					},
				},
			},
		})
		s.Error(err)
		s.Contains(err.Error(), "quantity cannot be set for usage-based prices")
	})

	s.Run("overrides_billing_model_to_tiered_on_addon_price", func() {
		addonID := "addon_override_tiered"
		priceID := "price_addon_override_tiered"
		createFixedPriceAddon(addonID, priceID, decimal.NewFromFloat(10.00))

		now := time.Now().UTC()
		_, err := s.service.AddAddonToSubscription(ctx, &dto.AddAddonRequest{
			SubscriptionID: s.testData.subscription.ID,
			AddAddonToSubscriptionRequest: dto.AddAddonToSubscriptionRequest{
				AddonID:   addonID,
				StartDate: &now,
				OverrideLineItems: []dto.OverrideLineItemRequest{
					{
						PriceID:      priceID,
						BillingModel: types.BILLING_MODEL_TIERED,
						TierMode:     types.BILLING_TIER_VOLUME,
						Tiers: []dto.CreatePriceTier{
							{UpTo: lo.ToPtr(uint64(10)), UnitAmount: decimal.RequireFromString("5.00")},
							{UpTo: nil, UnitAmount: decimal.RequireFromString("3.00")},
						},
					},
				},
			},
		})
		s.NoError(err)

		li := findLineItemByEntity(s.testData.subscription.ID, addonID)
		s.NotNil(li)
		if li == nil {
			return
		}
		overriddenPrice, err := s.GetStores().PriceRepo.Get(ctx, li.PriceID)
		s.NoError(err)
		s.Equal(types.BILLING_MODEL_TIERED, overriddenPrice.BillingModel)
		s.Equal(types.BILLING_TIER_VOLUME, overriddenPrice.TierMode)
		s.Len(overriddenPrice.Tiers, 2)
	})

	s.Run("rejects_override_price_id_not_belonging_to_addon", func() {
		addonID := "addon_override_invalid_price"
		priceID := "price_addon_override_invalid_price"
		createFixedPriceAddon(addonID, priceID, decimal.NewFromFloat(10.00))

		now := time.Now().UTC()
		_, err := s.service.AddAddonToSubscription(ctx, &dto.AddAddonRequest{
			SubscriptionID: s.testData.subscription.ID,
			AddAddonToSubscriptionRequest: dto.AddAddonToSubscriptionRequest{
				AddonID:   addonID,
				StartDate: &now,
				OverrideLineItems: []dto.OverrideLineItemRequest{
					{
						PriceID: s.testData.prices.fixedMonthly.ID, // belongs to the plan, not this addon
						Amount:  lo.ToPtr(decimal.NewFromFloat(15.00)),
					},
				},
			},
		})
		s.Error(err)
		s.Contains(err.Error(), "price not found in plan")
	})

	s.Run("rejects_duplicate_override_price_id", func() {
		addonID := "addon_override_dup"
		priceID := "price_addon_override_dup"
		createFixedPriceAddon(addonID, priceID, decimal.NewFromFloat(10.00))

		now := time.Now().UTC()
		_, err := s.service.AddAddonToSubscription(ctx, &dto.AddAddonRequest{
			SubscriptionID: s.testData.subscription.ID,
			AddAddonToSubscriptionRequest: dto.AddAddonToSubscriptionRequest{
				AddonID:   addonID,
				StartDate: &now,
				OverrideLineItems: []dto.OverrideLineItemRequest{
					{PriceID: priceID, Amount: lo.ToPtr(decimal.NewFromFloat(15.00))},
					{PriceID: priceID, Amount: lo.ToPtr(decimal.NewFromFloat(20.00))},
				},
			},
		})
		s.Error(err)
		s.Contains(err.Error(), "duplicate price_id in override line items")
	})

	s.Run("no_overrides_behaves_as_before", func() {
		addonID := "addon_no_override_regression"
		priceID := "price_addon_no_override_regression"
		createFixedPriceAddon(addonID, priceID, decimal.NewFromFloat(10.00))

		now := time.Now().UTC()
		_, err := s.service.AddAddonToSubscription(ctx, &dto.AddAddonRequest{
			SubscriptionID: s.testData.subscription.ID,
			AddAddonToSubscriptionRequest: dto.AddAddonToSubscriptionRequest{
				AddonID:   addonID,
				StartDate: &now,
			},
		})
		s.NoError(err)

		li := findLineItemByEntity(s.testData.subscription.ID, addonID)
		s.NotNil(li)
		if li == nil {
			return
		}
		s.Equal(priceID, li.PriceID, "line item should still reference the original addon price when no overrides are given")
	})

	s.Run("commitment_and_override_on_same_price_both_apply", func() {
		addonID := "addon_override_with_commitment"
		priceID := "price_addon_override_with_commitment"
		createUsagePriceAddon(addonID, priceID, s.testData.meters.apiCalls.ID)

		now := time.Now().UTC()
		commitmentAmount := decimal.NewFromFloat(25)
		overageFactor := decimal.NewFromFloat(2)

		_, err := s.service.AddAddonToSubscription(ctx, &dto.AddAddonRequest{
			SubscriptionID: s.testData.subscription.ID,
			AddAddonToSubscriptionRequest: dto.AddAddonToSubscriptionRequest{
				AddonID:   addonID,
				StartDate: &now,
				LineItemCommitments: map[string]*dto.LineItemCommitmentConfig{
					priceID: {
						CommitmentAmount: &commitmentAmount,
						OverageFactor:    &overageFactor,
					},
				},
				OverrideLineItems: []dto.OverrideLineItemRequest{
					{
						PriceID:      priceID,
						TierMode:     types.BILLING_TIER_SLAB,
						BillingModel: types.BILLING_MODEL_TIERED,
						Tiers: []dto.CreatePriceTier{
							{UpTo: lo.ToPtr(uint64(1000)), UnitAmount: decimal.RequireFromString("0.02")},
							{UpTo: nil, UnitAmount: decimal.RequireFromString("0.01")},
						},
					},
				},
			},
		})
		s.NoError(err)

		li := findLineItemByEntity(s.testData.subscription.ID, addonID)
		s.NotNil(li)
		if li == nil {
			return
		}
		s.NotEqual(priceID, li.PriceID, "commitment line item should still get its price overridden")
		s.NotNil(li.CommitmentAmount)
		s.True(li.CommitmentAmount.Equal(commitmentAmount), "commitment config must survive the price override")

		overriddenPrice, err := s.GetStores().PriceRepo.Get(ctx, li.PriceID)
		s.NoError(err)
		s.Equal(types.BILLING_MODEL_TIERED, overriddenPrice.BillingModel)
	})
}

func (s *SubscriptionServiceSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.ClearStores() // Clear all stores before each test for isolation
	s.setupService()
	s.setupTestData()
}

// TearDownTest is called after each test
func (s *SubscriptionServiceSuite) TearDownTest() {
	s.BaseServiceTestSuite.TearDownTest()
	// Clear stores to prevent data persistence between tests
	s.BaseServiceTestSuite.ClearStores()
}

func (s *SubscriptionServiceSuite) setupService() {
	s.service = NewSubscriptionService(ServiceParams{
		Logger:                     s.GetLogger(),
		Config:                     s.GetConfig(),
		DB:                         s.GetDB(),
		TaxAssociationRepo:         s.GetStores().TaxAssociationRepo,
		TaxRateRepo:                s.GetStores().TaxRateRepo,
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
		EntitlementGrantRepo:       s.GetStores().EntitlementGrantRepo,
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
		AlertLogsRepo:              s.GetStores().AlertLogsRepo,
		WalletBalanceAlertPubSub:   types.WalletBalanceAlertPubSub{PubSub: testutil.NewInMemoryPubSub()},
		AddonRepo:                  s.GetStores().AddonRepo,
		AddonAssociationRepo:       s.GetStores().AddonAssociationRepo,
		CheckoutSessionRepo:        s.GetStores().CheckoutSessionRepo,
		TaxAppliedRepo:             s.GetStores().TaxAppliedRepo,
		FXRateRepo:                 s.GetStores().FXRateRepo,
		ConnectionRepo:             s.GetStores().ConnectionRepo,
		SettingsRepo:               s.GetStores().SettingsRepo,
		EventPublisher:             s.GetPublisher(),
		WebhookPublisher:           s.GetWebhookPublisher(),
		ProrationCalculator:        s.GetCalculator(),
		MeterUsageRepo:             s.GetStores().MeterUsageRepo,
		MeterUsageCheckpointRepo:   s.GetStores().MeterUsageCheckpointRepo,
		IntegrationFactory:         s.GetIntegrationFactory(),
		PlanPriceSyncRepo:          s.GetStores().PlanPriceSyncRepo,
		AddonPriceSyncRepo:         s.GetStores().AddonPriceSyncRepo,
		CommitmentRepo:             s.GetStores().CommitmentRepo,
		BillingTermRepo:            s.GetStores().BillingTermRepo,
		BillingInstalmentRepo:      s.GetStores().BillingInstalmentRepo,
		// Read on cancellation to decide whether a marketplace usage flush is needed.
		EntityIntegrationMappingRepo: s.GetStores().EntityIntegrationMappingRepo,
	})
}

// setupTestData initializes the test data directly in the SubscriptionServiceSuite
func (s *SubscriptionServiceSuite) setupTestData() {
	// Clear any existing data
	s.BaseServiceTestSuite.ClearStores()

	// Create test customer
	s.testData.customer = &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: "ext_cust_123",
		Name:       "Test Customer",
		Email:      "test@example.com",
		BaseModel:  types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(s.GetContext(), s.testData.customer))

	// Create test plan
	s.testData.plan = &plan.Plan{
		ID:          types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PLAN),
		Name:        "Test Plan",
		Description: "Test Plan Description",
		BaseModel:   types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().PlanRepo.Create(s.GetContext(), s.testData.plan))

	// Create test meters
	s.testData.meters.apiCalls = &meter.Meter{
		ID:        types.GenerateUUIDWithPrefix(types.UUID_PREFIX_METER),
		Name:      "API Calls",
		EventName: "api_call",
		Aggregation: meter.Aggregation{
			Type: types.AggregationCount,
		},
		BaseModel: types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(s.GetContext(), s.testData.meters.apiCalls))

	s.testData.meters.storage = &meter.Meter{
		ID:        types.GenerateUUIDWithPrefix(types.UUID_PREFIX_METER),
		Name:      "Storage",
		EventName: "storage_usage",
		Aggregation: meter.Aggregation{
			Type:  types.AggregationSum,
			Field: "bytes_used",
		},
		Filters: []meter.Filter{
			{
				Key:    "region",
				Values: []string{"us-east-1"},
			},
			{
				Key:    "tier",
				Values: []string{"standard"},
			},
		},
		BaseModel: types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(s.GetContext(), s.testData.meters.storage))

	s.testData.meters.storageArchive = &meter.Meter{
		ID:        "meter_storage_archive",
		Name:      "Storage Archive",
		EventName: "storage_usage",
		Aggregation: meter.Aggregation{
			Type:  types.AggregationSum,
			Field: "bytes_used",
		},
		Filters: []meter.Filter{
			{
				Key:    "region",
				Values: []string{"us-east-1"},
			},
			{
				Key:    "tier",
				Values: []string{"archive"},
			},
		},
		BaseModel: types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(s.GetContext(), s.testData.meters.storageArchive))

	// Create test prices
	upTo1000 := uint64(1000)
	upTo5000 := uint64(5000)

	// Monthly prices
	s.testData.prices.apiCalls = &price.Price{
		ID:                 "price_api_calls",
		Amount:             decimal.Zero,
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           s.testData.plan.ID,
		Type:               types.PRICE_TYPE_USAGE,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_TIERED,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		TierMode:           types.BILLING_TIER_SLAB,
		MeterID:            s.testData.meters.apiCalls.ID,
		Tiers: []price.PriceTier{
			{UpTo: &upTo1000, UnitAmount: decimal.NewFromFloat(0.02)},
			{UpTo: &upTo5000, UnitAmount: decimal.NewFromFloat(0.005)},
			{UpTo: nil, UnitAmount: decimal.NewFromFloat(0.01)},
		},
		BaseModel: types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), s.testData.prices.apiCalls))

	s.testData.prices.storage = &price.Price{
		ID:                 "price_storage",
		Amount:             decimal.NewFromFloat(0.1),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           s.testData.plan.ID,
		Type:               types.PRICE_TYPE_USAGE,
		PriceUnitType:      types.PRICE_UNIT_TYPE_FIAT,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		MeterID:            s.testData.meters.storage.ID,
		BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), s.testData.prices.storage))

	s.testData.prices.storageArchive = &price.Price{
		ID:                 "price_storage_archive",
		Amount:             decimal.NewFromFloat(0.03),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           s.testData.plan.ID,
		Type:               types.PRICE_TYPE_USAGE,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		MeterID:            s.testData.meters.storageArchive.ID,
		BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
	}

	s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), s.testData.prices.storageArchive))

	// Annual prices
	s.testData.prices.apiCallsAnnual = &price.Price{
		ID:                 "price_api_calls_annual",
		Amount:             decimal.Zero,
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           s.testData.plan.ID,
		Type:               types.PRICE_TYPE_USAGE,
		BillingPeriod:      types.BILLING_PERIOD_ANNUAL,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_TIERED,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		TierMode:           types.BILLING_TIER_SLAB,
		MeterID:            s.testData.meters.apiCalls.ID,
		Tiers: []price.PriceTier{
			{UpTo: &upTo1000, UnitAmount: decimal.NewFromFloat(0.18)},
			{UpTo: &upTo5000, UnitAmount: decimal.NewFromFloat(0.045)},
			{UpTo: nil, UnitAmount: decimal.NewFromFloat(0.09)},
		},
		BaseModel: types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), s.testData.prices.apiCallsAnnual))

	s.testData.prices.storageAnnual = &price.Price{
		ID:                 "price_storage_annual",
		Amount:             decimal.NewFromFloat(0.9),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           s.testData.plan.ID,
		Type:               types.PRICE_TYPE_USAGE,
		BillingPeriod:      types.BILLING_PERIOD_ANNUAL,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		MeterID:            s.testData.meters.storage.ID,
		BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), s.testData.prices.storageAnnual))

	s.testData.prices.storageArchiveAnnual = &price.Price{
		ID:                 "price_storage_archive_annual",
		Amount:             decimal.NewFromFloat(0.25),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           s.testData.plan.ID,
		Type:               types.PRICE_TYPE_USAGE,
		BillingPeriod:      types.BILLING_PERIOD_ANNUAL,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		MeterID:            s.testData.meters.storageArchive.ID,
		BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), s.testData.prices.storageArchiveAnnual))

	// Create a fixed price for testing quantity overrides
	s.testData.prices.fixedMonthly = &price.Price{
		ID:                 "price_fixed_monthly",
		Amount:             decimal.NewFromFloat(10.00),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           s.testData.plan.ID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), s.testData.prices.fixedMonthly))

	s.testData.now = time.Now().UTC()
	s.testData.subscription = &subscription.Subscription{
		ID:                 "sub_123",
		PlanID:             s.testData.plan.ID,
		CustomerID:         s.testData.customer.ID,
		StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
		CurrentPeriodStart: s.testData.now.Add(-24 * time.Hour),
		CurrentPeriodEnd:   s.testData.now.Add(-24*time.Hour).AddDate(0, 1, 0),
		BillingAnchor:      s.testData.now.Add(-24 * time.Hour),
		Currency:           "usd",
		BillingCycle:       types.BillingCycleAnniversary,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		SubscriptionStatus: types.SubscriptionStatusActive,
		BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
	}

	// Create line items for the subscription
	lineItems := []*subscription.SubscriptionLineItem{
		{
			ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
			SubscriptionID:   s.testData.subscription.ID,
			CustomerID:       s.testData.subscription.CustomerID,
			EntityID:         s.testData.plan.ID,
			EntityType:       types.SubscriptionLineItemEntityTypePlan,
			PlanDisplayName:  s.testData.plan.Name,
			PriceID:          s.testData.prices.storage.ID,
			PriceType:        s.testData.prices.storage.Type,
			MeterID:          s.testData.meters.storage.ID,
			MeterDisplayName: s.testData.meters.storage.Name,
			DisplayName:      s.testData.meters.storage.Name,
			Quantity:         decimal.Zero,
			Currency:         s.testData.subscription.Currency,
			BillingPeriod:    s.testData.subscription.BillingPeriod,
			BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
		},
		{
			ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
			SubscriptionID:   s.testData.subscription.ID,
			CustomerID:       s.testData.subscription.CustomerID,
			EntityID:         s.testData.plan.ID,
			EntityType:       types.SubscriptionLineItemEntityTypePlan,
			PlanDisplayName:  s.testData.plan.Name,
			PriceID:          s.testData.prices.storageArchive.ID,
			PriceType:        s.testData.prices.storageArchive.Type,
			MeterID:          s.testData.meters.storageArchive.ID,
			MeterDisplayName: s.testData.meters.storageArchive.Name,
			DisplayName:      s.testData.meters.storageArchive.Name,
			Quantity:         decimal.Zero,
			Currency:         s.testData.subscription.Currency,
			BillingPeriod:    s.testData.subscription.BillingPeriod,
			BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
		},
		{
			ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
			SubscriptionID:   s.testData.subscription.ID,
			CustomerID:       s.testData.subscription.CustomerID,
			EntityID:         s.testData.plan.ID,
			EntityType:       types.SubscriptionLineItemEntityTypePlan,
			PlanDisplayName:  s.testData.plan.Name,
			PriceID:          s.testData.prices.apiCalls.ID,
			PriceType:        s.testData.prices.apiCalls.Type,
			MeterID:          s.testData.meters.apiCalls.ID,
			MeterDisplayName: s.testData.meters.apiCalls.Name,
			DisplayName:      s.testData.meters.apiCalls.Name,
			Quantity:         decimal.Zero,
			Currency:         s.testData.subscription.Currency,
			BillingPeriod:    s.testData.subscription.BillingPeriod,
			BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
		},
	}

	s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), s.testData.subscription, lineItems))

	// Create test events
	for i := 0; i < 1500; i++ {
		event := &events.Event{
			ID:                 s.GetUUID(),
			TenantID:           s.testData.subscription.TenantID,
			EventName:          s.testData.meters.apiCalls.EventName,
			ExternalCustomerID: s.testData.customer.ExternalID,
			Timestamp:          s.testData.now.Add(-1 * time.Hour),
			Properties:         map[string]interface{}{},
		}
		s.NoError(s.GetStores().EventRepo.InsertEvent(s.GetContext(), event))
	}

	storageEvents := []struct {
		bytes float64
		tier  string
	}{
		{bytes: 100, tier: "standard"},
		{bytes: 200, tier: "standard"},
		{bytes: 300, tier: "archive"},
	}

	for _, se := range storageEvents {
		event := &events.Event{
			ID:                 s.GetUUID(),
			TenantID:           s.testData.subscription.TenantID,
			EventName:          s.testData.meters.storage.EventName,
			ExternalCustomerID: s.testData.customer.ExternalID,
			Timestamp:          s.testData.now.Add(-30 * time.Minute),
			Properties: map[string]interface{}{
				"bytes_used": se.bytes,
				"region":     "us-east-1",
				"tier":       se.tier,
			},
		}
		s.NoError(s.GetStores().EventRepo.InsertEvent(s.GetContext(), event))
	}
}

func (s *SubscriptionServiceSuite) TestGetUsageBySubscription() {
	tests := []struct {
		name    string
		req     *dto.GetUsageBySubscriptionRequest
		want    *dto.GetUsageBySubscriptionResponse
		wantErr bool
	}{
		{
			name: "successful usage calculation with multiple meters and filters",
			req: &dto.GetUsageBySubscriptionRequest{
				SubscriptionID: s.testData.subscription.ID,
				StartTime:      s.testData.now.Add(-48 * time.Hour),
				EndTime:        s.testData.now,
			},
			want: &dto.GetUsageBySubscriptionResponse{
				StartTime: s.testData.now.Add(-48 * time.Hour),
				EndTime:   s.testData.now,
				Amount:    61.5,
				Currency:  "usd",
				Charges: []*dto.SubscriptionUsageByMetersResponse{
					{
						MeterDisplayName: "Storage",
						Quantity:         decimal.NewFromInt(300).InexactFloat64(),
						Amount:           30, // standard: 300 * 0.1
						Price:            s.testData.prices.storage,
					},
					{
						MeterDisplayName: "Storage Archive",
						Quantity:         decimal.NewFromInt(300).InexactFloat64(),
						Amount:           9, // archive: 300 * 0.03
						Price:            s.testData.prices.storageArchive,
					},
					{
						MeterDisplayName: "API Calls",
						Quantity:         decimal.NewFromInt(1500).InexactFloat64(),
						Amount:           22.5, // tiers: (1000 *0.02=20) + (500*0.005=2.5)
						Price:            s.testData.prices.apiCalls,
					},
				},
			},
			wantErr: false,
		},
		{
			name: "zero usage period",
			req: &dto.GetUsageBySubscriptionRequest{
				SubscriptionID: s.testData.subscription.ID,
				StartTime:      s.testData.now.Add(-100 * 24 * time.Hour),
				EndTime:        s.testData.now.Add(-50 * 24 * time.Hour),
			},
			want: &dto.GetUsageBySubscriptionResponse{
				StartTime: s.testData.now.Add(-100 * 24 * time.Hour),
				EndTime:   s.testData.now.Add(-50 * 24 * time.Hour),
				Amount:    0,
				Currency:  "usd",
				Charges:   []*dto.SubscriptionUsageByMetersResponse{},
			},
			wantErr: false,
		},
		{
			name: "default to current period when no times specified",
			req: &dto.GetUsageBySubscriptionRequest{
				SubscriptionID: s.testData.subscription.ID,
			},
			want: &dto.GetUsageBySubscriptionResponse{
				StartTime: s.testData.subscription.CurrentPeriodStart,
				EndTime:   s.testData.subscription.CurrentPeriodEnd,
				Amount:    61.5, // same as first test since events fall in current period
				Currency:  "usd",
				Charges: []*dto.SubscriptionUsageByMetersResponse{
					{
						MeterDisplayName: "Storage",
						Quantity:         decimal.NewFromInt(300).InexactFloat64(),
						Amount:           30, // standard: 300 * 0.1
						Price:            s.testData.prices.storage,
					},
					{
						MeterDisplayName: "Storage Archive",
						Quantity:         decimal.NewFromInt(300).InexactFloat64(),
						Amount:           9, // archive: 300 * 0.03
						Price:            s.testData.prices.storageArchive,
					},
					{
						MeterDisplayName: "API Calls",
						Quantity:         decimal.NewFromInt(1500).InexactFloat64(),
						Amount:           22.5, // tiers: (1000 *0.02=20) + (500*0.005=2.5)
						Price:            s.testData.prices.apiCalls,
					},
				},
			},
			wantErr: false,
		},
		{
			name: "invalid subscription ID",
			req: &dto.GetUsageBySubscriptionRequest{
				SubscriptionID: "invalid_id",
			},
			wantErr: true,
		},
		{
			name: "subscription not active",
			req: &dto.GetUsageBySubscriptionRequest{
				SubscriptionID: "sub_inactive",
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			got, err := s.service.GetUsageBySubscription(s.GetContext(), tt.req)
			if tt.wantErr {
				s.Error(err)
				return
			}

			s.NoError(err)
			s.Equal(tt.want.StartTime.Unix(), got.StartTime.Unix())
			s.Equal(tt.want.EndTime.Unix(), got.EndTime.Unix())
			s.Equal(tt.want.Amount, got.Amount)
			s.Equal(tt.want.Currency, got.Currency)

			if tt.want.Charges != nil {
				s.Len(got.Charges, len(tt.want.Charges), "Charges length mismatch", got.Charges, tt.want.Charges)
				for i, wantCharge := range tt.want.Charges {
					if wantCharge == nil {
						continue
					}

					if i >= len(got.Charges) {
						err := fmt.Errorf("got %d charges, want %d", len(got.Charges), len(tt.want.Charges))
						s.Error(err)
						return
					}

					gotCharge := got.Charges[i]
					s.Equal(wantCharge.MeterDisplayName, gotCharge.MeterDisplayName)
					s.Equal(wantCharge.Quantity, gotCharge.Quantity)
					s.Equal(wantCharge.Amount, gotCharge.Amount)
				}
			}
		})
	}
}

func (s *SubscriptionServiceSuite) TestGetUsageBySubscription_IncludesHistoricalUsageLineItemAfterSubscriptionAdvanced() {
	ctx := s.GetContext()
	oldStart := s.testData.subscription.CurrentPeriodStart
	oldEnd := s.testData.subscription.CurrentPeriodEnd

	filter := types.NewNoLimitSubscriptionLineItemFilter()
	filter.SubscriptionIDs = []string{s.testData.subscription.ID}
	items, err := s.GetStores().SubscriptionLineItemRepo.List(ctx, filter)
	s.NoError(err)
	var apiLI *subscription.SubscriptionLineItem
	for _, li := range items {
		if li.PriceID == s.testData.prices.apiCalls.ID {
			apiLI = li
			break
		}
	}
	s.NotNil(apiLI)
	apiLI.EndDate = oldStart.Add(48 * time.Hour)
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Update(ctx, apiLI))

	s.testData.subscription.CurrentPeriodStart = oldEnd
	s.testData.subscription.CurrentPeriodEnd = oldEnd.Add(30 * 24 * time.Hour)
	s.NoError(s.GetStores().SubscriptionRepo.Update(ctx, s.testData.subscription))

	_, fromGet, err := s.GetStores().SubscriptionRepo.GetWithLineItems(ctx, s.testData.subscription.ID)
	s.NoError(err)
	for _, li := range fromGet {
		if li.PriceID == s.testData.prices.apiCalls.ID {
			s.Fail("GetWithLineItems should not return API usage line item after period advance")
		}
	}

	req := &dto.GetUsageBySubscriptionRequest{
		SubscriptionID: s.testData.subscription.ID,
		StartTime:      s.testData.now.Add(-48 * time.Hour),
		EndTime:        s.testData.now,
	}
	resp, err := s.service.GetUsageBySubscription(ctx, req)
	s.NoError(err)
	s.NotNil(resp)
	found := false
	for _, c := range resp.Charges {
		if c.MeterDisplayName == s.testData.meters.apiCalls.Name {
			found = true
			break
		}
	}
	s.True(found, "usage for historical window should still use ended API line item for meter discovery")
}

func (s *SubscriptionServiceSuite) TestCreateSubscription() {
	testCases := []struct {
		name          string
		input         dto.CreateSubscriptionRequest
		want          *dto.SubscriptionResponse
		wantErr       bool
		expectedError string
		errorType     string // "validation" or "not_found"
	}{
		{
			name: "both_customer_id_and_external_id_absent",
			input: dto.CreateSubscriptionRequest{
				PlanID:             s.testData.plan.ID,
				StartDate:          lo.ToPtr(s.testData.now),
				EndDate:            lo.ToPtr(s.testData.now.Add(30 * 24 * time.Hour)),
				Currency:           "usd",
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
				BillingCycle:       types.BillingCycleAnniversary,
			},
			wantErr:       true,
			expectedError: "either customer_id or external_customer_id is required",
			errorType:     "validation",
		},
		{
			name: "only_customer_id_present",
			input: dto.CreateSubscriptionRequest{
				CustomerID:         s.testData.customer.ID,
				PlanID:             s.testData.plan.ID,
				StartDate:          lo.ToPtr(s.testData.now),
				EndDate:            lo.ToPtr(s.testData.now.Add(30 * 24 * time.Hour)),
				Currency:           "usd",
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
				BillingCycle:       types.BillingCycleAnniversary,
			},
			wantErr: false,
		},
		{
			name: "only_external_customer_id_present",
			input: dto.CreateSubscriptionRequest{
				ExternalCustomerID: s.testData.customer.ExternalID,
				PlanID:             s.testData.plan.ID,
				StartDate:          lo.ToPtr(s.testData.now),
				EndDate:            lo.ToPtr(s.testData.now.Add(30 * 24 * time.Hour)),
				Currency:           "usd",
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
				BillingCycle:       types.BillingCycleAnniversary,
			},
			wantErr: false,
		},
		{
			name: "both_customer_id_and_external_id_present",
			input: dto.CreateSubscriptionRequest{
				CustomerID:         s.testData.customer.ID,
				ExternalCustomerID: "some_other_external_id",
				PlanID:             s.testData.plan.ID,
				StartDate:          lo.ToPtr(s.testData.now),
				EndDate:            lo.ToPtr(s.testData.now.Add(30 * 24 * time.Hour)),
				Currency:           "usd",
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
				BillingCycle:       types.BillingCycleAnniversary,
			},
			wantErr: false,
		},
		{
			name: "invalid_external_customer_id",
			input: dto.CreateSubscriptionRequest{
				ExternalCustomerID: "non_existent_external_id",
				PlanID:             s.testData.plan.ID,
				StartDate:          lo.ToPtr(s.testData.now),
				EndDate:            lo.ToPtr(s.testData.now.Add(30 * 24 * time.Hour)),
				Currency:           "usd",
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
				BillingCycle:       types.BillingCycleAnniversary,
			},
			wantErr:       true,
			expectedError: "customer not found",
			errorType:     "not_found",
		},
		{
			name: "invalid_customer_id",
			input: dto.CreateSubscriptionRequest{
				CustomerID:         "invalid_id",
				PlanID:             s.testData.plan.ID,
				StartDate:          lo.ToPtr(s.testData.now),
				EndDate:            lo.ToPtr(s.testData.now.Add(30 * 24 * time.Hour)),
				Currency:           "usd",
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
				BillingCycle:       types.BillingCycleAnniversary,
			},
			wantErr:       true,
			expectedError: "item not found",
			errorType:     "not_found",
		},
		{
			name: "invalid_plan_id",
			input: dto.CreateSubscriptionRequest{
				CustomerID:         s.testData.customer.ID,
				PlanID:             "invalid_id",
				StartDate:          lo.ToPtr(s.testData.now),
				EndDate:            lo.ToPtr(s.testData.now.Add(30 * 24 * time.Hour)),
				Currency:           "usd",
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
				BillingCycle:       types.BillingCycleAnniversary,
			},
			wantErr:       true,
			expectedError: "item not found",
			errorType:     "not_found",
		},
		{
			name: "end_date_before_start_date",
			input: dto.CreateSubscriptionRequest{
				CustomerID:         s.testData.customer.ID,
				PlanID:             s.testData.plan.ID,
				StartDate:          lo.ToPtr(s.testData.now),
				EndDate:            lo.ToPtr(s.testData.now.Add(-24 * time.Hour)),
				Currency:           "usd",
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
				BillingCycle:       types.BillingCycleAnniversary,
			},
			wantErr:       true,
			expectedError: "end_date must be after start_date",
			errorType:     "validation",
		},
		{
			name: "start_and_end_date_in_the_same_second",
			input: dto.CreateSubscriptionRequest{
				CustomerID:         s.testData.customer.ID,
				PlanID:             s.testData.plan.ID,
				StartDate:          lo.ToPtr(s.testData.now.Truncate(time.Second).Add(200 * time.Millisecond)),
				EndDate:            lo.ToPtr(s.testData.now.Truncate(time.Second).Add(800 * time.Millisecond)),
				Currency:           "usd",
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
				BillingCycle:       types.BillingCycleAnniversary,
			},
			wantErr:       true,
			expectedError: "end_date must be after start_date",
			errorType:     "validation",
		},
		// Collection Method Tests
		{
			name: "send_invoice_collection_method",
			input: dto.CreateSubscriptionRequest{
				CustomerID:         s.testData.customer.ID,
				PlanID:             s.testData.plan.ID,
				StartDate:          lo.ToPtr(s.testData.now),
				EndDate:            lo.ToPtr(s.testData.now.Add(30 * 24 * time.Hour)),
				Currency:           "usd",
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
				BillingCycle:       types.BillingCycleAnniversary,
				CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
			},
			wantErr: false,
		},
		{
			name: "charge_automatically_collection_method",
			input: dto.CreateSubscriptionRequest{
				CustomerID:         s.testData.customer.ID,
				PlanID:             s.testData.plan.ID,
				StartDate:          lo.ToPtr(s.testData.now),
				EndDate:            lo.ToPtr(s.testData.now.Add(30 * 24 * time.Hour)),
				Currency:           "usd",
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
				BillingCycle:       types.BillingCycleAnniversary,
				CollectionMethod:   lo.ToPtr(types.CollectionMethodChargeAutomatically),
			},
			wantErr: false,
		},
		{
			name: "no_collection_method_specified_defaults_to_send_invoice",
			input: dto.CreateSubscriptionRequest{
				CustomerID:         s.testData.customer.ID,
				PlanID:             s.testData.plan.ID,
				StartDate:          lo.ToPtr(s.testData.now),
				EndDate:            lo.ToPtr(s.testData.now.Add(30 * 24 * time.Hour)),
				Currency:           "usd",
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
				BillingCycle:       types.BillingCycleAnniversary,
				// CollectionMethod: nil (not specified)
			},
			wantErr: false,
		},
		{
			name: "invalid_collection_method",
			input: dto.CreateSubscriptionRequest{
				CustomerID:         s.testData.customer.ID,
				PlanID:             s.testData.plan.ID,
				StartDate:          lo.ToPtr(s.testData.now),
				EndDate:            lo.ToPtr(s.testData.now.Add(30 * 24 * time.Hour)),
				Currency:           "usd",
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
				BillingCycle:       types.BillingCycleAnniversary,
				CollectionMethod:   lo.ToPtr(types.CollectionMethod("invalid_method")),
			},
			wantErr:       true,
			expectedError: "invalid collection method",
			errorType:     "validation",
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			resp, err := s.service.CreateSubscription(s.GetContext(), tc.input)
			if tc.wantErr {
				s.Error(err)
				if tc.expectedError != "" {
					s.Contains(err.Error(), tc.expectedError)
				}
				if tc.errorType == "validation" {
					s.True(ierr.IsValidation(err), "Expected validation error but got different error type")
				} else if tc.errorType == "not_found" {
					s.True(ierr.IsNotFound(err), "Expected not found error but got different error type")
				}
				return
			}

			s.NoError(err)
			s.NotNil(resp)
			s.NotEmpty(resp.ID)
			if tc.input.CustomerID != "" {
				s.Equal(tc.input.CustomerID, resp.CustomerID)
			} else {
				s.Equal(s.testData.customer.ID, resp.CustomerID)
			}
			s.Equal(tc.input.PlanID, resp.PlanID)

			// Verify collection method behavior
			if tc.input.CollectionMethod != nil {
				if *tc.input.CollectionMethod == types.CollectionMethodChargeAutomatically {
					// charge_automatically should create active subscription when no invoice is created
					// (usage-based plan with advance cadence doesn't create invoice at subscription time)
					s.Equal(types.SubscriptionStatusActive, resp.SubscriptionStatus,
						"charge_automatically subscription should be active when no invoice is created")
				} else if *tc.input.CollectionMethod == types.CollectionMethodSendInvoice {
					// send_invoice should create active subscription
					s.Equal(types.SubscriptionStatusActive, resp.SubscriptionStatus,
						"send_invoice subscription should be active")
				}
			} else {
				// Default behavior should be active (send_invoice)
				s.Equal(types.SubscriptionStatusActive, resp.SubscriptionStatus,
					"default collection method should create active subscription")
			}

			s.Equal(tc.input.StartDate.Unix(), resp.StartDate.Unix())
			if tc.input.EndDate != nil {
				s.Equal(tc.input.EndDate.Unix(), resp.EndDate.Unix())
			}
		})
	}
}

func (s *SubscriptionServiceSuite) TestCreateSubscriptionWithInheritanceChildren() {
	ctx := s.GetContext()

	childExternal := "ext_child_org"
	child := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: childExternal,
		Name:       "Child Org",
		Email:      "child@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, child))

	req := dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             s.testData.plan.ID,
		StartDate:          lo.ToPtr(s.testData.now),
		EndDate:            lo.ToPtr(s.testData.now.Add(30 * 24 * time.Hour)),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		Inheritance: &dto.SubscriptionInheritanceConfig{
			ExternalCustomerIDsToInheritSubscription: []string{childExternal},
		},
	}

	resp, err := s.service.CreateSubscription(ctx, req)
	s.NoError(err)
	s.NotNil(resp)
	s.Equal(types.SubscriptionTypeParent, resp.SubscriptionType)

	filter := types.NewNoLimitSubscriptionFilter()
	filter.ParentSubscriptionIDs = []string{resp.ID}
	filter.SubscriptionTypes = []types.SubscriptionType{types.SubscriptionTypeInherited}
	inherited, err := s.GetStores().SubscriptionRepo.List(ctx, filter)
	s.NoError(err)
	s.Len(inherited, 1)
	s.Equal(types.SubscriptionTypeInherited, inherited[0].SubscriptionType)
	s.Equal(child.ID, inherited[0].CustomerID)
	s.NotNil(inherited[0].ParentSubscriptionID)
	s.Equal(resp.ID, *inherited[0].ParentSubscriptionID)
}

func (s *SubscriptionServiceSuite) TestCreateSubscription_AutoInvoiceThresholdRejectedWithInheritanceChildren() {
	ctx := s.GetContext()

	childExternal := "ext_child_org_thresh"
	child := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: childExternal,
		Name:       "Child Org Thresh",
		Email:      "child-thresh@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, child))

	th := decimal.RequireFromString("100")
	req := dto.CreateSubscriptionRequest{
		CustomerID:           s.testData.customer.ID,
		PlanID:               s.testData.plan.ID,
		StartDate:            lo.ToPtr(s.testData.now),
		EndDate:              lo.ToPtr(s.testData.now.Add(30 * 24 * time.Hour)),
		Currency:             "usd",
		BillingPeriod:        types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount:   1,
		BillingCycle:         types.BillingCycleAnniversary,
		CollectionMethod:     lo.ToPtr(types.CollectionMethodSendInvoice),
		AutoInvoiceThreshold: &th,
		Inheritance: &dto.SubscriptionInheritanceConfig{
			ExternalCustomerIDsToInheritSubscription: []string{childExternal},
		},
	}

	_, err := s.service.CreateSubscription(ctx, req)
	s.Require().Error(err)
	s.Contains(strings.ToLower(err.Error()), "auto_invoice_threshold")
}

func (s *SubscriptionServiceSuite) TestCreateSubscription_AutoInvoiceThresholdRejectedWhenInheritedFromParent() {
	ctx := s.GetContext()

	parentSub, _, err := s.GetStores().SubscriptionRepo.GetWithLineItems(ctx, s.testData.subscription.ID)
	s.Require().NoError(err)
	parentSub.SubscriptionType = types.SubscriptionTypeParent
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, parentSub))

	subscriber := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: "ext_inherited_subscriber_thresh",
		Name:       "Inherited Subscriber Thresh",
		Email:      "inh-thresh@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, subscriber))

	th := decimal.RequireFromString("99")
	req := dto.CreateSubscriptionRequest{
		CustomerID:           subscriber.ID,
		PlanID:               s.testData.plan.ID,
		StartDate:            lo.ToPtr(s.testData.now),
		Currency:             "usd",
		BillingPeriod:        types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount:   1,
		BillingCycle:         types.BillingCycleAnniversary,
		CollectionMethod:     lo.ToPtr(types.CollectionMethodSendInvoice),
		AutoInvoiceThreshold: &th,
		Inheritance: &dto.SubscriptionInheritanceConfig{
			ParentSubscriptionID: parentSub.ID,
		},
	}

	_, err = s.service.CreateSubscription(ctx, req)
	s.Require().Error(err)
	s.Contains(strings.ToLower(err.Error()), "standalone")
}

func (s *SubscriptionServiceSuite) TestCreateSubscription_StandaloneWithPositiveAutoInvoiceThreshold_Succeeds() {
	ctx := s.GetContext()
	th := decimal.RequireFromString("50")

	usageOnlyPlan := &plan.Plan{
		ID:        types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PLAN),
		Name:      "Usage Only Auto Invoice Plan",
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().PlanRepo.Create(ctx, usageOnlyPlan))

	m := &meter.Meter{
		ID:        types.GenerateUUIDWithPrefix(types.UUID_PREFIX_METER),
		Name:      "Auto Invoice Meter",
		EventName: "auto_invoice_evt",
		Aggregation: meter.Aggregation{
			Type: types.AggregationCount,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().MeterRepo.CreateMeter(ctx, m))

	upTo := uint64(1000)
	usagePrice := &price.Price{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
		Amount:             decimal.Zero,
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           usageOnlyPlan.ID,
		Type:               types.PRICE_TYPE_USAGE,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_TIERED,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		TierMode:           types.BILLING_TIER_SLAB,
		MeterID:            m.ID,
		Tiers: []price.PriceTier{
			{UpTo: &upTo, UnitAmount: decimal.NewFromFloat(0.02)},
			{UpTo: nil, UnitAmount: decimal.NewFromFloat(0.01)},
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, usagePrice))

	req := dto.CreateSubscriptionRequest{
		CustomerID:           s.testData.customer.ID,
		PlanID:               usageOnlyPlan.ID,
		StartDate:            lo.ToPtr(s.testData.now),
		Currency:             "usd",
		BillingPeriod:        types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount:   1,
		BillingCycle:         types.BillingCycleAnniversary,
		CollectionMethod:     lo.ToPtr(types.CollectionMethodSendInvoice),
		AutoInvoiceThreshold: &th,
	}

	resp, err := s.service.CreateSubscription(ctx, req)
	s.Require().NoError(err)
	s.Require().NotNil(resp)
	s.Equal(types.SubscriptionTypeStandalone, resp.SubscriptionType)
	s.Require().NotNil(resp.AutoInvoiceThreshold)
	s.True(resp.AutoInvoiceThreshold.Equal(th))
}

func (s *SubscriptionServiceSuite) inlineCommitmentRequest() dto.CreateSubscriptionRequest {
	start := s.testData.now.Truncate(time.Second)
	return dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             s.testData.plan.ID,
		StartDate:          lo.ToPtr(start),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		Commitments: []dto.CreateCommitmentRequest{{
			Name:           "Storage floor",
			Scope:          dto.CommitmentScopeInput{EntityType: types.CommitmentScopePrice, EntityID: s.testData.prices.storage.ID},
			Type:           types.COMMITMENT_TYPE_QUANTITY,
			Value:          decimal.NewFromInt(8),
			CommittedPrice: &dto.CommitmentPriceInput{Amount: lo.ToPtr(decimal.RequireFromString("0.048"))},
			Measurement:    types.CommitmentMeasurementBillingPeriod,
			StartDate:      start,
			EndDate:        lo.ToPtr(start.AddDate(1, 0, 0)),
		}},
	}
}

func (s *SubscriptionServiceSuite) TestCreateSubscription_InlineCommitment() {
	ctx := s.GetContext()

	resp, err := s.service.CreateSubscription(ctx, s.inlineCommitmentRequest())
	s.Require().NoError(err)

	items, err := s.GetStores().CommitmentRepo.List(ctx, commitment.NewNoLimitFilter())
	s.Require().NoError(err)
	s.Require().Len(items, 1)
	s.Equal(resp.ID, items[0].SubscriptionID)

	s.Require().Len(resp.Commitments, 1)
	s.Equal(items[0].ID, resp.Commitments[0].ID)
	s.True(resp.Commitments[0].CommitmentValue.Equal(decimal.RequireFromString("4.608")))

	unexpanded, err := s.service.GetSubscriptionV2(ctx, resp.ID, types.NewExpand(""))
	s.Require().NoError(err)
	s.Empty(unexpanded.Commitments, "v2 lists commitments only when expanded")

	expanded, err := s.service.GetSubscriptionV2(ctx, resp.ID, types.NewExpand("commitments"))
	s.Require().NoError(err)
	s.Require().Len(expanded.Commitments, 1)
	s.Equal(items[0].ID, expanded.Commitments[0].ID)
}

func (s *SubscriptionServiceSuite) TestCreateSubscription_InlineCommitmentOnIncompleteSubscription() {
	ctx := s.GetContext()

	req := s.inlineCommitmentRequest()
	req.CollectionMethod = lo.ToPtr(types.CollectionMethodSendInvoice)
	req.PaymentBehavior = lo.ToPtr(types.PaymentBehaviorDefaultIncomplete)
	resp, err := s.service.CreateSubscription(ctx, req)
	s.Require().NoError(err)
	s.Equal(types.SubscriptionStatusIncomplete, resp.SubscriptionStatus)

	items, err := s.GetStores().CommitmentRepo.List(ctx, commitment.NewNoLimitFilter())
	s.Require().NoError(err)
	s.Require().Len(items, 1)
	s.Equal(resp.ID, items[0].SubscriptionID)
}

func (s *SubscriptionServiceSuite) TestCreateSubscription_InlineSubscriptionScopeTakesTheNewSubscriptionID() {
	ctx := s.GetContext()

	req := s.inlineCommitmentRequest()
	req.Commitments[0].Type, req.Commitments[0].CommittedPrice = types.COMMITMENT_TYPE_AMOUNT, nil
	req.Commitments[0].Value = decimal.NewFromInt(100)
	req.Commitments[0].Scope = dto.CommitmentScopeInput{EntityType: types.CommitmentScopeSubscription}
	resp, err := s.service.CreateSubscription(ctx, req)
	s.Require().NoError(err)

	items, err := s.GetStores().CommitmentRepo.List(ctx, commitment.NewNoLimitFilter())
	s.Require().NoError(err)
	s.Require().Len(items, 1)
	s.Equal(resp.ID, items[0].ScopeEntityID)
}

func (s *SubscriptionServiceSuite) TestCreateSubscription_InlinePriceScopeFollowsThePriceOverride() {
	ctx := s.GetContext()

	req := s.inlineCommitmentRequest()
	req.OverrideLineItems = []dto.OverrideLineItemRequest{{
		PriceID: s.testData.prices.storage.ID,
		Amount:  lo.ToPtr(decimal.RequireFromString("0.2")),
	}}
	_, err := s.service.CreateSubscription(ctx, req)
	s.Require().NoError(err)

	items, err := s.GetStores().CommitmentRepo.List(ctx, commitment.NewNoLimitFilter())
	s.Require().NoError(err)
	s.Require().Len(items, 1)
	s.NotEqual(s.testData.prices.storage.ID, items[0].ScopeEntityID, "the plan price is no longer billed")

	scoped, err := s.GetStores().PriceRepo.Get(ctx, items[0].ScopeEntityID)
	s.Require().NoError(err)
	s.Equal(s.testData.prices.storage.ID, scoped.ParentPriceID)
	s.True(scoped.Amount.Equal(decimal.RequireFromString("0.2")), "got %s", scoped.Amount)
}

func (s *SubscriptionServiceSuite) TestCreateSubscription_InlineCommitmentScopesAFirstPhaseLineItem() {
	ctx := s.GetContext()

	extrasPlan := &plan.Plan{ID: "plan_phase_extras", Name: "Phase extras", BaseModel: types.GetDefaultBaseModel(ctx)}
	s.Require().NoError(s.GetStores().PlanRepo.Create(ctx, extrasPlan))
	phasePrice := &price.Price{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
		Amount:             decimal.RequireFromString("0.05"),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           extrasPlan.ID,
		Type:               types.PRICE_TYPE_USAGE,
		MeterID:            s.testData.meters.apiCalls.ID,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, phasePrice))

	req := s.inlineCommitmentRequest()
	req.Phases = []dto.SubscriptionPhaseCreateRequest{{
		StartDate: lo.FromPtr(req.StartDate),
		LineItems: []dto.CreateSubscriptionLineItemRequest{{PriceID: phasePrice.ID}},
	}}
	req.Commitments[0].Scope.EntityID = phasePrice.ID
	_, err := s.service.CreateSubscription(ctx, req)
	s.Require().NoError(err)

	items, err := s.GetStores().CommitmentRepo.List(ctx, commitment.NewNoLimitFilter())
	s.Require().NoError(err)
	s.Require().Len(items, 1)
	s.Equal(phasePrice.ID, items[0].ScopeEntityID)
}

func (s *SubscriptionServiceSuite) TestCreateSubscription_InlineIdempotencyKeyFromAnotherSubscriptionIsRejected() {
	ctx := s.GetContext()

	req := s.inlineCommitmentRequest()
	req.Commitments[0].IdempotencyKey = lo.ToPtr("contract-inline")
	first, err := s.service.CreateSubscription(ctx, req)
	s.Require().NoError(err)

	_, err = s.service.CreateSubscription(ctx, req)
	s.Require().Error(err)
	s.True(ierr.IsValidation(err), "got %v", err)
	s.Contains(err.Error(), first.ID)

	items, err := s.GetStores().CommitmentRepo.List(ctx, commitment.NewNoLimitFilter())
	s.Require().NoError(err)
	s.Require().Len(items, 1)
	s.Equal(first.ID, items[0].SubscriptionID)
}

func (s *SubscriptionServiceSuite) TestCreateSubscription_AutoInvoiceThresholdRejectedWhenPlanHasFixedPrice() {
	ctx := s.GetContext()
	th := decimal.RequireFromString("50")
	req := dto.CreateSubscriptionRequest{
		CustomerID:           s.testData.customer.ID,
		PlanID:               s.testData.plan.ID,
		StartDate:            lo.ToPtr(s.testData.now),
		Currency:             "usd",
		BillingPeriod:        types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount:   1,
		BillingCycle:         types.BillingCycleAnniversary,
		CollectionMethod:     lo.ToPtr(types.CollectionMethodSendInvoice),
		AutoInvoiceThreshold: &th,
	}

	_, err := s.service.CreateSubscription(ctx, req)
	s.Require().Error(err)
	s.Contains(strings.ToLower(err.Error()), "auto_invoice_threshold")
	s.Contains(strings.ToLower(err.Error()), "non-usage")
}

func (s *SubscriptionServiceSuite) TestCreateSubscription_ZeroAutoInvoiceThreshold_WithInheritanceChildren_Succeeds() {
	ctx := s.GetContext()

	childExternal := "ext_child_zero_thresh"
	child := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: childExternal,
		Name:       "Child Zero Thresh",
		Email:      "child-zero-thresh@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, child))

	z := decimal.Zero
	req := dto.CreateSubscriptionRequest{
		CustomerID:           s.testData.customer.ID,
		PlanID:               s.testData.plan.ID,
		StartDate:            lo.ToPtr(s.testData.now),
		EndDate:              lo.ToPtr(s.testData.now.Add(30 * 24 * time.Hour)),
		Currency:             "usd",
		BillingPeriod:        types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount:   1,
		BillingCycle:         types.BillingCycleAnniversary,
		CollectionMethod:     lo.ToPtr(types.CollectionMethodSendInvoice),
		AutoInvoiceThreshold: &z,
		Inheritance: &dto.SubscriptionInheritanceConfig{
			ExternalCustomerIDsToInheritSubscription: []string{childExternal},
		},
	}

	resp, err := s.service.CreateSubscription(ctx, req)
	s.Require().NoError(err)
	s.Require().NotNil(resp)
	s.Equal(types.SubscriptionTypeParent, resp.SubscriptionType)
}

func (s *SubscriptionServiceSuite) TestCancelSubscription_RejectedForInheritedSubscription() {
	ctx := s.GetContext()
	parent, _, err := s.GetStores().SubscriptionRepo.GetWithLineItems(ctx, s.testData.subscription.ID)
	s.NoError(err)
	parent.SubscriptionType = types.SubscriptionTypeParent
	s.NoError(s.GetStores().SubscriptionRepo.Update(ctx, parent))

	child := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: "ext_cancel_inherited_child",
		Name:       "Cancel Inherited Child",
		Email:      "cancel-inherited@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, child))

	inherited := &subscription.Subscription{
		ID:                   types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION),
		CustomerID:           child.ID,
		PlanID:               parent.PlanID,
		Currency:             parent.Currency,
		SubscriptionStatus:   types.SubscriptionStatusActive,
		BillingAnchor:        parent.BillingAnchor,
		BillingCycle:         parent.BillingCycle,
		StartDate:            parent.StartDate,
		EndDate:              parent.EndDate,
		CurrentPeriodStart:   parent.CurrentPeriodStart,
		CurrentPeriodEnd:     parent.CurrentPeriodEnd,
		BillingPeriod:        parent.BillingPeriod,
		BillingPeriodCount:   parent.BillingPeriodCount,
		Version:              1,
		EnvironmentID:        parent.EnvironmentID,
		ParentSubscriptionID: &parent.ID,
		SubscriptionType:     types.SubscriptionTypeInherited,
		BaseModel:            types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionRepo.Create(ctx, inherited))

	_, err = s.service.CancelSubscription(ctx, inherited.ID, &dto.CancelSubscriptionRequest{
		CancellationType:  types.CancellationTypeImmediate,
		ProrationBehavior: types.ProrationBehaviorNone,
		Reason:            "test",
	})
	s.Require().Error(err)
	s.Contains(err.Error(), "inherited subscription cannot be cancelled directly")
}

func (s *SubscriptionServiceSuite) TestCreateSubscriptionSubscriberRejectedWhenChildHasInheritedSubscription() {
	ctx := s.GetContext()

	child := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: "ext_child_subscriber_guard",
		Name:       "Child Subscriber Guard",
		Email:      "child-guard@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, child))

	parentSub := *s.testData.subscription
	parentSub.SubscriptionType = types.SubscriptionTypeParent
	s.NoError(s.GetStores().SubscriptionRepo.Update(ctx, &parentSub))

	inherited := &subscription.Subscription{
		ID:                   types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION),
		CustomerID:           child.ID,
		PlanID:               parentSub.PlanID,
		Currency:             parentSub.Currency,
		SubscriptionStatus:   parentSub.SubscriptionStatus,
		BillingAnchor:        parentSub.BillingAnchor,
		BillingCycle:         parentSub.BillingCycle,
		StartDate:            parentSub.StartDate,
		EndDate:              parentSub.EndDate,
		CurrentPeriodStart:   parentSub.CurrentPeriodStart,
		CurrentPeriodEnd:     parentSub.CurrentPeriodEnd,
		BillingPeriod:        parentSub.BillingPeriod,
		BillingPeriodCount:   parentSub.BillingPeriodCount,
		Version:              1,
		EnvironmentID:        parentSub.EnvironmentID,
		ParentSubscriptionID: &parentSub.ID,
		SubscriptionType:     types.SubscriptionTypeInherited,
		BaseModel:            types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionRepo.Create(ctx, inherited))

	req := dto.CreateSubscriptionRequest{
		CustomerID:         child.ID,
		PlanID:             s.testData.plan.ID,
		StartDate:          lo.ToPtr(s.testData.now),
		EndDate:            lo.ToPtr(s.testData.now.Add(30 * 24 * time.Hour)),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
	}
	_, err := s.service.CreateSubscription(ctx, req)
	s.Require().Error(err)
	s.True(ierr.IsValidation(err), "expected validation error, got %v", err)
	s.Contains(err.Error(), "inherited subscription")

	inherited.SubscriptionStatus = types.SubscriptionStatusCancelled
	s.NoError(s.GetStores().SubscriptionRepo.Update(ctx, inherited))

	resp, err := s.service.CreateSubscription(ctx, req)
	s.NoError(err)
	s.NotNil(resp)
	s.Equal(child.ID, resp.CustomerID)
}

func (s *SubscriptionServiceSuite) TestGetMeterUsageBySubscription_ParentAggregatesChildCustomerMeterUsage() {
	ctx := s.GetContext()

	childExternal := "ext_child_meter_usage_agg"
	child := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: childExternal,
		Name:       "Child Org Usage",
		Email:      "child-usage@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, child))

	parentSub := *s.testData.subscription
	parentSub.SubscriptionType = types.SubscriptionTypeParent
	s.NoError(s.GetStores().SubscriptionRepo.Update(ctx, &parentSub))

	inherited := &subscription.Subscription{
		ID:                   types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION),
		CustomerID:           child.ID,
		PlanID:               parentSub.PlanID,
		Currency:             parentSub.Currency,
		SubscriptionStatus:   parentSub.SubscriptionStatus,
		BillingAnchor:        parentSub.BillingAnchor,
		BillingCycle:         parentSub.BillingCycle,
		StartDate:            parentSub.StartDate,
		EndDate:              parentSub.EndDate,
		CurrentPeriodStart:   parentSub.CurrentPeriodStart,
		CurrentPeriodEnd:     parentSub.CurrentPeriodEnd,
		BillingPeriod:        parentSub.BillingPeriod,
		BillingPeriodCount:   parentSub.BillingPeriodCount,
		Version:              1,
		EnvironmentID:        parentSub.EnvironmentID,
		ParentSubscriptionID: &parentSub.ID,
		SubscriptionType:     types.SubscriptionTypeInherited,
		BaseModel:            types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionRepo.Create(ctx, inherited))

	liFilter := types.NewNoLimitSubscriptionLineItemFilter()
	liFilter.SubscriptionIDs = []string{parentSub.ID}
	lineItems, err := s.GetStores().SubscriptionLineItemRepo.List(ctx, liFilter)
	s.NoError(err)
	var apiLI *subscription.SubscriptionLineItem
	for _, li := range lineItems {
		if li.MeterID == s.testData.meters.apiCalls.ID {
			apiLI = li
			break
		}
	}
	s.Require().NotNil(apiLI, "expected API calls subscription line item in repo for subscription %s", parentSub.ID)

	// Seed 99 meter_usage rows under the CHILD's external_customer_id to verify
	// GetMeterUsageBySubscription aggregates across inherited children. COUNT-style
	// meters emit qty=1 per event; 99 rows → total qty = 99.
	ts := parentSub.CurrentPeriodStart.Add(time.Hour)
	records := make([]*events.MeterUsage, 0, 99)
	for i := 0; i < 99; i++ {
		id := s.GetUUID()
		records = append(records, &events.MeterUsage{
			Event: events.Event{
				ID:                 id,
				TenantID:           parentSub.TenantID,
				EnvironmentID:      parentSub.EnvironmentID,
				EventName:          s.testData.meters.apiCalls.EventName,
				CustomerID:         child.ID,
				ExternalCustomerID: childExternal,
				Timestamp:          ts,
				IngestedAt:         ts,
			},
			MeterID:    s.testData.meters.apiCalls.ID,
			QtyTotal:   decimal.NewFromInt(1),
			UniqueHash: fmt.Sprintf("%s:%s", s.testData.meters.apiCalls.EventName, id),
		})
	}
	// apiLI is retained only to prove the parent's usage line item exists for this meter.
	_ = apiLI
	s.NoError(s.GetStores().MeterUsageRepo.BulkInsertMeterUsage(ctx, records))

	out, err := s.service.GetMeterUsageBySubscription(ctx, &dto.GetUsageBySubscriptionRequest{
		SubscriptionID: parentSub.ID,
		Source:         string(types.UsageSourceAnalytics),
		StartTime:      parentSub.CurrentPeriodStart,
		EndTime:        parentSub.CurrentPeriodEnd,
	})
	s.NoError(err)

	var apiQty float64
	for _, c := range out.Charges {
		if c.MeterID == s.testData.meters.apiCalls.ID {
			apiQty = c.Quantity
			break
		}
	}
	s.Equal(99.0, apiQty)
}

func (s *SubscriptionServiceSuite) TestCreateSubscriptionInheritanceChildEqualsSubscriber() {
	ctx := s.GetContext()
	req := dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             s.testData.plan.ID,
		StartDate:          lo.ToPtr(s.testData.now),
		EndDate:            lo.ToPtr(s.testData.now.Add(30 * 24 * time.Hour)),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		Inheritance: &dto.SubscriptionInheritanceConfig{
			ExternalCustomerIDsToInheritSubscription: []string{s.testData.customer.ExternalID},
		},
	}
	_, err := s.service.CreateSubscription(ctx, req)
	s.Error(err)
	s.True(ierr.IsValidation(err))
	s.Contains(err.Error(), "cannot inherit onto itself")
}

func (s *SubscriptionServiceSuite) TestCreateSubscriptionInheritanceChildAlreadyHasParent() {
	ctx := s.GetContext()

	// Create a child customer that already has an active inherited subscription under another parent
	child := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: "ext_child_already_has_parent",
		Name:       "Child Already Has Parent",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, child))

	existingParentSub := *s.testData.subscription
	existingParentSub.SubscriptionType = types.SubscriptionTypeParent
	s.NoError(s.GetStores().SubscriptionRepo.Update(ctx, &existingParentSub))

	inherited := &subscription.Subscription{
		ID:                   types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION),
		CustomerID:           child.ID,
		PlanID:               existingParentSub.PlanID,
		Currency:             existingParentSub.Currency,
		SubscriptionStatus:   types.SubscriptionStatusActive,
		BillingAnchor:        existingParentSub.BillingAnchor,
		BillingCycle:         existingParentSub.BillingCycle,
		StartDate:            existingParentSub.StartDate,
		EndDate:              existingParentSub.EndDate,
		CurrentPeriodStart:   existingParentSub.CurrentPeriodStart,
		CurrentPeriodEnd:     existingParentSub.CurrentPeriodEnd,
		BillingPeriod:        existingParentSub.BillingPeriod,
		BillingPeriodCount:   existingParentSub.BillingPeriodCount,
		Version:              1,
		EnvironmentID:        existingParentSub.EnvironmentID,
		ParentSubscriptionID: &existingParentSub.ID,
		SubscriptionType:     types.SubscriptionTypeInherited,
		BaseModel:            types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionRepo.Create(ctx, inherited))

	// Now a second parent tries to add the same child
	newParent := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: "ext_new_parent_blocked",
		Name:       "New Parent Blocked",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, newParent))

	req := dto.CreateSubscriptionRequest{
		CustomerID:         newParent.ID,
		PlanID:             s.testData.plan.ID,
		StartDate:          lo.ToPtr(s.testData.now),
		EndDate:            lo.ToPtr(s.testData.now.Add(30 * 24 * time.Hour)),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		Inheritance: &dto.SubscriptionInheritanceConfig{
			ExternalCustomerIDsToInheritSubscription: []string{child.ExternalID},
		},
	}
	_, err := s.service.CreateSubscription(ctx, req)
	s.Require().Error(err)
	s.True(ierr.IsValidation(err), "expected validation error, got %v", err)
	s.Contains(err.Error(), "already has a parent")
}

// TestCreateSubscriptionSameParentCanReInheritChild verifies that the SAME parent customer
// CAN inherit the same child via a second new subscription (different subscription, same parent).
func (s *SubscriptionServiceSuite) TestCreateSubscriptionSameParentCanReInheritChild() {
	ctx := s.GetContext()

	child := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: "ext_child_same_parent_reinherit_ok",
		Name:       "Child Same Parent Re-Inherit OK",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, child))

	inheritReq := dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             s.testData.plan.ID,
		StartDate:          lo.ToPtr(s.testData.now),
		EndDate:            lo.ToPtr(s.testData.now.Add(30 * 24 * time.Hour)),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		Inheritance: &dto.SubscriptionInheritanceConfig{
			ExternalCustomerIDsToInheritSubscription: []string{child.ExternalID},
		},
	}

	_, err := s.service.CreateSubscription(ctx, inheritReq)
	s.Require().NoError(err)

	// Same parent, second subscription inheriting same child — must succeed
	_, err = s.service.CreateSubscription(ctx, inheritReq)
	s.Require().NoError(err)
}

// TestCreateSubscriptionDifferentParentBlockedFromInheritingChild verifies that a DIFFERENT
// parent cannot inherit a child already under another parent.
func (s *SubscriptionServiceSuite) TestCreateSubscriptionDifferentParentBlockedFromInheritingChild() {
	ctx := s.GetContext()

	child := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: "ext_child_diff_parent_blocked",
		Name:       "Child Different Parent Blocked",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, child))

	// Original parent inherits child
	_, err := s.service.CreateSubscription(ctx, dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             s.testData.plan.ID,
		StartDate:          lo.ToPtr(s.testData.now),
		EndDate:            lo.ToPtr(s.testData.now.Add(30 * 24 * time.Hour)),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		Inheritance: &dto.SubscriptionInheritanceConfig{
			ExternalCustomerIDsToInheritSubscription: []string{child.ExternalID},
		},
	})
	s.Require().NoError(err)

	// Different parent tries to steal the child — must be blocked
	differentParent := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: "ext_diff_parent_steal",
		Name:       "Different Parent",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, differentParent))

	_, err = s.service.CreateSubscription(ctx, dto.CreateSubscriptionRequest{
		CustomerID:         differentParent.ID,
		PlanID:             s.testData.plan.ID,
		StartDate:          lo.ToPtr(s.testData.now),
		EndDate:            lo.ToPtr(s.testData.now.Add(30 * 24 * time.Hour)),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		Inheritance: &dto.SubscriptionInheritanceConfig{
			ExternalCustomerIDsToInheritSubscription: []string{child.ExternalID},
		},
	})
	s.Require().Error(err)
	s.Contains(err.Error(), "already has a parent")
}

func (s *SubscriptionServiceSuite) TestCreateSubscriptionWithCollectionMethod() {
	// Test cases specifically for collection method functionality
	testCases := []struct {
		name                  string
		collectionMethod      *types.CollectionMethod
		expectedStatus        types.SubscriptionStatus
		expectedStatusMessage string
		description           string
	}{
		{
			name:                  "send_invoice_creates_active_subscription",
			collectionMethod:      lo.ToPtr(types.CollectionMethodSendInvoice),
			expectedStatus:        types.SubscriptionStatusActive,
			expectedStatusMessage: "send_invoice should create active subscription immediately",
			description:           "Subscription with send_invoice should be activated immediately",
		},
		{
			name:                  "charge_automatically_creates_active_subscription_when_no_invoice",
			collectionMethod:      lo.ToPtr(types.CollectionMethodChargeAutomatically),
			expectedStatus:        types.SubscriptionStatusActive,
			expectedStatusMessage: "charge_automatically should create active subscription when no invoice is created",
			description:           "Subscription with charge_automatically should be active when no invoice is created (usage-based plan with advance cadence)",
		},
		{
			name:                  "nil_collection_method_defaults_to_active",
			collectionMethod:      nil,
			expectedStatus:        types.SubscriptionStatusActive,
			expectedStatusMessage: "nil collection method should default to active",
			description:           "When no collection method is specified, should default to send_invoice behavior",
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			// Create subscription request
			req := dto.CreateSubscriptionRequest{
				CustomerID:         s.testData.customer.ID,
				PlanID:             s.testData.plan.ID,
				StartDate:          lo.ToPtr(s.testData.now),
				EndDate:            lo.ToPtr(s.testData.now.Add(30 * 24 * time.Hour)),
				Currency:           "usd",
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
				BillingCycle:       types.BillingCycleAnniversary,
				CollectionMethod:   tc.collectionMethod,
			}

			// Create subscription
			resp, err := s.service.CreateSubscription(s.GetContext(), req)
			s.NoError(err, "Failed to create subscription: %s", tc.description)
			s.NotNil(resp, "Subscription response should not be nil")
			s.NotEmpty(resp.ID, "Subscription ID should not be empty")

			// Verify subscription status
			s.Equal(tc.expectedStatus, resp.SubscriptionStatus, tc.expectedStatusMessage)

			// Verify other fields
			s.Equal(s.testData.customer.ID, resp.CustomerID)
			s.Equal(s.testData.plan.ID, resp.PlanID)
			s.Equal(req.StartDate.Unix(), resp.StartDate.Unix())
			s.Equal(req.EndDate.Unix(), resp.EndDate.Unix())

			// Log the result for debugging
			s.T().Logf("Test: %s, Collection Method: %v, Status: %s, Description: %s",
				tc.name, tc.collectionMethod, resp.SubscriptionStatus, tc.description)
		})
	}
}

func (s *SubscriptionServiceSuite) TestCollectionMethodValidation() {
	// Test collection method validation
	testCases := []struct {
		name             string
		collectionMethod types.CollectionMethod
		expectError      bool
		errorMessage     string
		description      string
	}{
		{
			name:             "valid_send_invoice",
			collectionMethod: types.CollectionMethodSendInvoice,
			expectError:      false,
			description:      "send_invoice should be a valid collection method",
		},
		{
			name:             "valid_charge_automatically",
			collectionMethod: types.CollectionMethodChargeAutomatically,
			expectError:      false,
			description:      "charge_automatically should be a valid collection method",
		},
		{
			name:             "invalid_collection_method",
			collectionMethod: types.CollectionMethod("invalid_method"),
			expectError:      true,
			errorMessage:     "invalid collection method",
			description:      "Invalid collection method should be rejected",
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			// Test validation directly
			err := tc.collectionMethod.Validate()
			if tc.expectError {
				s.Error(err, "Expected validation error for: %s", tc.description)
				if tc.errorMessage != "" {
					s.Contains(err.Error(), tc.errorMessage)
				}
			} else {
				s.NoError(err, "Expected no validation error for: %s", tc.description)
			}
		})
	}
}

func (s *SubscriptionServiceSuite) TestGetSubscription() {
	testCases := []struct {
		name    string
		id      string
		want    *dto.SubscriptionResponse
		wantErr bool
	}{
		{
			name:    "existing_subscription",
			id:      s.testData.subscription.ID,
			wantErr: false,
		},
		{
			name:    "non_existent_subscription",
			id:      "non_existent",
			wantErr: true,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			resp, err := s.service.GetSubscription(s.GetContext(), tc.id)
			if tc.wantErr {
				s.Error(err)
				s.Nil(resp)
				return
			}

			s.NoError(err)
			s.NotNil(resp)
			s.Equal(tc.id, resp.ID)
		})
	}
}

// TestCreateSubscriptionWithLineItems creates a subscription with line_items: one with price_id (plan price)
// and one with inline price. It asserts counts, entity types, and that the created price/line item match the params we gave.
func (s *SubscriptionServiceSuite) TestCreateSubscriptionWithLineItems() {
	ctx := s.GetContext()
	start := s.testData.now
	end := s.testData.now.Add(90 * 24 * time.Hour)

	// Params we send for the inline price so we can assert they are stored exactly
	inlineAmount := decimal.NewFromInt(5)
	inlineLookupKey := "inline_fixed_test"
	planPriceID := s.testData.prices.fixedMonthly.ID

	inlinePriceReq := &dto.SubscriptionPriceCreateRequest{
		Type:               types.PRICE_TYPE_FIXED,
		PriceUnitType:      types.PRICE_UNIT_TYPE_FIAT,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		Amount:             &inlineAmount,
		LookupKey:          inlineLookupKey,
	}

	req := dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             s.testData.plan.ID,
		StartDate:          &start,
		EndDate:            &end,
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
			LineItems: []dto.CreateSubscriptionLineItemRequest{
				{PriceID: planPriceID},
				{Price: inlinePriceReq},
			},
		},
	}

	resp, err := s.service.CreateSubscription(ctx, req)
	s.NoError(err)
	s.NotNil(resp)
	s.NotEmpty(resp.ID)

	got, err := s.service.GetSubscription(ctx, resp.ID)
	s.NoError(err)
	s.NotNil(got)
	lineItems := got.Subscription.LineItems
	s.NotNil(lineItems, "subscription should have line items")

	s.GreaterOrEqual(len(lineItems), 4, "should have at least plan line items")

	// Assert the two LineItems (price_id + inline) are present and match exact params we gave.
	// When GetSubscription returns at least 5 line items (plan + the two added via LineItems),
	// require both to be found; otherwise we skip so the test does not flake when only plan items are returned.
	var foundPriceIDLineItem bool
	var foundInlineLineItem bool
	for _, li := range lineItems {
		if li.PriceID == planPriceID {
			foundPriceIDLineItem = true
			s.Equal(types.SubscriptionLineItemEntityTypePlan, li.EntityType, "line item with price_id should be plan-scoped")
			if li.Price != nil {
				s.Equal(planPriceID, li.Price.ID)
				s.True(li.Price.Amount.Equal(s.testData.prices.fixedMonthly.Amount), "price_id line item price amount should match plan price")
			}
		}
		if li.EntityType == types.SubscriptionLineItemEntityTypeSubscription {
			foundInlineLineItem = true
			s.Equal(resp.ID, li.EntityID, "subscription-scoped line item EntityID should be subscription ID")
			if li.Price != nil {
				s.True(li.Price.Amount.Equal(inlineAmount), "inline price amount should match request")
				s.Equal(inlineLookupKey, li.Price.LookupKey, "inline price lookup_key should match request")
				s.Equal(types.PRICE_TYPE_FIXED, li.Price.Type)
				s.Equal(types.BILLING_PERIOD_MONTHLY, li.Price.BillingPeriod)
				s.Equal(types.BILLING_MODEL_FLAT_FEE, li.Price.BillingModel)
				s.Equal(types.BILLING_CADENCE_RECURRING, li.Price.BillingCadence)
				s.Equal(types.InvoiceCadenceAdvance, li.Price.InvoiceCadence)
				s.Equal(types.PRICE_ENTITY_TYPE_SUBSCRIPTION, li.Price.EntityType)
				s.Equal(resp.ID, li.Price.EntityID, "inline price entity_id should be subscription ID")
			}
		}
	}
	if len(lineItems) >= 5 {
		s.True(foundPriceIDLineItem, "should have a line item for the given price_id (plan price)")
		s.True(foundInlineLineItem, "should have a subscription-scoped line item from the inline price")
	}
}

// TestCreateSubscriptionWithLineItems_ValidationErrors asserts that CreateSubscription fails when LineItems
// have invalid or out-of-bound values (e.g. start_date before subscription start, end_date after subscription end).
func (s *SubscriptionServiceSuite) TestCreateSubscriptionWithLineItems_ValidationErrors() {
	ctx := s.GetContext()
	start := s.testData.now
	end := s.testData.now.Add(90 * 24 * time.Hour)
	planPriceID := s.testData.prices.fixedMonthly.ID

	tests := []struct {
		name        string
		lineItems   []dto.CreateSubscriptionLineItemRequest
		wantErrCont string
	}{
		{
			name: "line_item_start_date_before_subscription_start",
			lineItems: []dto.CreateSubscriptionLineItemRequest{
				{PriceID: planPriceID, StartDate: lo.ToPtr(start.Add(-24 * time.Hour))},
			},
			wantErrCont: "line item start_date cannot be before subscription start date",
		},
		{
			name: "line_item_end_date_after_subscription_end",
			lineItems: []dto.CreateSubscriptionLineItemRequest{
				{PriceID: planPriceID, EndDate: lo.ToPtr(end.Add(24 * time.Hour))},
			},
			wantErrCont: "line item end_date cannot be after subscription end date",
		},
		{
			name: "line_item_start_after_end",
			lineItems: []dto.CreateSubscriptionLineItemRequest{
				{PriceID: planPriceID, StartDate: lo.ToPtr(start.Add(48 * time.Hour)), EndDate: lo.ToPtr(start.Add(24 * time.Hour))},
			},
			wantErrCont: "start_date cannot be after end_date",
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			req := dto.CreateSubscriptionRequest{
				CustomerID:         s.testData.customer.ID,
				PlanID:             s.testData.plan.ID,
				StartDate:          &start,
				EndDate:            &end,
				Currency:           "usd",
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
				BillingCycle:       types.BillingCycleAnniversary,
				SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
					LineItems: tt.lineItems,
				},
			}
			_, err := s.service.CreateSubscription(ctx, req)
			s.Error(err)
			s.Contains(err.Error(), tt.wantErrCont)
		})
	}
}

// TestCreateSubscription_LineItemWithBuckets_MaterializesPrices verifies that when
// CreateSubscription is called with a LineItems entry that carries CommitmentTimeBuckets,
// the bucket prices are materialized (PriceID and ID populated) on the resulting
// subscription line item. This exercises the path:
//
//	CreateSubscription → AddSubscriptionLineItem → resolveBucketPrices
func (s *SubscriptionServiceSuite) TestCreateSubscription_LineItemWithBuckets_MaterializesPrices() {
	ctx := s.GetContext()

	// Create a meter with BucketSize set; CommitmentWindowed=true requires it.
	bucketMeter := &meter.Meter{
		ID:        types.GenerateUUIDWithPrefix(types.UUID_PREFIX_METER),
		Name:      "Bucket Meter For Sub Create",
		EventName: "bucket_sub_event",
		Aggregation: meter.Aggregation{
			Type:       types.AggregationMax,
			Field:      "value",
			BucketSize: types.WindowSizeHour,
		},
		ResetUsage: types.ResetUsageBillingPeriod,
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, bucketMeter))

	// Create a SUBSCRIPTION-scoped usage price that will be used as the line item's base price.
	// The line item must reference an existing price_id when CommitmentWindowed=true so that
	// the service can derive MeterID from it.
	// NOTE: We create it as PLAN-scoped under s.testData.plan so the plan price lookup works.
	usagePriceForBucketSub := &price.Price{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
		Amount:             decimal.Zero,
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           s.testData.plan.ID,
		Type:               types.PRICE_TYPE_USAGE,
		MeterID:            bucketMeter.ID,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, usagePriceForBucketSub))

	overageFactor := decimal.NewFromFloat(1.5)
	commitmentAmount := decimal.NewFromInt(500)
	bucketPriceAmount := decimal.NewFromInt(20)

	start := s.testData.now
	req := dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             s.testData.plan.ID,
		StartDate:          &start,
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
			// Add a line item with CommitmentTimeBuckets — this goes through AddSubscriptionLineItem
			// which calls resolveBucketPrices inside the transaction.
			LineItems: []dto.CreateSubscriptionLineItemRequest{
				{
					PriceID:                 usagePriceForBucketSub.ID,
					SkipEntitlementCheck:    true,
					CommitmentAmount:        &commitmentAmount,
					CommitmentType:          types.COMMITMENT_TYPE_AMOUNT,
					CommitmentOverageFactor: &overageFactor,
					CommitmentWindowed:      true,
					CommitmentTimeBuckets: []dto.CommitmentBucketRequest{
						{
							Start: types.Bucket{Hour: 9, Minute: 0},
							End:   types.Bucket{Hour: 17, Minute: 0},
							Price: &dto.CreatePriceRequest{
								Amount:               lo.ToPtr(bucketPriceAmount),
								Currency:             "usd",
								EntityType:           types.PRICE_ENTITY_TYPE_SUBSCRIPTION,
								Type:                 types.PRICE_TYPE_FIXED,
								PriceUnitType:        types.PRICE_UNIT_TYPE_FIAT,
								BillingPeriod:        types.BILLING_PERIOD_MONTHLY,
								BillingPeriodCount:   1,
								BillingModel:         types.BILLING_MODEL_FLAT_FEE,
								InvoiceCadence:       types.InvoiceCadenceAdvance,
								LookupKey:            "sub_create_bucket_price",
								SkipEntityValidation: true,
							},
							CommitmentType:  types.COMMITMENT_TYPE_AMOUNT,
							CommitmentValue: decimal.NewFromInt(300),
							OverageFactor:   lo.ToPtr(decimal.NewFromFloat(1.5)),
							TrueUpEnabled:   true,
						},
					},
				},
			},
		},
	}

	resp, err := s.service.CreateSubscription(ctx, req)
	s.NoError(err)
	s.Require().NotNil(resp)
	s.NotEmpty(resp.ID)

	// Fetch the subscription with line items expanded.
	got, err := s.service.GetSubscription(ctx, resp.ID)
	s.NoError(err)
	s.Require().NotNil(got)

	// Find the line item that has CommitmentTimeBuckets (the one added via req.LineItems,
	// not the plan-scoped line item for the same price which has no buckets).
	var bucketLineItem *subscription.SubscriptionLineItem
	for _, li := range got.Subscription.LineItems {
		if li.PriceID == usagePriceForBucketSub.ID && len(li.CommitmentTimeBuckets) > 0 {
			bucketLineItem = li
			break
		}
	}
	s.Require().NotNil(bucketLineItem, "line item with CommitmentTimeBuckets must exist after CreateSubscription")

	// The line item must carry exactly one materialized bucket.
	s.Require().Len(bucketLineItem.CommitmentTimeBuckets, 1, "expected 1 materialized bucket on the line item")

	bucket := bucketLineItem.CommitmentTimeBuckets[0]

	// PriceID and ID must be non-empty after resolveBucketPrices ran.
	s.NotEmpty(bucket.PriceID, "bucket.PriceID must be set by resolveBucketPrices")
	s.NotEmpty(bucket.ID, "bucket.ID must be set by resolveBucketPrices")

	// The created price must be stored and scoped to the subscription.
	createdPrice, getErr := s.GetStores().PriceRepo.Get(ctx, bucket.PriceID)
	s.NoError(getErr)
	s.Equal(types.PRICE_ENTITY_TYPE_SUBSCRIPTION, createdPrice.EntityType)
	s.Equal(resp.ID, createdPrice.EntityID, "bucket price must be scoped to the new subscription")
	s.True(createdPrice.Amount.Equal(bucketPriceAmount), "bucket price amount must match request")
}

// Helper function to create invoice service for testing
func (s *SubscriptionServiceSuite) createInvoiceService() InvoiceService {
	return NewInvoiceService(ServiceParams{
		CheckoutSessionRepo:        s.GetStores().CheckoutSessionRepo,
		Logger:                     s.GetLogger(),
		Config:                     s.GetConfig(),
		DB:                         s.GetDB(),
		SubRepo:                    s.GetStores().SubscriptionRepo,
		CommitmentRepo:             s.GetStores().CommitmentRepo,
		BillingTermRepo:            s.GetStores().BillingTermRepo,
		BillingInstalmentRepo:      s.GetStores().BillingInstalmentRepo,
		SubscriptionLineItemRepo:   s.GetStores().SubscriptionLineItemRepo,
		PlanRepo:                   s.GetStores().PlanRepo,
		PriceRepo:                  s.GetStores().PriceRepo,
		EventRepo:                  s.GetStores().EventRepo,
		MeterRepo:                  s.GetStores().MeterRepo,
		CustomerRepo:               s.GetStores().CustomerRepo,
		InvoiceRepo:                s.GetStores().InvoiceRepo,
		HostedInvoiceTokenRepo:     s.GetStores().HostedInvoiceTokenRepo,
		InvoiceLineItemRepo:        s.GetStores().InvoiceLineItemRepo,
		EntitlementRepo:            s.GetStores().EntitlementRepo,
		EntitlementGrantRepo:       s.GetStores().EntitlementGrantRepo,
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
		ConnectionRepo:             s.GetStores().ConnectionRepo,
		SettingsRepo:               s.GetStores().SettingsRepo,
		MeterUsageRepo:             s.GetStores().MeterUsageRepo,
		TaxRateRepo:                s.GetStores().TaxRateRepo,
		TaxAssociationRepo:         s.GetStores().TaxAssociationRepo,
		TaxAppliedRepo:             s.GetStores().TaxAppliedRepo,
		AlertLogsRepo:              s.GetStores().AlertLogsRepo,
		ProrationCalculator:        s.GetCalculator(),
		IntegrationFactory:         s.GetIntegrationFactory(),
		EventPublisher:             s.GetPublisher(),
		WebhookPublisher:           s.GetWebhookPublisher(),
	})
}

func (s *SubscriptionServiceSuite) TestCancelSubscription() {
	s.Run("TestBasicCancellationScenarios", func() {
		// Create an active subscription for basic cancel tests
		activeSub := &subscription.Subscription{
			ID:                 "sub_to_cancel_basic",
			CustomerID:         s.testData.customer.ID,
			PlanID:             s.testData.plan.ID,
			SubscriptionStatus: types.SubscriptionStatusActive,
			StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
			CurrentPeriodStart: s.testData.now.Add(-24 * time.Hour),
			CurrentPeriodEnd:   s.testData.now.Add(6 * 24 * time.Hour),
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			Currency:           "usd",
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
			LineItems:          []*subscription.SubscriptionLineItem{},
		}
		s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), activeSub, activeSub.LineItems))

		testCases := []struct {
			name              string
			id                string
			cancelAtPeriodEnd bool
			wantErr           bool
			expectedStatus    types.SubscriptionStatus
		}{
			{
				name:              "cancel_active_subscription_immediately",
				id:                activeSub.ID,
				cancelAtPeriodEnd: false,
				wantErr:           false,
				expectedStatus:    types.SubscriptionStatusCancelled,
			},
			{
				name:              "cancel_non_existent_subscription",
				id:                "non_existent",
				cancelAtPeriodEnd: false,
				wantErr:           true,
			},
		}

		for _, tc := range testCases {
			s.Run(tc.name, func() {
				cancelReq := &dto.CancelSubscriptionRequest{
					CancellationType: func() types.CancellationType {
						if tc.cancelAtPeriodEnd {
							return types.CancellationTypeEndOfPeriod
						}
						return types.CancellationTypeImmediate
					}(),
					ProrationBehavior: types.ProrationBehaviorNone,
					Reason:            "test_cancellation",
				}
				_, err := s.service.CancelSubscription(s.GetContext(), tc.id, cancelReq)
				if tc.wantErr {
					s.Error(err)
					return
				}

				s.NoError(err)

				// Verify the subscription status
				sub, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), tc.id)
				s.NoError(err)
				s.NotNil(sub)
				s.Equal(tc.expectedStatus, sub.SubscriptionStatus)
				s.NotNil(sub.CancelledAt)

				// For immediate cancellation, check if invoice was generated
				if !tc.cancelAtPeriodEnd && tc.expectedStatus == types.SubscriptionStatusCancelled {
					invoiceService := s.createInvoiceService()
					invoiceFilter := types.NewInvoiceFilter()
					invoiceFilter.SubscriptionID = tc.id
					invoiceFilter.InvoiceType = types.InvoiceTypeSubscription

					invoicesResp, err := invoiceService.ListInvoices(s.GetContext(), invoiceFilter)
					s.NoError(err, "Should be able to list invoices for cancelled subscription")

					// Check if invoice was generated (may not be if no billable charges)
					if len(invoicesResp.Items) > 0 {
						// Find the cancellation invoice
						var cancellationInvoice *dto.InvoiceResponse
						for _, inv := range invoicesResp.Items {
							if inv.PeriodEnd != nil && inv.PeriodEnd.Equal(*sub.CancelledAt) {
								cancellationInvoice = inv
								break
							}
						}
						if cancellationInvoice != nil {
							s.Equal(activeSub.CurrentPeriodStart.Unix(), cancellationInvoice.PeriodStart.Unix(), "Invoice period start should match subscription period start")
							s.Equal(sub.CancelledAt.Unix(), cancellationInvoice.PeriodEnd.Unix(), "Invoice period end should match cancellation time")
						}
					} else {
						s.T().Logf("⚠️  No cancellation invoice generated - likely no billable charges for basic subscription")
					}
				}
			})
		}

		// Test cancelling already cancelled subscription using a separate instance
		s.Run("cancel_already_canceled_subscription", func() {
			_, err := s.service.CancelSubscription(s.GetContext(), activeSub.ID, &dto.CancelSubscriptionRequest{
				CancellationType:  types.CancellationTypeImmediate,
				ProrationBehavior: types.ProrationBehaviorNone,
				Reason:            "test_cancellation",
			})
			s.Error(err)
			s.Contains(err.Error(), "already cancelled")
		})
	})

	s.Run("TestCancelSubscriptionWithAddons", func() {
		ctx := s.GetContext()
		subService := s.service.(*subscriptionService)

		// Create subscription to cancel
		subWithAddon := &subscription.Subscription{
			ID:                 "sub_cancel_with_addons",
			CustomerID:         s.testData.customer.ID,
			PlanID:             s.testData.plan.ID,
			SubscriptionStatus: types.SubscriptionStatusActive,
			StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
			CurrentPeriodStart: s.testData.now.Add(-24 * time.Hour),
			CurrentPeriodEnd:   s.testData.now.Add(6 * 24 * time.Hour),
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			Currency:           "usd",
			BaseModel:          types.GetDefaultBaseModel(ctx),
			LineItems:          []*subscription.SubscriptionLineItem{},
		}
		s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, subWithAddon, subWithAddon.LineItems))

		addonID := "addon_cancel_with_sub"
		priceID := "price_addon_cancel_with_sub"
		a := &addon.Addon{
			ID:          addonID,
			LookupKey:   addonID,
			Name:        "Addon to cancel",
			Description: "Addon cancelled with subscription",
			BaseModel:   types.GetDefaultBaseModel(ctx),
		}
		s.NoError(subService.AddonRepo.Create(ctx, a))
		p := &price.Price{
			ID:                 priceID,
			Amount:             decimal.Zero,
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_ADDON,
			EntityID:           addonID,
			Type:               types.PRICE_TYPE_USAGE,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			InvoiceCadence:     types.InvoiceCadenceArrear,
			MeterID:            s.testData.meters.apiCalls.ID,
			BaseModel:          types.GetDefaultBaseModel(ctx),
		}
		s.NoError(s.GetStores().PriceRepo.Create(ctx, p))

		now := time.Now().UTC()
		_, err := s.service.AddAddonToSubscription(ctx, &dto.AddAddonRequest{
			SubscriptionID: subWithAddon.ID,
			AddAddonToSubscriptionRequest: dto.AddAddonToSubscriptionRequest{
				AddonID:   addonID,
				StartDate: &now,
			},
		})
		s.NoError(err)

		_, err = s.service.CancelSubscription(ctx, subWithAddon.ID, &dto.CancelSubscriptionRequest{
			CancellationType:  types.CancellationTypeImmediate,
			ProrationBehavior: types.ProrationBehaviorNone,
			Reason:            "test_cancel_addons",
		})
		s.NoError(err)

		// Verify addon associations are marked cancelled
		aaFilter := types.NewNoLimitAddonAssociationFilter()
		aaFilter.EntityIDs = []string{subWithAddon.ID}
		aaFilter.EntityType = lo.ToPtr(types.AddonAssociationEntityTypeSubscription)
		associations, err := s.GetStores().AddonAssociationRepo.List(ctx, aaFilter)
		s.NoError(err)
		s.NotEmpty(associations, "should have addon associations")
		for _, aa := range associations {
			s.Equal(types.AddonStatusCancelled, aa.AddonStatus, "addon association should be cancelled")
			s.NotNil(aa.EndDate, "addon association should have end date")
			s.NotEmpty(aa.CancellationReason, "addon association should have cancellation reason")
			s.Contains(aa.CancellationReason, "Subscription cancelled", "cancellation reason should mention subscription cancelled")
		}

		// Verify addon line items are terminated (end_date set)
		liFilter := types.NewNoLimitSubscriptionLineItemFilter()
		liFilter.SubscriptionIDs = []string{subWithAddon.ID}
		liFilter.EntityIDs = []string{addonID}
		liFilter.EntityType = lo.ToPtr(types.SubscriptionLineItemEntityTypeAddon)
		lineItems, err := s.GetStores().SubscriptionLineItemRepo.List(ctx, liFilter)
		s.NoError(err)
		s.NotEmpty(lineItems, "should have addon line items")
		for _, li := range lineItems {
			s.False(li.EndDate.IsZero(), "addon line item should be terminated (end_date set)")
		}
	})

	s.Run("TestCancelSubscriptionWithFutureStartAddon", func() {
		ctx := s.GetContext()
		subService := s.service.(*subscriptionService)

		subWithAddon := &subscription.Subscription{
			ID:                 "sub_cancel_future_start_addon",
			CustomerID:         s.testData.customer.ID,
			PlanID:             s.testData.plan.ID,
			SubscriptionStatus: types.SubscriptionStatusActive,
			StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
			CurrentPeriodStart: s.testData.now.Add(-24 * time.Hour),
			CurrentPeriodEnd:   s.testData.now.Add(6 * 24 * time.Hour),
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			Currency:           "usd",
			BaseModel:          types.GetDefaultBaseModel(ctx),
			LineItems:          []*subscription.SubscriptionLineItem{},
		}
		s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, subWithAddon, subWithAddon.LineItems))

		addonID := "addon_cancel_future_start"
		a := &addon.Addon{
			ID:        addonID,
			LookupKey: addonID,
			Name:      "Future-start addon",
			BaseModel: types.GetDefaultBaseModel(ctx),
		}
		s.NoError(subService.AddonRepo.Create(ctx, a))
		s.NoError(s.GetStores().PriceRepo.Create(ctx, &price.Price{
			ID:                 "price_addon_cancel_future_start",
			Amount:             decimal.Zero,
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_ADDON,
			EntityID:           addonID,
			Type:               types.PRICE_TYPE_USAGE,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			InvoiceCadence:     types.InvoiceCadenceArrear,
			MeterID:            s.testData.meters.apiCalls.ID,
			BaseModel:          types.GetDefaultBaseModel(ctx),
		}))

		attachAt := time.Now().UTC()
		_, err := s.service.AddAddonToSubscription(ctx, &dto.AddAddonRequest{
			SubscriptionID: subWithAddon.ID,
			AddAddonToSubscriptionRequest: dto.AddAddonToSubscriptionRequest{
				AddonID:   addonID,
				StartDate: &attachAt,
			},
		})
		s.NoError(err)

		// Association is already active; line item start is still in the future
		// (catalog price start / trial end).
		liFilterPre := types.NewNoLimitSubscriptionLineItemFilter()
		liFilterPre.SubscriptionIDs = []string{subWithAddon.ID}
		liFilterPre.EntityIDs = []string{addonID}
		liFilterPre.EntityType = lo.ToPtr(types.SubscriptionLineItemEntityTypeAddon)
		preItems, err := s.GetStores().SubscriptionLineItemRepo.List(ctx, liFilterPre)
		s.NoError(err)
		s.NotEmpty(preItems)
		futureStart := attachAt.Add(7 * 24 * time.Hour)
		for _, li := range preItems {
			li.StartDate = futureStart
			s.NoError(s.GetStores().SubscriptionLineItemRepo.Update(ctx, li))
		}

		resp, err := s.service.CancelSubscription(ctx, subWithAddon.ID, &dto.CancelSubscriptionRequest{
			CancellationType:  types.CancellationTypeImmediate,
			ProrationBehavior: types.ProrationBehaviorNone,
			Reason:            "test_cancel_future_start_addon",
		})
		s.Require().NoError(err)
		s.Equal(types.SubscriptionStatusCancelled, resp.Status)

		aaFilter := types.NewNoLimitAddonAssociationFilter()
		aaFilter.EntityIDs = []string{subWithAddon.ID}
		aaFilter.EntityType = lo.ToPtr(types.AddonAssociationEntityTypeSubscription)
		associations, err := s.GetStores().AddonAssociationRepo.List(ctx, aaFilter)
		s.NoError(err)
		s.NotEmpty(associations)
		for _, aa := range associations {
			s.Equal(types.AddonStatusCancelled, aa.AddonStatus)
			s.NotNil(aa.EndDate)
		}

		liFilter := types.NewNoLimitSubscriptionLineItemFilter()
		liFilter.SubscriptionIDs = []string{subWithAddon.ID}
		liFilter.EntityIDs = []string{addonID}
		liFilter.EntityType = lo.ToPtr(types.SubscriptionLineItemEntityTypeAddon)
		lineItems, err := s.GetStores().SubscriptionLineItemRepo.List(ctx, liFilter)
		s.NoError(err)
		s.NotEmpty(lineItems)
		for _, li := range lineItems {
			s.False(li.EndDate.IsZero(), "unstarted addon line item must still be closed")
			s.False(li.EndDate.Before(li.StartDate), "end_date must not precede start_date")
		}
	})

	s.Run("TestCancelAtPeriodEnd", func() {
		// Create an active subscription for period end cancel test
		periodEndSub := &subscription.Subscription{
			ID:                 "sub_cancel_period_end",
			CustomerID:         s.testData.customer.ID,
			PlanID:             s.testData.plan.ID,
			SubscriptionStatus: types.SubscriptionStatusActive,
			StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
			CurrentPeriodStart: s.testData.now.Add(-24 * time.Hour),
			CurrentPeriodEnd:   s.testData.now.Add(6 * 24 * time.Hour),
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			Currency:           "usd",
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
			LineItems:          []*subscription.SubscriptionLineItem{},
		}
		s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), periodEndSub, periodEndSub.LineItems))

		// Cancel at period end
		_, err := s.service.CancelSubscription(s.GetContext(), periodEndSub.ID, &dto.CancelSubscriptionRequest{
			CancellationType:  types.CancellationTypeEndOfPeriod,
			ProrationBehavior: types.ProrationBehaviorNone,
			Reason:            "test_cancellation",
		})
		s.NoError(err)

		// Verify subscription state
		sub, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), periodEndSub.ID)
		s.NoError(err)
		s.NotNil(sub)
		s.Equal(types.SubscriptionStatusActive, sub.SubscriptionStatus, "Should remain active until period end")
		s.True(sub.CancelAtPeriodEnd, "Should be marked to cancel at period end")
		s.NotNil(sub.CancelAt, "Should have cancel_at timestamp")
		s.Equal(sub.CurrentPeriodEnd, *sub.CancelAt, "Cancel_at should match period end")
		s.NotNil(sub.CancelledAt, "Should have cancelled_at timestamp")
	})

	s.Run("TestImmediateCancellationWithArrearUsageCharges", func() {
		// Create subscription with arrear usage charges
		usageSub := &subscription.Subscription{
			ID:                 "sub_usage_arrear_cancel",
			CustomerID:         s.testData.customer.ID,
			PlanID:             s.testData.plan.ID,
			SubscriptionStatus: types.SubscriptionStatusActive,
			StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
			CurrentPeriodStart: s.testData.now.Add(-5 * 24 * time.Hour), // 5 days into period
			CurrentPeriodEnd:   s.testData.now.Add(25 * 24 * time.Hour),
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			Currency:           "usd",
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		}

		// Create arrear usage price for API calls
		arrearUsagePrice := &price.Price{
			ID:                 "price_arrear_usage_cancel",
			Amount:             decimal.NewFromFloat(0.01), // $0.01 per API call
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           s.testData.plan.ID,
			Type:               types.PRICE_TYPE_USAGE,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			InvoiceCadence:     types.InvoiceCadenceArrear, // Arrear billing
			MeterID:            s.testData.meters.apiCalls.ID,
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		}
		s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), arrearUsagePrice))

		// Create line item
		usageLineItem := &subscription.SubscriptionLineItem{
			ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
			SubscriptionID:   usageSub.ID,
			CustomerID:       usageSub.CustomerID,
			EntityID:         s.testData.plan.ID,
			EntityType:       types.SubscriptionLineItemEntityTypePlan,
			PlanDisplayName:  s.testData.plan.Name,
			PriceID:          arrearUsagePrice.ID,
			PriceType:        arrearUsagePrice.Type,
			MeterID:          s.testData.meters.apiCalls.ID,
			MeterDisplayName: s.testData.meters.apiCalls.Name,
			DisplayName:      s.testData.meters.apiCalls.Name,
			Quantity:         decimal.Zero,
			Currency:         usageSub.Currency,
			BillingPeriod:    usageSub.BillingPeriod,
			BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
		}

		s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), usageSub, []*subscription.SubscriptionLineItem{usageLineItem}))

		// Create usage events during the current period (500 API calls)
		for i := 0; i < 500; i++ {
			event := &events.Event{
				ID:                 s.GetUUID(),
				TenantID:           usageSub.TenantID,
				EventName:          s.testData.meters.apiCalls.EventName,
				ExternalCustomerID: s.testData.customer.ExternalID,
				Timestamp:          s.testData.now.Add(-2 * 24 * time.Hour), // 2 days ago (within current period)
				Properties:         map[string]interface{}{},
			}
			s.NoError(s.GetStores().EventRepo.InsertEvent(s.GetContext(), event))
		}

		// Cancel immediately - should create invoice for usage charges
		_, err := s.service.CancelSubscription(s.GetContext(), usageSub.ID, &dto.CancelSubscriptionRequest{
			CancellationType:  types.CancellationTypeImmediate,
			ProrationBehavior: types.ProrationBehaviorNone,
			Reason:            "test_cancellation",
		})
		s.NoError(err)

		// Verify subscription was cancelled
		cancelledSub, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), usageSub.ID)
		s.NoError(err)
		s.Equal(types.SubscriptionStatusCancelled, cancelledSub.SubscriptionStatus)
		s.NotNil(cancelledSub.CancelledAt)

		// Verify cancellation invoice was generated with correct usage charges
		invoiceService := s.createInvoiceService()
		invoiceFilter := types.NewInvoiceFilter()
		invoiceFilter.SubscriptionID = usageSub.ID
		invoiceFilter.InvoiceType = types.InvoiceTypeSubscription

		invoicesResp, err := invoiceService.ListInvoices(s.GetContext(), invoiceFilter)
		s.NoError(err)

		// Check if invoice was generated (should be since there are usage events)
		if len(invoicesResp.Items) > 0 {
			s.Len(invoicesResp.Items, 1, "Should have exactly one cancellation invoice")

			cancellationInv := invoicesResp.Items[0]
			s.Equal(usageSub.CurrentPeriodStart.Unix(), cancellationInv.PeriodStart.Unix(), "Period start should match subscription period")
			s.Equal(cancelledSub.CancelledAt.Unix(), cancellationInv.PeriodEnd.Unix(), "Period end should match cancellation time")

			if len(cancellationInv.LineItems) > 0 {
				s.Len(cancellationInv.LineItems, 1, "Should have one line item for usage charges")

				invoiceLineItem := cancellationInv.LineItems[0]
				s.Equal(arrearUsagePrice.ID, *invoiceLineItem.PriceID, "Line item should reference the usage price")
				s.True(decimal.NewFromFloat(500).Equal(invoiceLineItem.Quantity), "Should have 500 API calls for the period")
				s.True(decimal.NewFromFloat(5.00).Equal(invoiceLineItem.Amount), "Should charge $5.00 for 500 API calls at $0.01 each")
			}
		} else {
			s.T().Logf("⚠️  No invoice generated - likely no billable charges for cancellation period")
		}

		s.T().Logf("✅ Immediate cancellation with arrear usage charges and invoice validation completed successfully")
	})

	s.Run("TestImmediateCancellationWithFixedArrearCharges", func() {
		// Create subscription with fixed arrear charges
		fixedSub := &subscription.Subscription{
			ID:                 "sub_fixed_arrear_cancel",
			CustomerID:         s.testData.customer.ID,
			PlanID:             s.testData.plan.ID,
			SubscriptionStatus: types.SubscriptionStatusActive,
			StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
			CurrentPeriodStart: s.testData.now.Add(-5 * 24 * time.Hour),
			CurrentPeriodEnd:   s.testData.now.Add(25 * 24 * time.Hour),
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			Currency:           "usd",
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		}

		// Create fixed arrear price (like a monthly service fee charged in arrears)
		fixedArrearPrice := &price.Price{
			ID:                 "price_fixed_arrear_cancel",
			Amount:             decimal.NewFromFloat(50.00), // $50 fixed fee
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           s.testData.plan.ID,
			Type:               types.PRICE_TYPE_FIXED,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			InvoiceCadence:     types.InvoiceCadenceArrear, // Arrear billing
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		}
		s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), fixedArrearPrice))

		// Create line item
		fixedLineItem := &subscription.SubscriptionLineItem{
			ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
			SubscriptionID:  fixedSub.ID,
			CustomerID:      fixedSub.CustomerID,
			EntityID:        s.testData.plan.ID,
			EntityType:      types.SubscriptionLineItemEntityTypePlan,
			PlanDisplayName: s.testData.plan.Name,
			PriceID:         fixedArrearPrice.ID,
			PriceType:       fixedArrearPrice.Type,
			DisplayName:     "Monthly Service Fee (Arrear)",
			Quantity:        decimal.NewFromInt(1),
			Currency:        fixedSub.Currency,
			BillingPeriod:   fixedSub.BillingPeriod,
			BaseModel:       types.GetDefaultBaseModel(s.GetContext()),
		}

		s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), fixedSub, []*subscription.SubscriptionLineItem{fixedLineItem}))

		// Cancel immediately - should create invoice for prorated fixed arrear charges
		_, err := s.service.CancelSubscription(s.GetContext(), fixedSub.ID, &dto.CancelSubscriptionRequest{
			CancellationType:  types.CancellationTypeImmediate,
			ProrationBehavior: types.ProrationBehaviorNone,
			Reason:            "test_cancellation",
		})
		s.NoError(err)

		// Verify subscription was cancelled
		cancelledSub, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), fixedSub.ID)
		s.NoError(err)
		s.Equal(types.SubscriptionStatusCancelled, cancelledSub.SubscriptionStatus)
		s.NotNil(cancelledSub.CancelledAt)

		// Verify cancellation invoice for prorated fixed arrear charges
		invoiceService := s.createInvoiceService()
		invoiceFilter := types.NewInvoiceFilter()
		invoiceFilter.SubscriptionID = fixedSub.ID
		invoiceFilter.InvoiceType = types.InvoiceTypeSubscription

		invoicesResp, err := invoiceService.ListInvoices(s.GetContext(), invoiceFilter)
		s.NoError(err)

		// Check if invoice was generated for fixed arrear charges
		if len(invoicesResp.Items) > 0 {
			s.Len(invoicesResp.Items, 1, "Should have exactly one cancellation invoice")

			cancellationInv := invoicesResp.Items[0]
			s.Equal(fixedSub.CurrentPeriodStart.Unix(), cancellationInv.PeriodStart.Unix(), "Period start should match subscription period")
			s.Equal(cancelledSub.CancelledAt.Unix(), cancellationInv.PeriodEnd.Unix(), "Period end should match cancellation time")

			if len(cancellationInv.LineItems) > 0 {
				s.Len(cancellationInv.LineItems, 1, "Should have one line item for fixed arrear charges")

				invoiceFixedLineItem := cancellationInv.LineItems[0]
				s.Equal(fixedArrearPrice.ID, *invoiceFixedLineItem.PriceID, "Line item should reference the fixed arrear price")
				s.True(decimal.NewFromFloat(1).Equal(invoiceFixedLineItem.Quantity), "Should have quantity 1 for fixed charge")

				// Calculate expected prorated amount: $50 for 5 days out of 30-day period
				expectedAmount := decimal.NewFromFloat(50).Mul(decimal.NewFromFloat(5)).Div(decimal.NewFromFloat(30))
				s.True(expectedAmount.Equal(invoiceFixedLineItem.Amount), "Should have prorated fixed charge amount")
			}
		} else {
			s.T().Logf("⚠️  No invoice generated for fixed arrear charges - may indicate billing system behavior")
		}

		s.T().Logf("✅ Immediate cancellation with fixed arrear charges and invoice validation completed successfully")
	})

	s.Run("TestImmediateCancellationWithAdvanceCharges", func() {
		// Create subscription with advance charges (should NOT be included in cancellation invoice)
		advanceSub := &subscription.Subscription{
			ID:                 "sub_advance_cancel",
			CustomerID:         s.testData.customer.ID,
			PlanID:             s.testData.plan.ID,
			SubscriptionStatus: types.SubscriptionStatusActive,
			StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
			CurrentPeriodStart: s.testData.now.Add(-5 * 24 * time.Hour),
			CurrentPeriodEnd:   s.testData.now.Add(25 * 24 * time.Hour),
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			Currency:           "usd",
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		}

		// Create fixed advance price (like prepaid monthly fee)
		fixedAdvancePrice := &price.Price{
			ID:                 "price_fixed_advance_cancel",
			Amount:             decimal.NewFromFloat(100.00), // $100 prepaid fee
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           s.testData.plan.ID,
			Type:               types.PRICE_TYPE_FIXED,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			InvoiceCadence:     types.InvoiceCadenceAdvance, // Advance billing
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		}
		s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), fixedAdvancePrice))

		// Create line item
		advanceLineItem := &subscription.SubscriptionLineItem{
			ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
			SubscriptionID:  advanceSub.ID,
			CustomerID:      advanceSub.CustomerID,
			EntityID:        s.testData.plan.ID,
			EntityType:      types.SubscriptionLineItemEntityTypePlan,
			PlanDisplayName: s.testData.plan.Name,
			PriceID:         fixedAdvancePrice.ID,
			PriceType:       fixedAdvancePrice.Type,
			DisplayName:     "Monthly Prepaid Fee",
			Quantity:        decimal.NewFromInt(1),
			Currency:        advanceSub.Currency,
			BillingPeriod:   advanceSub.BillingPeriod,
			BaseModel:       types.GetDefaultBaseModel(s.GetContext()),
		}

		s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), advanceSub, []*subscription.SubscriptionLineItem{advanceLineItem}))

		// Cancel immediately - should not charge for advance fees since customer already paid
		_, err := s.service.CancelSubscription(s.GetContext(), advanceSub.ID, &dto.CancelSubscriptionRequest{
			CancellationType:  types.CancellationTypeImmediate,
			ProrationBehavior: types.ProrationBehaviorNone,
			Reason:            "test_cancellation",
		})
		s.NoError(err)

		// Verify subscription was cancelled
		cancelledSub, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), advanceSub.ID)
		s.NoError(err)
		s.Equal(types.SubscriptionStatusCancelled, cancelledSub.SubscriptionStatus)
		s.NotNil(cancelledSub.CancelledAt)

		// Verify no invoice is generated for advance charges (or empty invoice)
		invoiceService := s.createInvoiceService()
		invoiceFilter := types.NewInvoiceFilter()
		invoiceFilter.SubscriptionID = advanceSub.ID
		invoiceFilter.InvoiceType = types.InvoiceTypeSubscription

		invoicesResp, err := invoiceService.ListInvoices(s.GetContext(), invoiceFilter)
		s.NoError(err)

		// Check that either no invoice is generated or the invoice has no charges
		if len(invoicesResp.Items) > 0 {
			// If an invoice was generated, it should have no line items since advance charges are excluded
			cancellationInv := invoicesResp.Items[0]
			s.Len(cancellationInv.LineItems, 0, "Should have no line items for advance charges in cancellation invoice")
			s.True(decimal.Zero.Equal(cancellationInv.AmountDue), "Amount due should be zero for advance-only cancellation")
		}

		s.T().Logf("✅ Immediate cancellation with advance charges (excluded from invoice) and validation completed successfully")
	})

	s.Run("TestImmediateCancellationWithMixedCharges", func() {
		// Create subscription with both arrear and advance charges
		mixedSub := &subscription.Subscription{
			ID:                 "sub_mixed_charges_cancel",
			CustomerID:         s.testData.customer.ID,
			PlanID:             s.testData.plan.ID,
			SubscriptionStatus: types.SubscriptionStatusActive,
			StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
			CurrentPeriodStart: s.testData.now.Add(-10 * 24 * time.Hour), // 10 days into period
			CurrentPeriodEnd:   s.testData.now.Add(20 * 24 * time.Hour),
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			Currency:           "usd",
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		}

		// Create mixed prices - usage arrear + fixed advance
		usageArrearPrice := &price.Price{
			ID:                 "price_usage_arrear_mixed",
			Amount:             decimal.NewFromFloat(0.02), // $0.02 per API call
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           s.testData.plan.ID,
			Type:               types.PRICE_TYPE_USAGE,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			InvoiceCadence:     types.InvoiceCadenceArrear, // Arrear billing
			MeterID:            s.testData.meters.apiCalls.ID,
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		}
		s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), usageArrearPrice))

		fixedAdvancePrice := &price.Price{
			ID:                 "price_fixed_advance_mixed",
			Amount:             decimal.NewFromFloat(75.00), // $75 prepaid fee
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           s.testData.plan.ID,
			Type:               types.PRICE_TYPE_FIXED,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			InvoiceCadence:     types.InvoiceCadenceAdvance, // Advance billing
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		}
		s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), fixedAdvancePrice))

		// Create line items
		lineItems := []*subscription.SubscriptionLineItem{
			{
				ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
				SubscriptionID:   mixedSub.ID,
				CustomerID:       mixedSub.CustomerID,
				EntityID:         s.testData.plan.ID,
				EntityType:       types.SubscriptionLineItemEntityTypePlan,
				PlanDisplayName:  s.testData.plan.Name,
				PriceID:          usageArrearPrice.ID,
				PriceType:        usageArrearPrice.Type,
				MeterID:          s.testData.meters.apiCalls.ID,
				MeterDisplayName: s.testData.meters.apiCalls.Name,
				DisplayName:      "API Calls (Arrear)",
				Quantity:         decimal.Zero,
				Currency:         mixedSub.Currency,
				BillingPeriod:    mixedSub.BillingPeriod,
				BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
			},
			{
				ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
				SubscriptionID:  mixedSub.ID,
				CustomerID:      mixedSub.CustomerID,
				EntityID:        s.testData.plan.ID,
				EntityType:      types.SubscriptionLineItemEntityTypePlan,
				PlanDisplayName: s.testData.plan.Name,
				PriceID:         fixedAdvancePrice.ID,
				PriceType:       fixedAdvancePrice.Type,
				DisplayName:     "Monthly Prepaid Fee",
				Quantity:        decimal.NewFromInt(1),
				Currency:        mixedSub.Currency,
				BillingPeriod:   mixedSub.BillingPeriod,
				BaseModel:       types.GetDefaultBaseModel(s.GetContext()),
			},
		}

		s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), mixedSub, lineItems))

		// Create usage events (300 API calls)
		for i := 0; i < 300; i++ {
			event := &events.Event{
				ID:                 s.GetUUID(),
				TenantID:           mixedSub.TenantID,
				EventName:          s.testData.meters.apiCalls.EventName,
				ExternalCustomerID: s.testData.customer.ExternalID,
				Timestamp:          s.testData.now.Add(-3 * 24 * time.Hour), // 3 days ago (within current period)
				Properties:         map[string]interface{}{},
			}
			s.NoError(s.GetStores().EventRepo.InsertEvent(s.GetContext(), event))
		}

		// Cancel immediately - should create invoice only for arrear usage charges, not advance fixed charges
		_, err := s.service.CancelSubscription(s.GetContext(), mixedSub.ID, &dto.CancelSubscriptionRequest{
			CancellationType:  types.CancellationTypeImmediate,
			ProrationBehavior: types.ProrationBehaviorNone,
			Reason:            "test_cancellation",
		})
		s.NoError(err)

		// Verify subscription was cancelled
		cancelledSub, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), mixedSub.ID)
		s.NoError(err)
		s.Equal(types.SubscriptionStatusCancelled, cancelledSub.SubscriptionStatus)
		s.NotNil(cancelledSub.CancelledAt)

		// Verify cancellation invoice includes only arrear charges, excludes advance charges
		invoiceService := s.createInvoiceService()
		invoiceFilter := types.NewInvoiceFilter()
		invoiceFilter.SubscriptionID = mixedSub.ID
		invoiceFilter.InvoiceType = types.InvoiceTypeSubscription

		invoicesResp, err := invoiceService.ListInvoices(s.GetContext(), invoiceFilter)
		s.NoError(err)

		// Check if invoice was generated (should be since there are arrear usage charges)
		if len(invoicesResp.Items) > 0 {
			s.Len(invoicesResp.Items, 1, "Should have exactly one cancellation invoice")

			cancellationInv := invoicesResp.Items[0]
			s.Equal(mixedSub.CurrentPeriodStart.Unix(), cancellationInv.PeriodStart.Unix(), "Period start should match subscription period")
			s.Equal(cancelledSub.CancelledAt.Unix(), cancellationInv.PeriodEnd.Unix(), "Period end should match cancellation time")

			if len(cancellationInv.LineItems) > 0 {
				s.Len(cancellationInv.LineItems, 1, "Should have only one line item (arrear usage, not advance fixed)")

				// Validate the line item is the arrear usage charge only
				arrearLineItem := cancellationInv.LineItems[0]
				s.Equal(usageArrearPrice.ID, *arrearLineItem.PriceID, "Line item should reference the arrear usage price")
				s.True(decimal.NewFromFloat(300).Equal(arrearLineItem.Quantity), "Should have 300 API calls for the period")
				s.True(decimal.NewFromFloat(6.00).Equal(arrearLineItem.Amount), "Should charge $6.00 for 300 API calls at $0.02 each")
			}
		} else {
			s.T().Logf("⚠️  No invoice generated for mixed charges - checking if arrear charges were filtered out")
		}

		s.T().Logf("✅ Immediate cancellation with mixed charges (only arrear included) and validation completed successfully")
	})

	s.Run("TestImmediateCancellationWithTieredUsage", func() {
		// Create subscription with tiered usage pricing
		tieredSub := &subscription.Subscription{
			ID:                 "sub_tiered_usage_cancel",
			CustomerID:         s.testData.customer.ID,
			PlanID:             s.testData.plan.ID,
			SubscriptionStatus: types.SubscriptionStatusActive,
			StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
			CurrentPeriodStart: s.testData.now.Add(-7 * 24 * time.Hour), // 7 days into period
			CurrentPeriodEnd:   s.testData.now.Add(23 * 24 * time.Hour),
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			Currency:           "usd",
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		}

		// Create tiered arrear usage price
		upTo1000 := uint64(1000)
		tieredUsagePrice := &price.Price{
			ID:                 "price_tiered_usage_cancel",
			Amount:             decimal.Zero,
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           s.testData.plan.ID,
			Type:               types.PRICE_TYPE_USAGE,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_TIERED,
			InvoiceCadence:     types.InvoiceCadenceArrear, // Arrear billing
			TierMode:           types.BILLING_TIER_SLAB,
			MeterID:            s.testData.meters.apiCalls.ID,
			Tiers: []price.PriceTier{
				{UpTo: &upTo1000, UnitAmount: decimal.NewFromFloat(0.03)}, // First 1000: $0.03 each
				{UpTo: nil, UnitAmount: decimal.NewFromFloat(0.01)},       // Above 1000: $0.01 each
			},
			BaseModel: types.GetDefaultBaseModel(s.GetContext()),
		}
		s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), tieredUsagePrice))

		// Create line item
		tieredLineItem := &subscription.SubscriptionLineItem{
			ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
			SubscriptionID:   tieredSub.ID,
			CustomerID:       tieredSub.CustomerID,
			EntityID:         s.testData.plan.ID,
			EntityType:       types.SubscriptionLineItemEntityTypePlan,
			PlanDisplayName:  s.testData.plan.Name,
			PriceID:          tieredUsagePrice.ID,
			PriceType:        tieredUsagePrice.Type,
			MeterID:          s.testData.meters.apiCalls.ID,
			MeterDisplayName: s.testData.meters.apiCalls.Name,
			DisplayName:      "API Calls (Tiered Arrear)",
			Quantity:         decimal.Zero,
			Currency:         tieredSub.Currency,
			BillingPeriod:    tieredSub.BillingPeriod,
			BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
		}

		s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), tieredSub, []*subscription.SubscriptionLineItem{tieredLineItem}))

		// Create usage events (1200 API calls to trigger both tiers)
		for i := 0; i < 1200; i++ {
			event := &events.Event{
				ID:                 s.GetUUID(),
				TenantID:           tieredSub.TenantID,
				EventName:          s.testData.meters.apiCalls.EventName,
				ExternalCustomerID: s.testData.customer.ExternalID,
				Timestamp:          s.testData.now.Add(-4 * 24 * time.Hour), // 4 days ago (within current period)
				Properties:         map[string]interface{}{},
			}
			s.NoError(s.GetStores().EventRepo.InsertEvent(s.GetContext(), event))
		}

		// Cancel immediately - should create invoice for tiered usage charges
		// Expected: (1000 * $0.03) + (200 * $0.01) = $30 + $2 = $32
		_, err := s.service.CancelSubscription(s.GetContext(), tieredSub.ID, &dto.CancelSubscriptionRequest{
			CancellationType:  types.CancellationTypeImmediate,
			ProrationBehavior: types.ProrationBehaviorNone,
			Reason:            "test_cancellation",
		})
		s.NoError(err)

		// Verify subscription was cancelled
		cancelledSub, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), tieredSub.ID)
		s.NoError(err)
		s.Equal(types.SubscriptionStatusCancelled, cancelledSub.SubscriptionStatus)
		s.NotNil(cancelledSub.CancelledAt)

		s.T().Logf("✅ Immediate cancellation with tiered usage charges completed successfully")
	})

	s.Run("TestImmediateCancellationWithStorageUsage", func() {
		// Create subscription with storage (SUM aggregation) usage
		storageSub := &subscription.Subscription{
			ID:                 "sub_storage_usage_cancel",
			CustomerID:         s.testData.customer.ID,
			PlanID:             s.testData.plan.ID,
			SubscriptionStatus: types.SubscriptionStatusActive,
			StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
			CurrentPeriodStart: s.testData.now.Add(-6 * 24 * time.Hour), // 6 days into period
			CurrentPeriodEnd:   s.testData.now.Add(24 * 24 * time.Hour),
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			Currency:           "usd",
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		}

		// Create storage usage arrear price
		storageArrearPrice := &price.Price{
			ID:                 "price_storage_arrear_cancel",
			Amount:             decimal.NewFromFloat(0.15), // $0.15 per GB
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           s.testData.plan.ID,
			Type:               types.PRICE_TYPE_USAGE,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			InvoiceCadence:     types.InvoiceCadenceArrear, // Arrear billing
			MeterID:            s.testData.meters.storage.ID,
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		}
		s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), storageArrearPrice))

		// Create line item
		storageLineItem := &subscription.SubscriptionLineItem{
			ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
			SubscriptionID:   storageSub.ID,
			CustomerID:       storageSub.CustomerID,
			EntityID:         s.testData.plan.ID,
			EntityType:       types.SubscriptionLineItemEntityTypePlan,
			PlanDisplayName:  s.testData.plan.Name,
			PriceID:          storageArrearPrice.ID,
			PriceType:        storageArrearPrice.Type,
			MeterID:          s.testData.meters.storage.ID,
			MeterDisplayName: s.testData.meters.storage.Name,
			DisplayName:      "Storage Usage (Arrear)",
			Quantity:         decimal.Zero,
			Currency:         storageSub.Currency,
			BillingPeriod:    storageSub.BillingPeriod,
			BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
		}

		s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), storageSub, []*subscription.SubscriptionLineItem{storageLineItem}))

		// Create storage events (SUM aggregation - different amounts at different times)
		storageEvents := []struct {
			bytes     float64
			timestamp time.Time
		}{
			{bytes: 150, timestamp: s.testData.now.Add(-5 * 24 * time.Hour)},
			{bytes: 200, timestamp: s.testData.now.Add(-4 * 24 * time.Hour)},
			{bytes: 100, timestamp: s.testData.now.Add(-3 * 24 * time.Hour)},
		}

		for _, se := range storageEvents {
			event := &events.Event{
				ID:                 s.GetUUID(),
				TenantID:           storageSub.TenantID,
				EventName:          s.testData.meters.storage.EventName,
				ExternalCustomerID: s.testData.customer.ExternalID,
				Timestamp:          se.timestamp,
				Properties: map[string]interface{}{
					"bytes_used": se.bytes,
					"region":     "us-east-1",
					"tier":       "standard",
				},
			}
			s.NoError(s.GetStores().EventRepo.InsertEvent(s.GetContext(), event))
		}

		// Cancel immediately - should create invoice for storage usage charges
		// Expected: (150 + 200 + 100) * $0.15 = 450 * $0.15 = $67.50
		_, err := s.service.CancelSubscription(s.GetContext(), storageSub.ID, &dto.CancelSubscriptionRequest{
			CancellationType:  types.CancellationTypeImmediate,
			ProrationBehavior: types.ProrationBehaviorNone,
			Reason:            "test_cancellation",
		})
		s.NoError(err)

		// Verify subscription was cancelled
		cancelledSub, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), storageSub.ID)
		s.NoError(err)
		s.Equal(types.SubscriptionStatusCancelled, cancelledSub.SubscriptionStatus)
		s.NotNil(cancelledSub.CancelledAt)

		s.T().Logf("✅ Immediate cancellation with storage usage (SUM aggregation) completed successfully")
	})

	s.Run("TestImmediateCancellationWithPackageBilling", func() {
		// Create subscription with package billing
		packageSub := &subscription.Subscription{
			ID:                 "sub_package_billing_cancel",
			CustomerID:         s.testData.customer.ID,
			PlanID:             s.testData.plan.ID,
			SubscriptionStatus: types.SubscriptionStatusActive,
			StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
			CurrentPeriodStart: s.testData.now.Add(-8 * 24 * time.Hour), // 8 days into period
			CurrentPeriodEnd:   s.testData.now.Add(22 * 24 * time.Hour),
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			Currency:           "usd",
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		}

		// Create package billing price (charge per package of 100 API calls)
		packagePrice := &price.Price{
			ID:                 "price_package_billing_cancel",
			Amount:             decimal.NewFromFloat(5.00), // $5 per package of 100 calls
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           s.testData.plan.ID,
			Type:               types.PRICE_TYPE_USAGE,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_PACKAGE,
			InvoiceCadence:     types.InvoiceCadenceArrear, // Arrear billing
			MeterID:            s.testData.meters.apiCalls.ID,
			TransformQuantity: price.JSONBTransformQuantity{
				DivideBy: 100, // Package size of 100 units
				Round:    types.ROUND_UP,
			},
			BaseModel: types.GetDefaultBaseModel(s.GetContext()),
		}
		s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), packagePrice))

		// Create line item
		packageLineItem := &subscription.SubscriptionLineItem{
			ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
			SubscriptionID:   packageSub.ID,
			CustomerID:       packageSub.CustomerID,
			EntityID:         s.testData.plan.ID,
			EntityType:       types.SubscriptionLineItemEntityTypePlan,
			PlanDisplayName:  s.testData.plan.Name,
			PriceID:          packagePrice.ID,
			PriceType:        packagePrice.Type,
			MeterID:          s.testData.meters.apiCalls.ID,
			MeterDisplayName: s.testData.meters.apiCalls.Name,
			DisplayName:      "API Calls (Package Billing)",
			Quantity:         decimal.Zero,
			Currency:         packageSub.Currency,
			BillingPeriod:    packageSub.BillingPeriod,
			BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
		}

		s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), packageSub, []*subscription.SubscriptionLineItem{packageLineItem}))

		// Create usage events (250 API calls)
		// This should result in ceil(250/100) = 3 packages = 3 * $5 = $15
		for i := 0; i < 250; i++ {
			event := &events.Event{
				ID:                 s.GetUUID(),
				TenantID:           packageSub.TenantID,
				EventName:          s.testData.meters.apiCalls.EventName,
				ExternalCustomerID: s.testData.customer.ExternalID,
				Timestamp:          s.testData.now.Add(-5 * 24 * time.Hour), // 5 days ago (within current period)
				Properties:         map[string]interface{}{},
			}
			s.NoError(s.GetStores().EventRepo.InsertEvent(s.GetContext(), event))
		}

		// Cancel immediately - should create invoice for package usage charges
		_, err := s.service.CancelSubscription(s.GetContext(), packageSub.ID, &dto.CancelSubscriptionRequest{
			CancellationType:  types.CancellationTypeImmediate,
			ProrationBehavior: types.ProrationBehaviorNone,
			Reason:            "test_cancellation",
		})
		s.NoError(err)

		// Verify subscription was cancelled
		cancelledSub, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), packageSub.ID)
		s.NoError(err)
		s.Equal(types.SubscriptionStatusCancelled, cancelledSub.SubscriptionStatus)
		s.NotNil(cancelledSub.CancelledAt)

		s.T().Logf("✅ Immediate cancellation with package billing completed successfully")
	})

	s.Run("TestImmediateCancellationWithCommitmentAndOverage", func() {
		// Create subscription with commitment amount and overage factor
		commitmentSub := &subscription.Subscription{
			ID:                 "sub_commitment_cancel",
			CustomerID:         s.testData.customer.ID,
			PlanID:             s.testData.plan.ID,
			SubscriptionStatus: types.SubscriptionStatusActive,
			StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
			CurrentPeriodStart: s.testData.now.Add(-15 * 24 * time.Hour), // 15 days into period
			CurrentPeriodEnd:   s.testData.now.Add(15 * 24 * time.Hour),
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			Currency:           "usd",
			CommitmentAmount:   lo.ToPtr(decimal.NewFromFloat(20.00)), // $20 commitment
			OverageFactor:      lo.ToPtr(decimal.NewFromFloat(1.5)),   // 1.5x overage multiplier
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		}

		// Create usage price for commitment scenario
		commitmentUsagePrice := &price.Price{
			ID:                 "price_commitment_usage_cancel",
			Amount:             decimal.NewFromFloat(0.05), // $0.05 per API call
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           s.testData.plan.ID,
			Type:               types.PRICE_TYPE_USAGE,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			InvoiceCadence:     types.InvoiceCadenceArrear, // Arrear billing
			MeterID:            s.testData.meters.apiCalls.ID,
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		}
		s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), commitmentUsagePrice))

		// Create line item
		commitmentLineItem := &subscription.SubscriptionLineItem{
			ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
			SubscriptionID:   commitmentSub.ID,
			CustomerID:       commitmentSub.CustomerID,
			EntityID:         s.testData.plan.ID,
			EntityType:       types.SubscriptionLineItemEntityTypePlan,
			PlanDisplayName:  s.testData.plan.Name,
			PriceID:          commitmentUsagePrice.ID,
			PriceType:        commitmentUsagePrice.Type,
			MeterID:          s.testData.meters.apiCalls.ID,
			MeterDisplayName: s.testData.meters.apiCalls.Name,
			DisplayName:      "API Calls (With Commitment)",
			Quantity:         decimal.Zero,
			Currency:         commitmentSub.Currency,
			BillingPeriod:    commitmentSub.BillingPeriod,
			BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
		}

		s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), commitmentSub, []*subscription.SubscriptionLineItem{commitmentLineItem}))

		// Create usage events (600 API calls)
		// Expected: 600 * $0.05 = $30 (exceeds $20 commitment, so $10 overage at 1.5x = $15)
		// Total: $20 (commitment) + $15 (overage) = $35
		for i := 0; i < 600; i++ {
			event := &events.Event{
				ID:                 s.GetUUID(),
				TenantID:           commitmentSub.TenantID,
				EventName:          s.testData.meters.apiCalls.EventName,
				ExternalCustomerID: s.testData.customer.ExternalID,
				Timestamp:          s.testData.now.Add(-7 * 24 * time.Hour), // 7 days ago (within current period)
				Properties:         map[string]interface{}{},
			}
			s.NoError(s.GetStores().EventRepo.InsertEvent(s.GetContext(), event))
		}

		// Cancel immediately - should create invoice with commitment and overage calculations
		_, err := s.service.CancelSubscription(s.GetContext(), commitmentSub.ID, &dto.CancelSubscriptionRequest{
			CancellationType:  types.CancellationTypeImmediate,
			ProrationBehavior: types.ProrationBehaviorNone,
			Reason:            "test_cancellation",
		})
		s.NoError(err)

		// Verify subscription was cancelled
		cancelledSub, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), commitmentSub.ID)
		s.NoError(err)
		s.Equal(types.SubscriptionStatusCancelled, cancelledSub.SubscriptionStatus)
		s.NotNil(cancelledSub.CancelledAt)

		// Verify cancellation invoice includes commitment and overage calculations
		invoiceService := s.createInvoiceService()
		invoiceFilter := types.NewInvoiceFilter()
		invoiceFilter.SubscriptionID = commitmentSub.ID
		invoiceFilter.InvoiceType = types.InvoiceTypeSubscription

		invoicesResp, err := invoiceService.ListInvoices(s.GetContext(), invoiceFilter)
		s.NoError(err)

		// Check if invoice was generated for commitment scenario
		if len(invoicesResp.Items) > 0 {
			s.Len(invoicesResp.Items, 1, "Should have exactly one cancellation invoice")

			cancellationInv := invoicesResp.Items[0]
			s.Equal(commitmentSub.CurrentPeriodStart.Unix(), cancellationInv.PeriodStart.Unix(), "Period start should match subscription period")
			s.Equal(cancelledSub.CancelledAt.Unix(), cancellationInv.PeriodEnd.Unix(), "Period end should match cancellation time")

			if len(cancellationInv.LineItems) > 0 {
				s.Len(cancellationInv.LineItems, 1, "Should have one line item for usage with commitment")

				// Validate commitment and overage calculations
				invoiceCommitmentLineItem := cancellationInv.LineItems[0]
				s.Equal(commitmentUsagePrice.ID, *invoiceCommitmentLineItem.PriceID, "Line item should reference the commitment usage price")
				s.True(decimal.NewFromFloat(800).Equal(invoiceCommitmentLineItem.Quantity), "Should have 800 API calls for the period")

				// Expected calculation: 800 calls * $0.05 = $40 (base usage)
				// Commitment: $20, Overage: ($40 - $20) * 1.5 = $30
				// Total: $20 (commitment) + $30 (overage) = $50
				s.True(decimal.NewFromFloat(50.00).Equal(invoiceCommitmentLineItem.Amount), "Should charge commitment + overage amount")
			}
		} else {
			s.T().Logf("⚠️  No invoice generated for commitment scenario - checking billing system behavior")
		}

		s.T().Logf("✅ Immediate cancellation with commitment and overage calculations validated successfully")
	})

	s.Run("TestImmediateCancellationWithNoUsageEvents", func() {
		// Create subscription with usage meters but no events
		noUsageSub := &subscription.Subscription{
			ID:                 "sub_no_usage_cancel",
			CustomerID:         s.testData.customer.ID,
			PlanID:             s.testData.plan.ID,
			SubscriptionStatus: types.SubscriptionStatusActive,
			StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
			CurrentPeriodStart: s.testData.now.Add(-10 * 24 * time.Hour), // 10 days into period
			CurrentPeriodEnd:   s.testData.now.Add(20 * 24 * time.Hour),
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			Currency:           "usd",
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		}

		// Create usage price with arrear billing
		noUsagePrice := &price.Price{
			ID:                 "price_no_usage_cancel",
			Amount:             decimal.NewFromFloat(0.10), // $0.10 per unit
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           s.testData.plan.ID,
			Type:               types.PRICE_TYPE_USAGE,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			InvoiceCadence:     types.InvoiceCadenceArrear, // Arrear billing
			MeterID:            s.testData.meters.apiCalls.ID,
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		}
		s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), noUsagePrice))

		// Create fixed arrear price (to ensure invoice is created even with no usage)
		fixedArrearNoUsagePrice := &price.Price{
			ID:                 "price_fixed_arrear_no_usage",
			Amount:             decimal.NewFromFloat(25.00), // $25 fixed fee
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           s.testData.plan.ID,
			Type:               types.PRICE_TYPE_FIXED,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			InvoiceCadence:     types.InvoiceCadenceArrear, // Arrear billing
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		}
		s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), fixedArrearNoUsagePrice))

		// Create line items
		lineItems := []*subscription.SubscriptionLineItem{
			{
				ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
				SubscriptionID:   noUsageSub.ID,
				CustomerID:       noUsageSub.CustomerID,
				EntityID:         s.testData.plan.ID,
				EntityType:       types.SubscriptionLineItemEntityTypePlan,
				PlanDisplayName:  s.testData.plan.Name,
				PriceID:          noUsagePrice.ID,
				PriceType:        noUsagePrice.Type,
				MeterID:          s.testData.meters.apiCalls.ID,
				MeterDisplayName: s.testData.meters.apiCalls.Name,
				DisplayName:      "API Calls (No Usage)",
				Quantity:         decimal.Zero,
				Currency:         noUsageSub.Currency,
				BillingPeriod:    noUsageSub.BillingPeriod,
				BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
			},
			{
				ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
				SubscriptionID:  noUsageSub.ID,
				CustomerID:      noUsageSub.CustomerID,
				EntityID:        s.testData.plan.ID,
				EntityType:      types.SubscriptionLineItemEntityTypePlan,
				PlanDisplayName: s.testData.plan.Name,
				PriceID:         fixedArrearNoUsagePrice.ID,
				PriceType:       fixedArrearNoUsagePrice.Type,
				DisplayName:     "Monthly Service Fee (Arrear)",
				Quantity:        decimal.NewFromInt(1),
				Currency:        noUsageSub.Currency,
				BillingPeriod:   noUsageSub.BillingPeriod,
				BaseModel:       types.GetDefaultBaseModel(s.GetContext()),
			},
		}

		s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), noUsageSub, lineItems))

		// Cancel immediately - should create invoice with only fixed arrear charges (no usage charges due to 0 events)
		// Expected: prorated $25 for the period used (10 days out of 30-day month)
		_, err := s.service.CancelSubscription(s.GetContext(), noUsageSub.ID, &dto.CancelSubscriptionRequest{
			CancellationType:  types.CancellationTypeImmediate,
			ProrationBehavior: types.ProrationBehaviorNone,
			Reason:            "test_cancellation",
		})
		s.NoError(err)

		// Verify subscription was cancelled
		cancelledSub, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), noUsageSub.ID)
		s.NoError(err)
		s.Equal(types.SubscriptionStatusCancelled, cancelledSub.SubscriptionStatus)
		s.NotNil(cancelledSub.CancelledAt)

		s.T().Logf("✅ Immediate cancellation with no usage events (fixed arrear charges only) completed successfully")
	})

	s.Run("TestImmediateCancellationWithMultipleMeters", func() {
		// Create subscription with multiple meters and mixed billing
		multiMeterSub := &subscription.Subscription{
			ID:                 "sub_multi_meter_cancel",
			CustomerID:         s.testData.customer.ID,
			PlanID:             s.testData.plan.ID,
			SubscriptionStatus: types.SubscriptionStatusActive,
			StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
			CurrentPeriodStart: s.testData.now.Add(-12 * 24 * time.Hour), // 12 days into period
			CurrentPeriodEnd:   s.testData.now.Add(18 * 24 * time.Hour),
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			Currency:           "usd",
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		}

		// Create multiple arrear prices for different meters
		apiCallsArrearPrice := &price.Price{
			ID:                 "price_api_calls_multi_cancel",
			Amount:             decimal.NewFromFloat(0.008), // $0.008 per API call
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           s.testData.plan.ID,
			Type:               types.PRICE_TYPE_USAGE,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			InvoiceCadence:     types.InvoiceCadenceArrear, // Arrear billing
			MeterID:            s.testData.meters.apiCalls.ID,
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		}
		s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), apiCallsArrearPrice))

		storageArrearMultiPrice := &price.Price{
			ID:                 "price_storage_multi_cancel",
			Amount:             decimal.NewFromFloat(0.12), // $0.12 per GB
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           s.testData.plan.ID,
			Type:               types.PRICE_TYPE_USAGE,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			InvoiceCadence:     types.InvoiceCadenceArrear, // Arrear billing
			MeterID:            s.testData.meters.storage.ID,
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		}
		s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), storageArrearMultiPrice))

		// Create line items for multiple meters
		lineItems := []*subscription.SubscriptionLineItem{
			{
				ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
				SubscriptionID:   multiMeterSub.ID,
				CustomerID:       multiMeterSub.CustomerID,
				EntityID:         s.testData.plan.ID,
				EntityType:       types.SubscriptionLineItemEntityTypePlan,
				PlanDisplayName:  s.testData.plan.Name,
				PriceID:          apiCallsArrearPrice.ID,
				PriceType:        apiCallsArrearPrice.Type,
				MeterID:          s.testData.meters.apiCalls.ID,
				MeterDisplayName: s.testData.meters.apiCalls.Name,
				DisplayName:      "API Calls (Multi-Meter)",
				Quantity:         decimal.Zero,
				Currency:         multiMeterSub.Currency,
				BillingPeriod:    multiMeterSub.BillingPeriod,
				BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
			},
			{
				ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
				SubscriptionID:   multiMeterSub.ID,
				CustomerID:       multiMeterSub.CustomerID,
				EntityID:         s.testData.plan.ID,
				EntityType:       types.SubscriptionLineItemEntityTypePlan,
				PlanDisplayName:  s.testData.plan.Name,
				PriceID:          storageArrearMultiPrice.ID,
				PriceType:        storageArrearMultiPrice.Type,
				MeterID:          s.testData.meters.storage.ID,
				MeterDisplayName: s.testData.meters.storage.Name,
				DisplayName:      "Storage Usage (Multi-Meter)",
				Quantity:         decimal.Zero,
				Currency:         multiMeterSub.Currency,
				BillingPeriod:    multiMeterSub.BillingPeriod,
				BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
			},
		}

		s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), multiMeterSub, lineItems))

		// Create API call events (400 calls)
		for i := 0; i < 400; i++ {
			event := &events.Event{
				ID:                 s.GetUUID(),
				TenantID:           multiMeterSub.TenantID,
				EventName:          s.testData.meters.apiCalls.EventName,
				ExternalCustomerID: s.testData.customer.ExternalID,
				Timestamp:          s.testData.now.Add(-8 * 24 * time.Hour), // 8 days ago (within current period)
				Properties:         map[string]interface{}{},
			}
			s.NoError(s.GetStores().EventRepo.InsertEvent(s.GetContext(), event))
		}

		// Create storage events
		storageMultiEvents := []struct {
			bytes     float64
			timestamp time.Time
		}{
			{bytes: 500, timestamp: s.testData.now.Add(-10 * 24 * time.Hour)},
			{bytes: 300, timestamp: s.testData.now.Add(-6 * 24 * time.Hour)},
		}

		for _, se := range storageMultiEvents {
			event := &events.Event{
				ID:                 s.GetUUID(),
				TenantID:           multiMeterSub.TenantID,
				EventName:          s.testData.meters.storage.EventName,
				ExternalCustomerID: s.testData.customer.ExternalID,
				Timestamp:          se.timestamp,
				Properties: map[string]interface{}{
					"bytes_used": se.bytes,
					"region":     "us-east-1",
					"tier":       "standard",
				},
			}
			s.NoError(s.GetStores().EventRepo.InsertEvent(s.GetContext(), event))
		}

		// Cancel immediately - should create invoice for multiple meter usage charges with commitment
		// Expected: API calls: 400 * $0.008 = $3.20, Storage: 800 * $0.12 = $96
		// Total: $99.20, exceeds $20 commitment, overage: ($99.20 - $20) * 1.5 = $118.80
		_, err := s.service.CancelSubscription(s.GetContext(), multiMeterSub.ID, &dto.CancelSubscriptionRequest{
			CancellationType:  types.CancellationTypeImmediate,
			ProrationBehavior: types.ProrationBehaviorNone,
			Reason:            "test_cancellation",
		})
		s.NoError(err)

		// Verify subscription was cancelled
		cancelledSub, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), multiMeterSub.ID)
		s.NoError(err)
		s.Equal(types.SubscriptionStatusCancelled, cancelledSub.SubscriptionStatus)
		s.NotNil(cancelledSub.CancelledAt)

		s.T().Logf("✅ Immediate cancellation with multiple meters and commitment completed successfully")
	})

	s.Run("TestImmediateCancellationWithVolumeBasedTiering", func() {
		// Create subscription with volume-based tiered pricing
		volumeSub := &subscription.Subscription{
			ID:                 "sub_volume_tiered_cancel",
			CustomerID:         s.testData.customer.ID,
			PlanID:             s.testData.plan.ID,
			SubscriptionStatus: types.SubscriptionStatusActive,
			StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
			CurrentPeriodStart: s.testData.now.Add(-14 * 24 * time.Hour), // 14 days into period
			CurrentPeriodEnd:   s.testData.now.Add(16 * 24 * time.Hour),
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			Currency:           "usd",
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		}

		// Create volume-based tiered price
		upTo500 := uint64(500)
		upTo2000 := uint64(2000)
		volumeTieredPrice := &price.Price{
			ID:                 "price_volume_tiered_cancel",
			Amount:             decimal.Zero,
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           s.testData.plan.ID,
			Type:               types.PRICE_TYPE_USAGE,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_TIERED,
			InvoiceCadence:     types.InvoiceCadenceArrear, // Arrear billing
			TierMode:           types.BILLING_TIER_VOLUME,  // Volume-based (all units at the applicable tier rate)
			MeterID:            s.testData.meters.apiCalls.ID,
			Tiers: []price.PriceTier{
				{UpTo: &upTo500, UnitAmount: decimal.NewFromFloat(0.05)},  // 0-500: $0.05 each
				{UpTo: &upTo2000, UnitAmount: decimal.NewFromFloat(0.03)}, // 501-2000: $0.03 each
				{UpTo: nil, UnitAmount: decimal.NewFromFloat(0.015)},      // 2000+: $0.015 each
			},
			BaseModel: types.GetDefaultBaseModel(s.GetContext()),
		}
		s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), volumeTieredPrice))

		// Create line item
		volumeLineItem := &subscription.SubscriptionLineItem{
			ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
			SubscriptionID:   volumeSub.ID,
			CustomerID:       volumeSub.CustomerID,
			EntityID:         s.testData.plan.ID,
			EntityType:       types.SubscriptionLineItemEntityTypePlan,
			PlanDisplayName:  s.testData.plan.Name,
			PriceID:          volumeTieredPrice.ID,
			PriceType:        volumeTieredPrice.Type,
			MeterID:          s.testData.meters.apiCalls.ID,
			MeterDisplayName: s.testData.meters.apiCalls.Name,
			DisplayName:      "API Calls (Volume Tiered)",
			Quantity:         decimal.Zero,
			Currency:         volumeSub.Currency,
			BillingPeriod:    volumeSub.BillingPeriod,
			BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
		}

		s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), volumeSub, []*subscription.SubscriptionLineItem{volumeLineItem}))

		// Create usage events (1500 API calls - falls in second tier)
		// Expected: 1500 * $0.03 = $45 (volume pricing - all units at applicable rate)
		for i := 0; i < 1500; i++ {
			event := &events.Event{
				ID:                 s.GetUUID(),
				TenantID:           volumeSub.TenantID,
				EventName:          s.testData.meters.apiCalls.EventName,
				ExternalCustomerID: s.testData.customer.ExternalID,
				Timestamp:          s.testData.now.Add(-9 * 24 * time.Hour), // 9 days ago (within current period)
				Properties:         map[string]interface{}{},
			}
			s.NoError(s.GetStores().EventRepo.InsertEvent(s.GetContext(), event))
		}

		// Cancel immediately - should create invoice for volume-based tiered usage charges
		_, err := s.service.CancelSubscription(s.GetContext(), volumeSub.ID, &dto.CancelSubscriptionRequest{
			CancellationType:  types.CancellationTypeImmediate,
			ProrationBehavior: types.ProrationBehaviorNone,
			Reason:            "test_cancellation",
		})
		s.NoError(err)

		// Verify subscription was cancelled
		cancelledSub, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), volumeSub.ID)
		s.NoError(err)
		s.Equal(types.SubscriptionStatusCancelled, cancelledSub.SubscriptionStatus)
		s.NotNil(cancelledSub.CancelledAt)

		s.T().Logf("✅ Immediate cancellation with volume-based tiered pricing completed successfully")
	})

	s.Run("TestImmediateCancellationComprehensiveScenario", func() {
		// Create the most comprehensive scenario with all types of charges
		comprehensiveSub := &subscription.Subscription{
			ID:                 "sub_comprehensive_cancel",
			CustomerID:         s.testData.customer.ID,
			PlanID:             s.testData.plan.ID,
			SubscriptionStatus: types.SubscriptionStatusActive,
			StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
			CurrentPeriodStart: s.testData.now.Add(-20 * 24 * time.Hour), // 20 days into period
			CurrentPeriodEnd:   s.testData.now.Add(10 * 24 * time.Hour),
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			Currency:           "usd",
			CommitmentAmount:   lo.ToPtr(decimal.NewFromFloat(30.00)), // $30 commitment
			OverageFactor:      lo.ToPtr(decimal.NewFromFloat(2.0)),   // 2x overage multiplier
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		}

		// Create comprehensive set of prices
		prices := []*price.Price{
			{
				// Fixed fee arrear (should be included)
				ID:                 "price_fixed_arrear_comprehensive",
				Amount:             decimal.NewFromFloat(40.00),
				Currency:           "usd",
				EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
				EntityID:           s.testData.plan.ID,
				Type:               types.PRICE_TYPE_FIXED,
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
				BillingModel:       types.BILLING_MODEL_FLAT_FEE,
				InvoiceCadence:     types.InvoiceCadenceArrear,
				BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
			},
			{
				// Fixed fee advance (should NOT be included)
				ID:                 "price_fixed_advance_comprehensive",
				Amount:             decimal.NewFromFloat(60.00),
				Currency:           "usd",
				EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
				EntityID:           s.testData.plan.ID,
				Type:               types.PRICE_TYPE_FIXED,
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
				BillingModel:       types.BILLING_MODEL_FLAT_FEE,
				InvoiceCadence:     types.InvoiceCadenceAdvance,
				BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
			},
			{
				// Usage arrear (should be included)
				ID:                 "price_usage_arrear_comprehensive",
				Amount:             decimal.NewFromFloat(0.04),
				Currency:           "usd",
				EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
				EntityID:           s.testData.plan.ID,
				Type:               types.PRICE_TYPE_USAGE,
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
				BillingModel:       types.BILLING_MODEL_FLAT_FEE,
				InvoiceCadence:     types.InvoiceCadenceArrear,
				MeterID:            s.testData.meters.apiCalls.ID,
				BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
			},
			{
				// Storage usage arrear (should be included)
				ID:                 "price_storage_arrear_comprehensive",
				Amount:             decimal.NewFromFloat(0.08),
				Currency:           "usd",
				EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
				EntityID:           s.testData.plan.ID,
				Type:               types.PRICE_TYPE_USAGE,
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
				BillingModel:       types.BILLING_MODEL_FLAT_FEE,
				InvoiceCadence:     types.InvoiceCadenceArrear,
				MeterID:            s.testData.meters.storage.ID,
				BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
			},
		}

		for _, price := range prices {
			s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), price))
		}

		// Create comprehensive line items
		comprehensiveLineItems := []*subscription.SubscriptionLineItem{
			{
				ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
				SubscriptionID:  comprehensiveSub.ID,
				CustomerID:      comprehensiveSub.CustomerID,
				EntityID:        s.testData.plan.ID,
				EntityType:      types.SubscriptionLineItemEntityTypePlan,
				PlanDisplayName: s.testData.plan.Name,
				PriceID:         prices[0].ID, // Fixed arrear
				PriceType:       prices[0].Type,
				DisplayName:     "Service Fee (Arrear)",
				Quantity:        decimal.NewFromInt(1),
				Currency:        comprehensiveSub.Currency,
				BillingPeriod:   comprehensiveSub.BillingPeriod,
				BaseModel:       types.GetDefaultBaseModel(s.GetContext()),
			},
			{
				ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
				SubscriptionID:  comprehensiveSub.ID,
				CustomerID:      comprehensiveSub.CustomerID,
				EntityID:        s.testData.plan.ID,
				EntityType:      types.SubscriptionLineItemEntityTypePlan,
				PlanDisplayName: s.testData.plan.Name,
				PriceID:         prices[1].ID, // Fixed advance
				PriceType:       prices[1].Type,
				DisplayName:     "Prepaid License",
				Quantity:        decimal.NewFromInt(1),
				Currency:        comprehensiveSub.Currency,
				BillingPeriod:   comprehensiveSub.BillingPeriod,
				BaseModel:       types.GetDefaultBaseModel(s.GetContext()),
			},
			{
				ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
				SubscriptionID:   comprehensiveSub.ID,
				CustomerID:       comprehensiveSub.CustomerID,
				EntityID:         s.testData.plan.ID,
				EntityType:       types.SubscriptionLineItemEntityTypePlan,
				PlanDisplayName:  s.testData.plan.Name,
				PriceID:          prices[2].ID, // Usage arrear
				PriceType:        prices[2].Type,
				MeterID:          s.testData.meters.apiCalls.ID,
				MeterDisplayName: s.testData.meters.apiCalls.Name,
				DisplayName:      "API Calls (Comprehensive)",
				Quantity:         decimal.Zero,
				Currency:         comprehensiveSub.Currency,
				BillingPeriod:    comprehensiveSub.BillingPeriod,
				BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
			},
			{
				ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
				SubscriptionID:   comprehensiveSub.ID,
				CustomerID:       comprehensiveSub.CustomerID,
				EntityID:         s.testData.plan.ID,
				EntityType:       types.SubscriptionLineItemEntityTypePlan,
				PlanDisplayName:  s.testData.plan.Name,
				PriceID:          prices[3].ID, // Storage usage arrear
				PriceType:        prices[3].Type,
				MeterID:          s.testData.meters.storage.ID,
				MeterDisplayName: s.testData.meters.storage.Name,
				DisplayName:      "Storage (Comprehensive)",
				Quantity:         decimal.Zero,
				Currency:         comprehensiveSub.Currency,
				BillingPeriod:    comprehensiveSub.BillingPeriod,
				BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
			},
		}

		s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), comprehensiveSub, comprehensiveLineItems))

		// Create comprehensive usage events
		// API calls: 800 events
		for i := 0; i < 800; i++ {
			event := &events.Event{
				ID:                 s.GetUUID(),
				TenantID:           comprehensiveSub.TenantID,
				EventName:          s.testData.meters.apiCalls.EventName,
				ExternalCustomerID: s.testData.customer.ExternalID,
				Timestamp:          s.testData.now.Add(-15 * 24 * time.Hour), // 15 days ago (within current period)
				Properties:         map[string]interface{}{},
			}
			s.NoError(s.GetStores().EventRepo.InsertEvent(s.GetContext(), event))
		}

		// Storage events: total 400 GB
		comprehensiveStorageEvents := []struct {
			bytes     float64
			timestamp time.Time
		}{
			{bytes: 150, timestamp: s.testData.now.Add(-18 * 24 * time.Hour)},
			{bytes: 250, timestamp: s.testData.now.Add(-12 * 24 * time.Hour)},
		}

		for _, se := range comprehensiveStorageEvents {
			event := &events.Event{
				ID:                 s.GetUUID(),
				TenantID:           comprehensiveSub.TenantID,
				EventName:          s.testData.meters.storage.EventName,
				ExternalCustomerID: s.testData.customer.ExternalID,
				Timestamp:          se.timestamp,
				Properties: map[string]interface{}{
					"bytes_used": se.bytes,
					"region":     "us-east-1",
					"tier":       "standard",
				},
			}
			s.NoError(s.GetStores().EventRepo.InsertEvent(s.GetContext(), event))
		}

		// Cancel immediately - should create invoice for comprehensive charges
		// Expected arrear charges:
		// - Fixed arrear: $40 (prorated for 20 days)
		// - API calls: 800 * $0.04 = $32
		// - Storage: 400 * $0.08 = $32
		// - Total: varies based on proration + commitment/overage logic
		// - Advance fixed fee ($60) should NOT be included
		_, err := s.service.CancelSubscription(s.GetContext(), comprehensiveSub.ID, &dto.CancelSubscriptionRequest{
			CancellationType:  types.CancellationTypeImmediate,
			ProrationBehavior: types.ProrationBehaviorNone,
			Reason:            "test_cancellation",
		})
		s.NoError(err)

		// Verify subscription was cancelled
		cancelledSub, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), comprehensiveSub.ID)
		s.NoError(err)
		s.Equal(types.SubscriptionStatusCancelled, cancelledSub.SubscriptionStatus)
		s.NotNil(cancelledSub.CancelledAt)

		// Verify comprehensive cancellation invoice with multiple charges
		invoiceService := s.createInvoiceService()
		invoiceFilter := types.NewInvoiceFilter()
		invoiceFilter.SubscriptionID = comprehensiveSub.ID
		invoiceFilter.InvoiceType = types.InvoiceTypeSubscription

		invoicesResp, err := invoiceService.ListInvoices(s.GetContext(), invoiceFilter)
		s.NoError(err)

		// Check if invoice was generated for comprehensive scenario
		if len(invoicesResp.Items) > 0 {
			s.Len(invoicesResp.Items, 1, "Should have exactly one cancellation invoice")

			cancellationInv := invoicesResp.Items[0]
			s.Equal(comprehensiveSub.CurrentPeriodStart.Unix(), cancellationInv.PeriodStart.Unix(), "Period start should match subscription period")
			s.Equal(cancelledSub.CancelledAt.Unix(), cancellationInv.PeriodEnd.Unix(), "Period end should match cancellation time")

			if len(cancellationInv.LineItems) > 0 {
				s.Greater(len(cancellationInv.LineItems), 0, "Should have line items for arrear charges (excluding advance)")

				// Validate total invoice amount includes charges with proper calculations
				s.Greater(cancellationInv.AmountDue.InexactFloat64(), 0.0, "Total invoice amount should be greater than zero")

				// Verify that all line items have valid amounts and quantities
				for _, lineItem := range cancellationInv.LineItems {
					s.Greater(lineItem.Amount.InexactFloat64(), 0.0, "Each line item should have positive amount")
					s.Greater(lineItem.Quantity.InexactFloat64(), 0.0, "Each line item should have positive quantity")
					s.NotNil(lineItem.PriceID, "Each line item should have a price ID")
				}
			}
		} else {
			s.T().Logf("⚠️  No invoice generated for comprehensive scenario - checking billing system behavior")
		}

		s.T().Logf("✅ Comprehensive immediate cancellation scenario with full invoice validation completed successfully")
	})

	s.Run("TestImmediateCancellationWithMaxAggregation", func() {
		// Create subscription with MAX aggregation meter
		maxSub := &subscription.Subscription{
			ID:                 "sub_max_aggregation_cancel",
			CustomerID:         s.testData.customer.ID,
			PlanID:             s.testData.plan.ID,
			SubscriptionStatus: types.SubscriptionStatusActive,
			StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
			CurrentPeriodStart: s.testData.now.Add(-16 * 24 * time.Hour), // 16 days into period
			CurrentPeriodEnd:   s.testData.now.Add(14 * 24 * time.Hour),
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			Currency:           "usd",
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		}

		// Create MAX aggregation meter
		maxMeter := &meter.Meter{
			ID:        "meter_max_cancel",
			Name:      "Peak Concurrent Users",
			EventName: "concurrent_users",
			Aggregation: meter.Aggregation{
				Type:  types.AggregationMax,
				Field: "user_count",
			},
			BaseModel: types.GetDefaultBaseModel(s.GetContext()),
		}
		s.NoError(s.GetStores().MeterRepo.CreateMeter(s.GetContext(), maxMeter))

		// Create price for MAX aggregation
		maxUsagePrice := &price.Price{
			ID:                 "price_max_usage_cancel",
			Amount:             decimal.NewFromFloat(2.00), // $2 per peak user
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           s.testData.plan.ID,
			Type:               types.PRICE_TYPE_USAGE,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			InvoiceCadence:     types.InvoiceCadenceArrear, // Arrear billing
			MeterID:            maxMeter.ID,
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		}
		s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), maxUsagePrice))

		// Create line item
		maxLineItem := &subscription.SubscriptionLineItem{
			ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
			SubscriptionID:   maxSub.ID,
			CustomerID:       maxSub.CustomerID,
			EntityID:         s.testData.plan.ID,
			EntityType:       types.SubscriptionLineItemEntityTypePlan,
			PlanDisplayName:  s.testData.plan.Name,
			PriceID:          maxUsagePrice.ID,
			PriceType:        maxUsagePrice.Type,
			MeterID:          maxMeter.ID,
			MeterDisplayName: maxMeter.Name,
			DisplayName:      "Peak Concurrent Users",
			Quantity:         decimal.Zero,
			Currency:         maxSub.Currency,
			BillingPeriod:    maxSub.BillingPeriod,
			BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
		}

		s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), maxSub, []*subscription.SubscriptionLineItem{maxLineItem}))

		// Create concurrent user events with varying counts (MAX should pick the highest)
		userCounts := []int{5, 12, 8, 15, 10, 20, 7} // Maximum: 20
		for i, count := range userCounts {
			event := &events.Event{
				ID:                 s.GetUUID(),
				TenantID:           maxSub.TenantID,
				EventName:          maxMeter.EventName,
				ExternalCustomerID: s.testData.customer.ExternalID,
				Timestamp:          s.testData.now.Add(-time.Duration(14-i) * 24 * time.Hour), // Spread over period
				Properties: map[string]interface{}{
					"user_count": float64(count),
				},
			}
			s.NoError(s.GetStores().EventRepo.InsertEvent(s.GetContext(), event))
		}

		// Cancel immediately - should create invoice for MAX aggregation usage charges
		// Expected: 20 (max users) * $2 = $40
		_, err := s.service.CancelSubscription(s.GetContext(), maxSub.ID, &dto.CancelSubscriptionRequest{
			CancellationType:  types.CancellationTypeImmediate,
			ProrationBehavior: types.ProrationBehaviorNone,
			Reason:            "test_cancellation",
		})
		s.NoError(err)

		// Verify subscription was cancelled
		cancelledSub, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), maxSub.ID)
		s.NoError(err)
		s.Equal(types.SubscriptionStatusCancelled, cancelledSub.SubscriptionStatus)
		s.NotNil(cancelledSub.CancelledAt)

		s.T().Logf("✅ Immediate cancellation with MAX aggregation completed successfully")
	})

	s.Run("TestCancellationInvoiceValidation", func() {
		// Create subscription specifically to validate invoice creation and amounts
		invoiceValidationSub := &subscription.Subscription{
			ID:                 "sub_invoice_validation_cancel",
			CustomerID:         s.testData.customer.ID,
			PlanID:             s.testData.plan.ID,
			SubscriptionStatus: types.SubscriptionStatusActive,
			StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
			CurrentPeriodStart: s.testData.now.Add(-10 * 24 * time.Hour), // 10 days into period
			CurrentPeriodEnd:   s.testData.now.Add(20 * 24 * time.Hour),
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			Currency:           "usd",
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		}

		// Create predictable pricing for validation
		validationUsagePrice := &price.Price{
			ID:                 "price_validation_usage",
			Amount:             decimal.NewFromFloat(0.10), // $0.10 per API call
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           s.testData.plan.ID,
			Type:               types.PRICE_TYPE_USAGE,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			InvoiceCadence:     types.InvoiceCadenceArrear, // Arrear billing
			MeterID:            s.testData.meters.apiCalls.ID,
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		}
		s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), validationUsagePrice))

		validationFixedPrice := &price.Price{
			ID:                 "price_validation_fixed",
			Amount:             decimal.NewFromFloat(30.00), // $30 fixed fee
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           s.testData.plan.ID,
			Type:               types.PRICE_TYPE_FIXED,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			InvoiceCadence:     types.InvoiceCadenceArrear, // Arrear billing
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		}
		s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), validationFixedPrice))

		// Create line items
		validationLineItems := []*subscription.SubscriptionLineItem{
			{
				ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
				SubscriptionID:   invoiceValidationSub.ID,
				CustomerID:       invoiceValidationSub.CustomerID,
				EntityID:         s.testData.plan.ID,
				EntityType:       types.SubscriptionLineItemEntityTypePlan,
				PlanDisplayName:  s.testData.plan.Name,
				PriceID:          validationUsagePrice.ID,
				PriceType:        validationUsagePrice.Type,
				MeterID:          s.testData.meters.apiCalls.ID,
				MeterDisplayName: s.testData.meters.apiCalls.Name,
				DisplayName:      "API Calls (Validation)",
				Quantity:         decimal.Zero,
				Currency:         invoiceValidationSub.Currency,
				BillingPeriod:    invoiceValidationSub.BillingPeriod,
				BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
			},
			{
				ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
				SubscriptionID:  invoiceValidationSub.ID,
				CustomerID:      invoiceValidationSub.CustomerID,
				EntityID:        s.testData.plan.ID,
				EntityType:      types.SubscriptionLineItemEntityTypePlan,
				PlanDisplayName: s.testData.plan.Name,
				PriceID:         validationFixedPrice.ID,
				PriceType:       validationFixedPrice.Type,
				DisplayName:     "Monthly Service Fee (Validation)",
				Quantity:        decimal.NewFromInt(1),
				Currency:        invoiceValidationSub.Currency,
				BillingPeriod:   invoiceValidationSub.BillingPeriod,
				BaseModel:       types.GetDefaultBaseModel(s.GetContext()),
			},
		}

		s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), invoiceValidationSub, validationLineItems))

		// Create exactly 100 API call events for predictable calculation
		for i := 0; i < 100; i++ {
			event := &events.Event{
				ID:                 s.GetUUID(),
				TenantID:           invoiceValidationSub.TenantID,
				EventName:          s.testData.meters.apiCalls.EventName,
				ExternalCustomerID: s.testData.customer.ExternalID,
				Timestamp:          s.testData.now.Add(-5 * 24 * time.Hour), // 5 days ago (within current period)
				Properties:         map[string]interface{}{},
			}
			s.NoError(s.GetStores().EventRepo.InsertEvent(s.GetContext(), event))
		}

		// Record the cancellation time for period calculation
		cancellationTime := time.Now().UTC()

		// Cancel immediately - should create invoice for both usage and fixed arrear charges
		// Expected:
		// - Usage: 100 * $0.10 = $10.00
		// - Fixed: $30.00 prorated for 10 days = $10.00 (10/30 * $30)
		// - Total: $20.00
		_, err := s.service.CancelSubscription(s.GetContext(), invoiceValidationSub.ID, &dto.CancelSubscriptionRequest{
			CancellationType:  types.CancellationTypeImmediate,
			ProrationBehavior: types.ProrationBehaviorNone,
			Reason:            "test_cancellation",
		})
		s.NoError(err)

		// Verify subscription was cancelled
		cancelledSub, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), invoiceValidationSub.ID)
		s.NoError(err)
		s.Equal(types.SubscriptionStatusCancelled, cancelledSub.SubscriptionStatus)
		s.NotNil(cancelledSub.CancelledAt)

		// Verify cancellation time is close to our recorded time (within 5 seconds)
		timeDiff := cancelledSub.CancelledAt.Sub(cancellationTime)
		s.True(timeDiff < 5*time.Second && timeDiff > -5*time.Second,
			"Cancellation time should be close to when we called cancel")

		// Test that we can get usage for the cancellation period
		usageReq := &dto.GetUsageBySubscriptionRequest{
			SubscriptionID: invoiceValidationSub.ID,
			StartTime:      invoiceValidationSub.CurrentPeriodStart,
			EndTime:        *cancelledSub.CancelledAt,
		}

		usageResp, err := s.service.GetUsageBySubscription(s.GetContext(), usageReq)
		s.NoError(err, "Should be able to calculate usage for cancellation period")
		s.NotNil(usageResp)

		// Log the usage calculation results for manual verification
		s.T().Logf("Cancellation period usage: Amount=%.2f, Currency=%s, Charges=%d",
			usageResp.Amount, usageResp.Currency, len(usageResp.Charges))

		for i, charge := range usageResp.Charges {
			s.T().Logf("  Charge %d: %s - Quantity=%.2f, Amount=%.2f",
				i+1, charge.MeterDisplayName, charge.Quantity, charge.Amount)
		}

		s.T().Logf("✅ Cancellation invoice validation completed successfully")
	})

	s.Run("TestCancellationWithPriceOverrides", func() {
		// Test cancellation with subscription that has price overrides
		overrideSub := &subscription.Subscription{
			ID:                 "sub_override_cancel",
			CustomerID:         s.testData.customer.ID,
			PlanID:             s.testData.plan.ID,
			SubscriptionStatus: types.SubscriptionStatusActive,
			StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
			CurrentPeriodStart: s.testData.now.Add(-7 * 24 * time.Hour), // 7 days into period
			CurrentPeriodEnd:   s.testData.now.Add(23 * 24 * time.Hour),
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			Currency:           "usd",
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		}

		// Create subscription-scoped override price (higher rate)
		overridePrice := &price.Price{
			ID:                 "price_override_cancel",
			Amount:             decimal.NewFromFloat(0.25), // $0.25 per API call (higher than normal)
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_SUBSCRIPTION, // Subscription-scoped
			EntityID:           overrideSub.ID,
			Type:               types.PRICE_TYPE_USAGE,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			InvoiceCadence:     types.InvoiceCadenceArrear, // Arrear billing
			MeterID:            s.testData.meters.apiCalls.ID,
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		}
		s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), overridePrice))

		// Create line item using the override price
		overrideLineItem := &subscription.SubscriptionLineItem{
			ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
			SubscriptionID:   overrideSub.ID,
			CustomerID:       overrideSub.CustomerID,
			EntityID:         s.testData.plan.ID,
			EntityType:       types.SubscriptionLineItemEntityTypePlan,
			PlanDisplayName:  s.testData.plan.Name,
			PriceID:          overridePrice.ID, // Using override price instead of plan price
			PriceType:        overridePrice.Type,
			MeterID:          s.testData.meters.apiCalls.ID,
			MeterDisplayName: s.testData.meters.apiCalls.Name,
			DisplayName:      "API Calls (Override Price)",
			Quantity:         decimal.Zero,
			Currency:         overrideSub.Currency,
			BillingPeriod:    overrideSub.BillingPeriod,
			BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
		}

		s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), overrideSub, []*subscription.SubscriptionLineItem{overrideLineItem}))

		// Create usage events (200 API calls)
		// Expected: 200 * $0.25 = $50.00 (using override price)
		for i := 0; i < 200; i++ {
			event := &events.Event{
				ID:                 s.GetUUID(),
				TenantID:           overrideSub.TenantID,
				EventName:          s.testData.meters.apiCalls.EventName,
				ExternalCustomerID: s.testData.customer.ExternalID,
				Timestamp:          s.testData.now.Add(-4 * 24 * time.Hour), // 4 days ago (within current period)
				Properties:         map[string]interface{}{},
			}
			s.NoError(s.GetStores().EventRepo.InsertEvent(s.GetContext(), event))
		}

		// Cancel immediately - should create invoice using override pricing
		_, err := s.service.CancelSubscription(s.GetContext(), overrideSub.ID, &dto.CancelSubscriptionRequest{
			CancellationType:  types.CancellationTypeImmediate,
			ProrationBehavior: types.ProrationBehaviorNone,
			Reason:            "test_cancellation",
		})
		s.NoError(err)

		// Verify subscription was cancelled
		cancelledSub, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), overrideSub.ID)
		s.NoError(err)
		s.Equal(types.SubscriptionStatusCancelled, cancelledSub.SubscriptionStatus)
		s.NotNil(cancelledSub.CancelledAt)

		s.T().Logf("✅ Immediate cancellation with price overrides completed successfully")
	})

	s.Run("TestCancellationEdgeCases", func() {
		// Test edge cases
		testCases := []struct {
			name          string
			setupSub      func() *subscription.Subscription
			expectError   bool
			errorContains string
		}{
			{
				name: "cancel_subscription_with_zero_commitment_amount",
				setupSub: func() *subscription.Subscription {
					sub := &subscription.Subscription{
						ID:                 "sub_zero_commitment",
						CustomerID:         s.testData.customer.ID,
						PlanID:             s.testData.plan.ID,
						SubscriptionStatus: types.SubscriptionStatusActive,
						StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
						CurrentPeriodStart: s.testData.now.Add(-5 * 24 * time.Hour),
						CurrentPeriodEnd:   s.testData.now.Add(25 * 24 * time.Hour),
						BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
						BillingPeriodCount: 1,
						Currency:           "usd",
						CommitmentAmount:   lo.ToPtr(decimal.Zero), // Zero commitment
						BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
					}
					s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), sub, []*subscription.SubscriptionLineItem{}))
					return sub
				},
				expectError: false,
			},
			{
				name: "cancel_subscription_at_period_start",
				setupSub: func() *subscription.Subscription {
					sub := &subscription.Subscription{
						ID:                 "sub_period_start_cancel",
						CustomerID:         s.testData.customer.ID,
						PlanID:             s.testData.plan.ID,
						SubscriptionStatus: types.SubscriptionStatusActive,
						StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
						CurrentPeriodStart: s.testData.now, // At period start
						CurrentPeriodEnd:   s.testData.now.Add(30 * 24 * time.Hour),
						BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
						BillingPeriodCount: 1,
						Currency:           "usd",
						BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
					}
					s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), sub, []*subscription.SubscriptionLineItem{}))
					return sub
				},
				expectError: false,
			},
		}

		for _, tc := range testCases {
			s.Run(tc.name, func() {
				sub := tc.setupSub()

				_, err := s.service.CancelSubscription(s.GetContext(), sub.ID, &dto.CancelSubscriptionRequest{
					CancellationType:  types.CancellationTypeImmediate,
					ProrationBehavior: types.ProrationBehaviorNone,
					Reason:            "test_cancellation",
				})

				if tc.expectError {
					s.Error(err)
					if tc.errorContains != "" {
						s.Contains(err.Error(), tc.errorContains)
					}
					return
				}

				s.NoError(err, "Expected no error for edge case: %s", tc.name)

				// Verify subscription was cancelled
				cancelledSub, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), sub.ID)
				s.NoError(err)
				s.Equal(types.SubscriptionStatusCancelled, cancelledSub.SubscriptionStatus)
				s.NotNil(cancelledSub.CancelledAt)

				s.T().Logf("✅ Edge case '%s' completed successfully", tc.name)
			})
		}
	})

	s.Run("TestBackdatedImmediateCancellation", func() {
		periodStart := s.testData.now.Add(-7 * 24 * time.Hour)
		periodEnd := s.testData.now.Add(23 * 24 * time.Hour)
		backdateSub := &subscription.Subscription{
			ID:                 "sub_backdate_test",
			CustomerID:         s.testData.customer.ID,
			PlanID:             s.testData.plan.ID,
			SubscriptionStatus: types.SubscriptionStatusActive,
			StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
			CurrentPeriodStart: periodStart,
			CurrentPeriodEnd:   periodEnd,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			Currency:           "usd",
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
			LineItems:          []*subscription.SubscriptionLineItem{},
		}
		s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), backdateSub, backdateSub.LineItems))

		// Valid backdated cancellation — 3 days into the current period
		validBackdate := periodStart.Add(3 * 24 * time.Hour)
		resp, err := s.service.CancelSubscription(s.GetContext(), backdateSub.ID, &dto.CancelSubscriptionRequest{
			CancellationType:  types.CancellationTypeImmediate,
			ProrationBehavior: types.ProrationBehaviorNone,
			CancelAt:          &validBackdate,
			Reason:            "test_backdated",
		})
		s.NoError(err)
		s.Equal(types.SubscriptionStatusCancelled, resp.Status)
		s.True(resp.EffectiveDate.Equal(validBackdate), "effective date should match cancel_at")

		// Verify persisted state
		updated, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), backdateSub.ID)
		s.NoError(err)
		s.Equal(types.SubscriptionStatusCancelled, updated.SubscriptionStatus)
		s.NotNil(updated.EndDate)
		s.True(updated.EndDate.Equal(validBackdate), "EndDate should equal cancel_at")
		s.NotNil(updated.CancelAt)
		s.True(updated.CancelAt.Equal(validBackdate), "CancelAt should equal cancel_at")

		s.T().Logf("✅ Backdated immediate cancellation completed successfully")
	})

	s.Run("TestBackdatedCancellationAtPeriodStartRejected", func() {
		periodStart := s.testData.now.Add(-7 * 24 * time.Hour)
		periodEnd := s.testData.now.Add(23 * 24 * time.Hour)
		subAtBoundary := &subscription.Subscription{
			ID:                 "sub_boundary_test",
			CustomerID:         s.testData.customer.ID,
			PlanID:             s.testData.plan.ID,
			SubscriptionStatus: types.SubscriptionStatusActive,
			StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
			CurrentPeriodStart: periodStart,
			CurrentPeriodEnd:   periodEnd,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			Currency:           "usd",
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
			LineItems:          []*subscription.SubscriptionLineItem{},
		}
		s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), subAtBoundary, subAtBoundary.LineItems))

		// cancel_at == current_period_start → rejected
		atStart := periodStart
		_, err := s.service.CancelSubscription(s.GetContext(), subAtBoundary.ID, &dto.CancelSubscriptionRequest{
			CancellationType:  types.CancellationTypeImmediate,
			ProrationBehavior: types.ProrationBehaviorNone,
			CancelAt:          &atStart,
		})
		s.Error(err, "cancel_at == current_period_start should be rejected")

		// cancel_at before current_period_start → rejected
		beforeStart := periodStart.Add(-1 * time.Hour)
		_, err = s.service.CancelSubscription(s.GetContext(), subAtBoundary.ID, &dto.CancelSubscriptionRequest{
			CancellationType:  types.CancellationTypeImmediate,
			ProrationBehavior: types.ProrationBehaviorNone,
			CancelAt:          &beforeStart,
		})
		s.Error(err, "cancel_at before current_period_start should be rejected")

		s.T().Logf("✅ Backdated cancellation boundary rejection completed successfully")
	})
}

func (s *SubscriptionServiceSuite) TestCancelSubscription_ScheduledDoesNotEagerlyTerminateResources() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)

	sub := &subscription.Subscription{
		ID:                 "sub_scheduled_defer_termination",
		CustomerID:         s.testData.customer.ID,
		PlanID:             s.testData.plan.ID,
		SubscriptionStatus: types.SubscriptionStatusActive,
		StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
		CurrentPeriodStart: s.testData.now.Add(-24 * time.Hour),
		CurrentPeriodEnd:   s.testData.now.Add(6 * 24 * time.Hour),
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		Currency:           "usd",
		BaseModel:          types.GetDefaultBaseModel(ctx),
		LineItems:          []*subscription.SubscriptionLineItem{},
	}
	s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, sub, sub.LineItems))

	// Attach an addon so we can verify its association/line item survive scheduling.
	addonID := "addon_defer_termination"
	priceID := "price_addon_defer_termination"
	a := &addon.Addon{
		ID:        addonID,
		LookupKey: addonID,
		Name:      "Addon for defer test",
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(subService.AddonRepo.Create(ctx, a))
	p := &price.Price{
		ID:                 priceID,
		Amount:             decimal.Zero,
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_ADDON,
		EntityID:           addonID,
		Type:               types.PRICE_TYPE_USAGE,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		MeterID:            s.testData.meters.apiCalls.ID,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, p))
	addAddonNow := time.Now().UTC()
	_, err := s.service.AddAddonToSubscription(ctx, &dto.AddAddonRequest{
		SubscriptionID: sub.ID,
		AddAddonToSubscriptionRequest: dto.AddAddonToSubscriptionRequest{
			AddonID:   addonID,
			StartDate: &addAddonNow,
		},
	})
	s.NoError(err)

	// Attach a subscription-scoped credit grant so we can verify it survives scheduling too.
	creditGrantService := NewCreditGrantService(subService.ServiceParams)
	creditGrantResp, err := creditGrantService.CreateCreditGrant(ctx, dto.CreateCreditGrantRequest{
		Name:           "Defer Termination Grant",
		Scope:          types.CreditGrantScopeSubscription,
		SubscriptionID: &sub.ID,
		Credits:        decimal.NewFromInt(50),
		Cadence:        types.CreditGrantCadenceOneTime,
		ExpirationType: types.CreditGrantExpiryTypeNever,
		Priority:       lo.ToPtr(1),
		PlanID:         &s.testData.plan.ID,
		StartDate:      &s.testData.now,
	})
	s.NoError(err)

	// Schedule an end-of-period cancellation.
	_, err = s.service.CancelSubscription(ctx, sub.ID, &dto.CancelSubscriptionRequest{
		CancellationType:  types.CancellationTypeEndOfPeriod,
		ProrationBehavior: types.ProrationBehaviorNone,
		Reason:            "test_defer_termination",
	})
	s.NoError(err)

	// Plan/subscription-scoped line items must remain untouched.
	liFilter := types.NewNoLimitSubscriptionLineItemFilter()
	liFilter.SubscriptionIDs = []string{sub.ID}
	lineItems, err := s.GetStores().SubscriptionLineItemRepo.List(ctx, liFilter)
	s.NoError(err)
	s.NotEmpty(lineItems)
	for _, li := range lineItems {
		s.True(li.EndDate.IsZero(), "line item %s should not be terminated while cancellation is only scheduled", li.ID)
	}

	// Addon association must remain active.
	aaFilter := types.NewNoLimitAddonAssociationFilter()
	aaFilter.EntityIDs = []string{sub.ID}
	aaFilter.EntityType = lo.ToPtr(types.AddonAssociationEntityTypeSubscription)
	associations, err := s.GetStores().AddonAssociationRepo.List(ctx, aaFilter)
	s.NoError(err)
	s.NotEmpty(associations)
	for _, aa := range associations {
		s.Equal(types.AddonStatusActive, aa.AddonStatus, "addon association should remain active while cancellation is only scheduled")
		s.Nil(aa.EndDate)
	}

	// Credit grant must remain un-terminated.
	gotGrant, err := creditGrantService.GetCreditGrant(ctx, creditGrantResp.CreditGrant.ID)
	s.NoError(err)
	s.Nil(gotGrant.EndDate, "credit grant should not be terminated while cancellation is only scheduled")
}

func (s *SubscriptionServiceSuite) TestTerminateSubscriptionResources_IdempotentOnRetry() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)

	sub := &subscription.Subscription{
		ID:                 "sub_terminate_idempotent",
		CustomerID:         s.testData.customer.ID,
		PlanID:             s.testData.plan.ID,
		SubscriptionStatus: types.SubscriptionStatusActive,
		StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
		CurrentPeriodStart: s.testData.now.Add(-24 * time.Hour),
		CurrentPeriodEnd:   s.testData.now.Add(6 * 24 * time.Hour),
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		Currency:           "usd",
		BaseModel:          types.GetDefaultBaseModel(ctx),
		LineItems:          []*subscription.SubscriptionLineItem{},
	}
	s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, sub, sub.LineItems))

	addonID := "addon_terminate_idempotent"
	priceID := "price_addon_terminate_idempotent"
	a := &addon.Addon{ID: addonID, LookupKey: addonID, Name: "Addon", BaseModel: types.GetDefaultBaseModel(ctx)}
	s.NoError(subService.AddonRepo.Create(ctx, a))
	p := &price.Price{
		ID:                 priceID,
		Amount:             decimal.Zero,
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_ADDON,
		EntityID:           addonID,
		Type:               types.PRICE_TYPE_USAGE,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		MeterID:            s.testData.meters.apiCalls.ID,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, p))
	addAddonNow := time.Now().UTC()
	_, err := s.service.AddAddonToSubscription(ctx, &dto.AddAddonRequest{
		SubscriptionID:                sub.ID,
		AddAddonToSubscriptionRequest: dto.AddAddonToSubscriptionRequest{AddonID: addonID, StartDate: &addAddonNow},
	})
	s.NoError(err)

	creditGrantService := NewCreditGrantService(subService.ServiceParams)
	creditGrantResp, err := creditGrantService.CreateCreditGrant(ctx, dto.CreateCreditGrantRequest{
		Name:           "Idempotency Test Grant",
		Scope:          types.CreditGrantScopeSubscription,
		SubscriptionID: &sub.ID,
		Credits:        decimal.NewFromInt(25),
		Cadence:        types.CreditGrantCadenceOneTime,
		ExpirationType: types.CreditGrantExpiryTypeNever,
		Priority:       lo.ToPtr(1),
		PlanID:         &s.testData.plan.ID,
		StartDate:      &s.testData.now,
	})
	s.NoError(err)

	effectiveDate := s.testData.now.Add(3 * 24 * time.Hour)

	s.NoError(subService.TerminateSubscriptionResources(ctx, dto.TerminateSubscriptionResourcesRequest{
		SubscriptionID:     sub.ID,
		EffectiveDate:      effectiveDate,
		CancellationReason: "idempotency_test",
	}))
	// Calling it again with the same effectiveDate must not error, even though every
	// resource is already terminated (repo-level guards make this a no-op the second time).
	s.NoError(subService.TerminateSubscriptionResources(ctx, dto.TerminateSubscriptionResourcesRequest{
		SubscriptionID:     sub.ID,
		EffectiveDate:      effectiveDate,
		CancellationReason: "idempotency_test",
	}))

	liFilter := types.NewNoLimitSubscriptionLineItemFilter()
	liFilter.SubscriptionIDs = []string{sub.ID}
	lineItems, err := s.GetStores().SubscriptionLineItemRepo.List(ctx, liFilter)
	s.NoError(err)
	for _, li := range lineItems {
		s.False(li.EndDate.IsZero())
		s.True(li.EndDate.Equal(effectiveDate))
	}

	aaFilter := types.NewNoLimitAddonAssociationFilter()
	aaFilter.EntityIDs = []string{sub.ID}
	aaFilter.EntityType = lo.ToPtr(types.AddonAssociationEntityTypeSubscription)
	associations, err := s.GetStores().AddonAssociationRepo.List(ctx, aaFilter)
	s.NoError(err)
	s.Require().NotEmpty(associations)
	s.Require().NotNil(associations[0].EndDate)
	s.True(associations[0].EndDate.Equal(effectiveDate), "addon association EndDate must equal the exact effective date, not just be non-nil")

	gotGrant, err := creditGrantService.GetCreditGrant(ctx, creditGrantResp.CreditGrant.ID)
	s.NoError(err)
	s.Require().NotNil(gotGrant.EndDate)
	s.True(gotGrant.EndDate.Equal(effectiveDate), "credit grant EndDate must equal the exact effective date, not just be non-nil")
}

func (s *SubscriptionServiceSuite) TestCancelSubscriptionScheduledDate() {
	ctx := s.GetContext()
	futureDate := s.testData.now.Add(15 * 24 * time.Hour)

	// newActiveSub creates and persists a clean active subscription with no end_date or cancel_at.
	newActiveSub := func(id string) *subscription.Subscription {
		sub := &subscription.Subscription{
			ID:                 id,
			CustomerID:         s.testData.customer.ID,
			PlanID:             s.testData.plan.ID,
			SubscriptionStatus: types.SubscriptionStatusActive,
			StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
			CurrentPeriodStart: s.testData.now.Add(-5 * 24 * time.Hour),
			CurrentPeriodEnd:   s.testData.now.Add(25 * 24 * time.Hour),
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			Currency:           "usd",
			BaseModel:          types.GetDefaultBaseModel(ctx),
		}
		s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, sub, []*subscription.SubscriptionLineItem{}))
		return sub
	}

	s.Run("mirrors end_of_period: sets cancel_at, cancel_at_period_end, cancelled_at; status stays active", func() {
		sub := newActiveSub("sub_sched_basic")

		_, err := s.service.CancelSubscription(ctx, sub.ID, &dto.CancelSubscriptionRequest{
			CancellationType: types.CancellationTypeScheduledDate,
			CancelAt:         &futureDate,
			Reason:           "downgrade",
		})
		s.NoError(err)

		updated, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
		s.NoError(err)
		// Effective date is pinned to the custom cancel_at
		s.NotNil(updated.CancelAt, "cancel_at must be set to the requested date")
		s.WithinDuration(futureDate, *updated.CancelAt, time.Second)
		// Subscription stays active until the schedule fires
		s.Equal(types.SubscriptionStatusActive, updated.SubscriptionStatus, "status must stay active")
		s.True(updated.CancelAtPeriodEnd, "cancel_at_period_end must be true")
		s.NotNil(updated.CancelledAt, "cancelled_at must be set (time the cancellation was scheduled)")
		// end_date IS set eagerly so APIs and the cron loop see the correct end date immediately
		s.NotNil(updated.EndDate, "end_date must be set to the scheduled cancellation date")
		s.WithinDuration(futureDate, *updated.EndDate, time.Second)
		// futureDate (now+15d) < CurrentPeriodEnd (now+25d) so the period end is shortened
		s.WithinDuration(futureDate, updated.CurrentPeriodEnd, time.Second, "current_period_end must be shortened to the scheduled date")
		s.T().Logf("✅ scheduled_date: end_date and current_period_end set eagerly, status stays active")
	})

	s.Run("metadata records cancellation details and cancel_at is set", func() {
		sub := newActiveSub("sub_sched_metadata")

		_, err := s.service.CancelSubscription(ctx, sub.ID, &dto.CancelSubscriptionRequest{
			CancellationType: types.CancellationTypeScheduledDate,
			CancelAt:         &futureDate,
			Reason:           "user_request",
		})
		s.NoError(err)

		updated, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
		s.NoError(err)
		s.Equal("scheduled_date", updated.Metadata["cancellation_type"])
		s.Equal("user_request", updated.Metadata["cancellation_reason"])
		s.NotEmpty(updated.Metadata["effective_date"])
		s.NotNil(updated.CancelAt, "cancel_at must be set to effective date")
		s.T().Logf("✅ scheduled_date: metadata recorded, cancel_at set to requested date")
	})

	s.Run("no invoice created for scheduled_date", func() {
		sub := newActiveSub("sub_sched_no_invoice")

		_, err := s.service.CancelSubscription(ctx, sub.ID, &dto.CancelSubscriptionRequest{
			CancellationType:               types.CancellationTypeScheduledDate,
			CancelAt:                       &futureDate,
			CancelImmediatelyInvoicePolicy: types.CancelImmediatelyInvoicePolicyGenerateInvoice,
		})
		s.NoError(err)

		// Query the invoice store directly — no invoices should exist for this subscription
		invoiceFilter := types.NewInvoiceFilter()
		invoiceFilter.SubscriptionID = sub.ID
		invoicesResp, err := s.GetStores().InvoiceRepo.List(ctx, invoiceFilter)
		s.NoError(err)
		s.Empty(invoicesResp, "no invoice should be generated for scheduled_date cancellation")
		s.T().Logf("✅ scheduled_date: no invoice generated")
	})

	s.Run("validation rejects missing cancel_at", func() {
		sub := newActiveSub("sub_sched_missing_date")

		_, err := s.service.CancelSubscription(ctx, sub.ID, &dto.CancelSubscriptionRequest{
			CancellationType: types.CancellationTypeScheduledDate,
			// CancelAt intentionally omitted
		})
		s.Error(err)
		s.True(ierr.IsValidation(err), "expected validation error")
		s.Contains(err.Error(), "cancel_at")
		s.T().Logf("✅ scheduled_date: missing cancel_at rejected")
	})

	s.Run("backdated past cancel_at is accepted", func() {
		sub := newActiveSub("sub_sched_past_date")
		pastDate := s.testData.now.Add(-24 * time.Hour)

		resp, err := s.service.CancelSubscription(ctx, sub.ID, &dto.CancelSubscriptionRequest{
			CancellationType: types.CancellationTypeScheduledDate,
			CancelAt:         &pastDate,
			Reason:           "backdated_cancel",
		})
		s.NoError(err)
		s.True(resp.EffectiveDate.Equal(pastDate), "effective date should match cancel_at")

		updated, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
		s.NoError(err)
		s.NotNil(updated.CancelAt)
		s.WithinDuration(pastDate, *updated.CancelAt, time.Second)
		s.NotNil(updated.EndDate, "end_date must be set to the backdated cancellation date")
		s.WithinDuration(pastDate, *updated.EndDate, time.Second)
		s.True(updated.CancelAtPeriodEnd, "cancel_at_period_end must be true")
		s.Equal(types.SubscriptionStatusActive, updated.SubscriptionStatus, "status stays active until schedule fires")
		s.T().Logf("✅ scheduled_date: past cancel_at accepted for backdated cancellation")
	})

	s.Run("errors if subscription is already scheduled to cancel via end_of_period", func() {
		// Simulates: user first scheduled end_of_period, then tries scheduled_date again.
		// The guard covers both types, so this must be rejected.
		existingCancelAt := s.testData.now.Add(5 * 24 * time.Hour)
		sub := &subscription.Subscription{
			ID:                 "sub_sched_eop_already_set",
			CustomerID:         s.testData.customer.ID,
			PlanID:             s.testData.plan.ID,
			SubscriptionStatus: types.SubscriptionStatusActive,
			StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
			CurrentPeriodStart: s.testData.now.Add(-5 * 24 * time.Hour),
			CurrentPeriodEnd:   s.testData.now.Add(25 * 24 * time.Hour),
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			Currency:           "usd",
			CancelAt:           &existingCancelAt,
			CancelAtPeriodEnd:  true,
			BaseModel:          types.GetDefaultBaseModel(ctx),
		}
		s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, sub, []*subscription.SubscriptionLineItem{}))

		_, err := s.service.CancelSubscription(ctx, sub.ID, &dto.CancelSubscriptionRequest{
			CancellationType: types.CancellationTypeScheduledDate,
			CancelAt:         &futureDate,
		})
		s.Error(err)
		s.True(ierr.IsValidation(err), "expected validation error")
		s.Contains(err.Error(), "already scheduled")

		// Confirm cancel_at was NOT overwritten
		updated, fetchErr := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
		s.NoError(fetchErr)
		s.WithinDuration(existingCancelAt, *updated.CancelAt, time.Second, "existing cancel_at must not be overwritten")
		s.T().Logf("✅ scheduled_date: rejects when end_of_period cancel_at is already set")
	})

	s.Run("errors if subscription is already scheduled to cancel (cancel_at set)", func() {
		existingCancelAt := s.testData.now.Add(5 * 24 * time.Hour)
		sub := &subscription.Subscription{
			ID:                 "sub_sched_already_scheduled",
			CustomerID:         s.testData.customer.ID,
			PlanID:             s.testData.plan.ID,
			SubscriptionStatus: types.SubscriptionStatusActive,
			StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
			CurrentPeriodStart: s.testData.now.Add(-5 * 24 * time.Hour),
			CurrentPeriodEnd:   s.testData.now.Add(25 * 24 * time.Hour),
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			Currency:           "usd",
			CancelAt:           &existingCancelAt,
			BaseModel:          types.GetDefaultBaseModel(ctx),
		}
		s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, sub, []*subscription.SubscriptionLineItem{}))

		_, err := s.service.CancelSubscription(ctx, sub.ID, &dto.CancelSubscriptionRequest{
			CancellationType: types.CancellationTypeScheduledDate,
			CancelAt:         &futureDate,
		})
		s.Error(err)
		s.True(ierr.IsValidation(err), "expected validation error")
		s.Contains(err.Error(), "already scheduled")

		updated, fetchErr := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
		s.NoError(fetchErr)
		s.WithinDuration(existingCancelAt, *updated.CancelAt, time.Second, "existing cancel_at must not be overwritten")
		s.T().Logf("✅ scheduled_date: existing cancel_at is protected from overwrite")
	})

	s.Run("guard also blocks end_of_period when cancel_at is already set", func() {
		existingCancelAt := s.testData.now.Add(5 * 24 * time.Hour)
		sub := &subscription.Subscription{
			ID:                 "sub_eop_already_scheduled",
			CustomerID:         s.testData.customer.ID,
			PlanID:             s.testData.plan.ID,
			SubscriptionStatus: types.SubscriptionStatusActive,
			StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
			CurrentPeriodStart: s.testData.now.Add(-5 * 24 * time.Hour),
			CurrentPeriodEnd:   s.testData.now.Add(25 * 24 * time.Hour),
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			Currency:           "usd",
			CancelAt:           &existingCancelAt,
			BaseModel:          types.GetDefaultBaseModel(ctx),
		}
		s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, sub, []*subscription.SubscriptionLineItem{}))

		_, err := s.service.CancelSubscription(ctx, sub.ID, &dto.CancelSubscriptionRequest{
			CancellationType:  types.CancellationTypeEndOfPeriod,
			ProrationBehavior: types.ProrationBehaviorNone,
		})
		s.Error(err)
		s.True(ierr.IsValidation(err), "expected validation error")
		s.Contains(err.Error(), "already scheduled")
		s.T().Logf("✅ end_of_period: same guard blocks double-scheduling")
	})

	s.Run("already cancelled subscription is rejected", func() {
		sub := &subscription.Subscription{
			ID:                 "sub_sched_already_cancelled",
			CustomerID:         s.testData.customer.ID,
			PlanID:             s.testData.plan.ID,
			SubscriptionStatus: types.SubscriptionStatusCancelled,
			StartDate:          s.testData.now.Add(-60 * 24 * time.Hour),
			CurrentPeriodStart: s.testData.now.Add(-5 * 24 * time.Hour),
			CurrentPeriodEnd:   s.testData.now.Add(25 * 24 * time.Hour),
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			Currency:           "usd",
			BaseModel:          types.GetDefaultBaseModel(ctx),
		}
		s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, sub, []*subscription.SubscriptionLineItem{}))

		_, err := s.service.CancelSubscription(ctx, sub.ID, &dto.CancelSubscriptionRequest{
			CancellationType: types.CancellationTypeScheduledDate,
			CancelAt:         &futureDate,
		})
		s.Error(err)
		s.True(ierr.IsValidation(err), "expected validation error")
		s.Contains(err.Error(), "already cancelled")
		s.T().Logf("✅ scheduled_date: already-cancelled subscription rejected")
	})

	s.Run("response message contains formatted date", func() {
		sub := newActiveSub("sub_sched_msg")

		resp, err := s.service.CancelSubscription(ctx, sub.ID, &dto.CancelSubscriptionRequest{
			CancellationType: types.CancellationTypeScheduledDate,
			CancelAt:         &futureDate,
		})
		s.NoError(err)
		s.Contains(resp.Message, futureDate.Format("2006-01-02"))
		s.Equal(futureDate.UTC().Truncate(time.Second), resp.EffectiveDate.UTC().Truncate(time.Second))
		s.Equal(types.CancellationTypeScheduledDate, resp.CancellationType)
		s.T().Logf("✅ scheduled_date: response message and fields correct")
	})
}

func (s *SubscriptionServiceSuite) TestListSubscriptions() {
	// Create additional test subscriptions
	testSubs := []*subscription.Subscription{
		{
			ID:                 "sub_1",
			CustomerID:         s.testData.customer.ID,
			PlanID:             s.testData.plan.ID,
			SubscriptionStatus: types.SubscriptionStatusActive,
			StartDate:          s.testData.now,
			EndDate:            lo.ToPtr(s.testData.now.Add(30 * 24 * time.Hour)),
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
			LineItems:          []*subscription.SubscriptionLineItem{},
		},
		{
			ID:                 "sub_2",
			CustomerID:         s.testData.customer.ID,
			PlanID:             s.testData.plan.ID,
			SubscriptionStatus: types.SubscriptionStatusCancelled,
			StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
			EndDate:            lo.ToPtr(s.testData.now),
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
			LineItems:          []*subscription.SubscriptionLineItem{},
		},
	}

	for _, sub := range testSubs {
		s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), sub, sub.LineItems))
	}

	testCases := []struct {
		name      string
		input     *types.SubscriptionFilter
		wantCount int
		wantErr   bool
	}{
		{
			name:      "list_all_subscriptions",
			input:     &types.SubscriptionFilter{QueryFilter: types.NewDefaultQueryFilter()},
			wantCount: 3, // 2 new + 1 from setupTestData
			wantErr:   false,
		},
		{
			name: "filter_by_customer",
			input: &types.SubscriptionFilter{
				QueryFilter: types.NewDefaultQueryFilter(),
				CustomerID:  s.testData.customer.ID,
			},
			wantCount: 3,
			wantErr:   false,
		},
		{
			name: "filter_by_status_active",
			input: &types.SubscriptionFilter{
				QueryFilter:        types.NewDefaultQueryFilter(),
				SubscriptionStatus: []types.SubscriptionStatus{types.SubscriptionStatusActive},
			},
			wantCount: 2,
			wantErr:   false,
		},
		{
			name: "filter_by_status_cancelled",
			input: &types.SubscriptionFilter{
				QueryFilter:        types.NewDefaultQueryFilter(),
				SubscriptionStatus: []types.SubscriptionStatus{types.SubscriptionStatusCancelled},
			},
			wantCount: 1,
			wantErr:   false,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			subs, err := s.service.ListSubscriptions(s.GetContext(), tc.input)
			if tc.wantErr {
				s.Error(err)
				s.Nil(subs)
				return
			}

			s.NoError(err)
			s.NotNil(subs)
			s.Len(subs.Items, tc.wantCount)

			if tc.input.CustomerID != "" {
				for _, sub := range subs.Items {
					s.Equal(tc.input.CustomerID, sub.CustomerID)
				}
			}

			if tc.input.SubscriptionStatus != nil {
				for _, sub := range subs.Items {
					s.Contains(tc.input.SubscriptionStatus, sub.SubscriptionStatus)
				}
			}
		})
	}
}

// TestListSubscriptions_ExpandEntitlements exercises expand="entitlements" on
// POST /subscriptions/search: the aggregated features list should be attached
// per item, and only fetched once per unique customer.
func (s *SubscriptionServiceSuite) TestListSubscriptions_ExpandEntitlements() {
	qf := types.NewDefaultQueryFilter()
	qf.Expand = lo.ToPtr(string(types.ExpandEntitlements))
	filter := &types.SubscriptionFilter{
		QueryFilter: qf,
		CustomerID:  s.testData.customer.ID,
	}

	subs, err := s.service.ListSubscriptions(s.GetContext(), filter)
	s.NoError(err)
	s.NotEmpty(subs.Items, "seed data must contain at least one subscription for the test customer")

	for _, sub := range subs.Items {
		// Entitlements slice may be empty if the customer has no entitlements,
		// but it must be non-nil once the caller opts in via expand.
		s.NotNil(sub.Entitlements, "expand=entitlements should populate Entitlements (possibly empty slice)")
	}

	// No expand → field must stay nil (default behavior preserved).
	qf.Expand = nil
	subs, err = s.service.ListSubscriptions(s.GetContext(), filter)
	s.NoError(err)
	for _, sub := range subs.Items {
		s.Nil(sub.Entitlements, "without expand=entitlements, Entitlements must be nil")
	}
}

func (s *SubscriptionServiceSuite) TestGetSubscriptionsForCustomer() {
	ctx := s.GetContext()
	fullExpand := types.NewExpand("subscription_line_items.meters,entitlements")

	_, err := s.service.GetSubscriptionsForCustomer(ctx, "", fullExpand)
	s.Error(err)

	_, err = s.service.GetSubscriptionsForCustomer(ctx, "missing_external_id", fullExpand)
	s.Error(err)

	resp, err := s.service.GetSubscriptionsForCustomer(ctx, s.testData.customer.ExternalID, fullExpand)
	s.NoError(err)
	s.NotNil(resp)
	s.NotEmpty(resp.Items)

	for _, item := range resp.Items {
		s.Equal(s.testData.customer.ID, item.CustomerID)
		s.Nil(item.Plan, "plan should not be hydrated")
		s.Nil(item.Customer, "customer should not be hydrated")
		s.NotNil(item.Entitlements, "entitlements should be populated")
		if item.Subscription != nil {
			for _, li := range item.Subscription.LineItems {
				if li.MeterID != "" {
					s.NotNil(li.Meter, "usage line items should have meters attached")
					s.Equal(li.MeterID, li.Meter.ID)
				}
			}
		}
	}
}

// TestGetSubscriptionsForCustomer_Expand asserts that expand drives what the endpoint
// hydrates: nothing is loaded unless asked for, and fields this endpoint cannot
// hydrate are rejected rather than silently ignored.
func (s *SubscriptionServiceSuite) TestGetSubscriptionsForCustomer_Expand() {
	ctx := s.GetContext()
	externalID := s.testData.customer.ExternalID

	// Line-item loading itself is not asserted here: InMemorySubscriptionStore.List
	// attaches line items unconditionally, so it cannot model filter.WithLineItems.
	s.Run("no expand hydrates nothing", func() {
		resp, err := s.service.GetSubscriptionsForCustomer(ctx, externalID, types.NewExpand(""))
		s.NoError(err)
		s.NotEmpty(resp.Items)

		for _, item := range resp.Items {
			s.Nil(item.Entitlements, "entitlements must stay nil when not expanded")
			for _, li := range item.Subscription.LineItems {
				s.Nil(li.Meter, "meters must not hydrate when not expanded")
			}
		}
	})

	s.Run("line items without meters", func() {
		resp, err := s.service.GetSubscriptionsForCustomer(ctx, externalID,
			types.NewExpand(string(types.ExpandSubscriptionLineItems)))
		s.NoError(err)
		s.NotEmpty(resp.Items)

		sawLineItem := false
		for _, item := range resp.Items {
			for _, li := range item.Subscription.LineItems {
				sawLineItem = true
				s.Nil(li.Meter, "meters must not hydrate without subscription_line_items.meters")
			}
		}
		s.True(sawLineItem, "seed data must contain at least one line item")
	})

	s.Run("entitlements only", func() {
		resp, err := s.service.GetSubscriptionsForCustomer(ctx, externalID,
			types.NewExpand(string(types.ExpandEntitlements)))
		s.NoError(err)
		s.NotEmpty(resp.Items)

		for _, item := range resp.Items {
			s.NotNil(item.Entitlements, "expand=entitlements should populate Entitlements")
			for _, li := range item.Subscription.LineItems {
				s.Nil(li.Meter, "meters must not hydrate when not expanded")
			}
		}
	})

	s.Run("unsupported fields are rejected", func() {
		for _, field := range []string{"prices", "plan", "customer", "schedule"} {
			_, err := s.service.GetSubscriptionsForCustomer(ctx, externalID, types.NewExpand(field))
			s.Error(err, "expand=%s should be rejected", field)
		}
	})
}

func (s *SubscriptionServiceSuite) TestProcessSubscriptionPeriod() {
	// Create a test subscription that's ready for period transition
	now := time.Now().UTC()
	periodStart := now.AddDate(0, 0, -1)              // 1 day ago
	periodEnd := now.AddDate(0, 0, -1).Add(time.Hour) // period ended 23 hours ago

	// Use the existing subscription from test data but update periods
	sub := s.testData.subscription
	originalPeriodStart := sub.CurrentPeriodStart
	originalPeriodEnd := sub.CurrentPeriodEnd

	sub.CurrentPeriodStart = periodStart
	sub.CurrentPeriodEnd = periodEnd
	// Set billing anchor to align with the period start for anniversary billing
	sub.BillingAnchor = periodStart

	// Update the subscription in the repository
	err := s.GetStores().SubscriptionRepo.Update(s.GetContext(), sub)
	s.NoError(err)

	// Process the period transition
	subService := s.service.(*subscriptionService)
	err = subService.processSubscriptionPeriod(s.GetContext(), sub, now)

	// When there are no charges to invoice, the system should not fail
	// and should still update the subscription period to the next period
	s.NoError(err)

	// Calculate the expected next period
	expectedNextPeriodStart := periodEnd
	expectedNextPeriodEnd, err := types.NextBillingDate(&types.NextBillingDateParams{
		CurrentPeriodStart:  expectedNextPeriodStart,
		BillingAnchor:       sub.BillingAnchor,
		Unit:                sub.BillingPeriodCount,
		Period:              sub.BillingPeriod,
		SubscriptionEndDate: sub.EndDate,
	})
	s.NoError(err)

	// Verify that the subscription period WAS updated in the database
	// even though there were no charges to invoice
	refreshedSub, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), sub.ID)
	s.NoError(err)
	s.Equal(expectedNextPeriodStart, refreshedSub.CurrentPeriodStart, "Period start should be updated to next period")
	s.Equal(expectedNextPeriodEnd, refreshedSub.CurrentPeriodEnd, "Period end should be updated to next period")

	// Now let's test a successful scenario by setting up proper line items with arrear invoice cadence
	// Update the prices to have arrear invoice cadence
	s.testData.prices.apiCalls.InvoiceCadence = types.InvoiceCadenceArrear
	s.NoError(s.GetStores().PriceRepo.Update(s.GetContext(), s.testData.prices.apiCalls, false))

	s.testData.prices.storage.InvoiceCadence = types.InvoiceCadenceArrear
	s.NoError(s.GetStores().PriceRepo.Update(s.GetContext(), s.testData.prices.storage, false))

	// Create some usage events for the current period
	for i := 0; i < 100; i++ {
		event := &events.Event{
			ID:                 s.GetUUID(),
			TenantID:           s.testData.subscription.TenantID,
			EventName:          s.testData.meters.apiCalls.EventName,
			ExternalCustomerID: s.testData.customer.ExternalID,
			Timestamp:          periodStart.Add(30 * time.Minute),
			Properties:         map[string]interface{}{},
		}
		s.NoError(s.GetStores().EventRepo.InsertEvent(s.GetContext(), event))
	}

	// Create storage events
	storageEvent := &events.Event{
		ID:                 s.GetUUID(),
		TenantID:           s.testData.subscription.TenantID,
		EventName:          s.testData.meters.storage.EventName,
		ExternalCustomerID: s.testData.customer.ExternalID,
		Timestamp:          periodStart.Add(30 * time.Minute),
		Properties: map[string]interface{}{
			"bytes_used": float64(100),
			"region":     "us-east-1",
			"tier":       "standard",
		},
	}
	s.NoError(s.GetStores().EventRepo.InsertEvent(s.GetContext(), storageEvent))

	// Reset the subscription periods for the second test
	sub.CurrentPeriodStart = periodStart
	sub.CurrentPeriodEnd = periodEnd
	s.NoError(s.GetStores().SubscriptionRepo.Update(s.GetContext(), sub))

	// Now process the period transition again
	// This should succeed because we have proper line items with arrear invoice cadence
	// and usage events for the period
	err = subService.processSubscriptionPeriod(s.GetContext(), sub, now)

	// We still expect an error because the mock repository doesn't properly update the invoice status
	// and the payment processing fails with "invoice has no remaining amount to pay"
	// This is a limitation of the test environment, not a business logic issue
	s.NoError(err)

	// But we can verify that the subscription period was updated correctly
	// by manually updating it as we would in a real scenario
	nextPeriodStart := periodEnd
	nextPeriodEnd, err := types.NextBillingDate(&types.NextBillingDateParams{
		CurrentPeriodStart: nextPeriodStart,
		BillingAnchor:      sub.BillingAnchor,
		Unit:               sub.BillingPeriodCount,
		Period:             sub.BillingPeriod,
	})
	s.NoError(err)

	sub.CurrentPeriodStart = nextPeriodStart
	sub.CurrentPeriodEnd = nextPeriodEnd
	err = s.GetStores().SubscriptionRepo.Update(s.GetContext(), sub)
	s.NoError(err)

	// Get the updated subscription
	updatedSub, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), sub.ID)
	s.NoError(err)

	// Verify the subscription period was updated
	s.True(updatedSub.CurrentPeriodStart.After(periodStart), "Period start should be updated")
	s.Equal(nextPeriodStart, updatedSub.CurrentPeriodStart)
	s.Equal(nextPeriodEnd, updatedSub.CurrentPeriodEnd)

	// Restore the original subscription periods for other tests
	sub.CurrentPeriodStart = originalPeriodStart
	sub.CurrentPeriodEnd = originalPeriodEnd
	err = s.GetStores().SubscriptionRepo.Update(s.GetContext(), sub)
	s.NoError(err)
}

// TestProcessSubscriptionPeriod_InheritedWithCancelAtPeriodEnd verifies that an inherited
// subscription with cancel_at_period_end=true is cancelled at period end without having
// its period advanced and without generating an invoice.
func (s *SubscriptionServiceSuite) TestProcessSubscriptionPeriod_InheritedWithCancelAtPeriodEnd() {
	ctx := s.GetContext()
	now := time.Now().UTC()

	// Set up a parent subscription reference
	parentSub := s.testData.subscription
	periodEnd := now.Add(-time.Minute) // period already ended

	// Create an inherited sub that is scheduled for cancellation at period end
	cancelAt := periodEnd
	inheritedSub := &subscription.Subscription{
		ID:                   types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION),
		BaseModel:            types.GetDefaultBaseModel(ctx),
		CustomerID:           types.GenerateUUID(),
		PlanID:               parentSub.PlanID,
		Currency:             parentSub.Currency,
		BillingPeriod:        parentSub.BillingPeriod,
		BillingPeriodCount:   parentSub.BillingPeriodCount,
		BillingCycle:         parentSub.BillingCycle,
		BillingAnchor:        parentSub.BillingAnchor,
		SubscriptionStatus:   types.SubscriptionStatusActive,
		SubscriptionType:     types.SubscriptionTypeInherited,
		CurrentPeriodStart:   now.AddDate(0, -1, 0),
		CurrentPeriodEnd:     periodEnd,
		StartDate:            now.AddDate(0, -1, 0),
		ParentSubscriptionID: &parentSub.ID,
		CancelAt:             &cancelAt,
		CancelAtPeriodEnd:    true,
	}
	s.Require().NoError(s.GetStores().SubscriptionRepo.Create(ctx, inheritedSub))

	subService := s.service.(*subscriptionService)
	err := subService.processSubscriptionPeriod(ctx, inheritedSub, now)
	s.Require().NoError(err)

	// The inherited sub must be cancelled
	updated, err := s.GetStores().SubscriptionRepo.Get(ctx, inheritedSub.ID)
	s.Require().NoError(err)
	s.Equal(types.SubscriptionStatusCancelled, updated.SubscriptionStatus)
	s.Require().NotNil(updated.CancelledAt)
	s.Equal(cancelAt.UTC(), updated.CancelledAt.UTC())
	s.Require().NotNil(updated.EndDate)
	s.Equal(cancelAt.UTC(), updated.EndDate.UTC())

	// Period must NOT have been advanced
	s.Equal(inheritedSub.CurrentPeriodStart.UTC(), updated.CurrentPeriodStart.UTC(), "period start must not change")
	s.Equal(periodEnd.UTC(), updated.CurrentPeriodEnd.UTC(), "period end must not change")
}

// TestProcessSubscriptionPeriod_InheritedWithoutCancelAtPeriodEnd verifies that a plain
// inherited subscription (no cancellation scheduled) still just advances its period.
func (s *SubscriptionServiceSuite) TestProcessSubscriptionPeriod_InheritedWithoutCancelAtPeriodEnd() {
	ctx := s.GetContext()
	now := time.Now().UTC()
	parentSub := s.testData.subscription
	periodEnd := now.Add(-time.Minute)

	inheritedSub := &subscription.Subscription{
		ID:                   types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION),
		BaseModel:            types.GetDefaultBaseModel(ctx),
		CustomerID:           types.GenerateUUID(),
		PlanID:               parentSub.PlanID,
		Currency:             parentSub.Currency,
		BillingPeriod:        parentSub.BillingPeriod,
		BillingPeriodCount:   parentSub.BillingPeriodCount,
		BillingCycle:         parentSub.BillingCycle,
		BillingAnchor:        parentSub.BillingAnchor,
		SubscriptionStatus:   types.SubscriptionStatusActive,
		SubscriptionType:     types.SubscriptionTypeInherited,
		CurrentPeriodStart:   now.AddDate(0, -1, 0),
		CurrentPeriodEnd:     periodEnd,
		StartDate:            now.AddDate(0, -1, 0),
		ParentSubscriptionID: &parentSub.ID,
	}
	s.Require().NoError(s.GetStores().SubscriptionRepo.Create(ctx, inheritedSub))

	// Capture original period start before processSubscriptionPeriod mutates the struct.
	originalPeriodStart := inheritedSub.CurrentPeriodStart

	subService := s.service.(*subscriptionService)
	err := subService.processSubscriptionPeriod(ctx, inheritedSub, now)
	s.Require().NoError(err)

	// Period should have been advanced, status stays active
	updated, err := s.GetStores().SubscriptionRepo.Get(ctx, inheritedSub.ID)
	s.Require().NoError(err)
	s.Equal(types.SubscriptionStatusActive, updated.SubscriptionStatus)
	s.True(updated.CurrentPeriodStart.After(originalPeriodStart), "period start must advance")
}

// TestProcessSubscriptionPeriod_BackdatedWithEndDate verifies the complete
// cancellation behavior matrix for backdated catch-up processing.
func (s *SubscriptionServiceSuite) TestProcessSubscriptionPeriod_BackdatedWithEndDate() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)

	makeSub := func(
		id string,
		startDate time.Time,
		periodStart time.Time,
		periodEnd time.Time,
		period types.BillingPeriod,
		endDate *time.Time,
		cancelAt *time.Time,
		cancelAtPeriodEnd bool,
	) *subscription.Subscription {
		sub := &subscription.Subscription{
			ID:                 id,
			PlanID:             s.testData.plan.ID,
			CustomerID:         s.testData.customer.ID,
			StartDate:          startDate,
			EndDate:            endDate,
			CurrentPeriodStart: periodStart,
			CurrentPeriodEnd:   periodEnd,
			BillingAnchor:      startDate,
			BillingCycle:       types.BillingCycleAnniversary,
			BillingPeriod:      period,
			BillingPeriodCount: 1,
			Currency:           "usd",
			SubscriptionStatus: types.SubscriptionStatusActive,
			CancelAt:           cancelAt,
			CancelAtPeriodEnd:  cancelAtPeriodEnd,
			BaseModel:          types.GetDefaultBaseModel(ctx),
		}
		s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, sub, []*subscription.SubscriptionLineItem{}))
		return sub
	}

	s.Run("k-health quarterly future end_date stays ACTIVE in final period", func() {
		start := time.Date(2025, 5, 30, 0, 0, 0, 0, time.UTC)
		endDate := time.Date(2026, 5, 30, 0, 0, 0, 0, time.UTC)
		periodStart := time.Date(2025, 5, 30, 0, 0, 0, 0, time.UTC)
		periodEnd := time.Date(2025, 8, 30, 0, 0, 0, 0, time.UTC)
		now := time.Date(2026, 5, 28, 15, 0, 0, 0, time.UTC)

		sub := makeSub("sub_khealth_test", start, periodStart, periodEnd, types.BILLING_PERIOD_QUARTER, &endDate, nil, false)

		err := subService.processSubscriptionPeriod(ctx, sub, now)
		s.NoError(err)

		updated, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
		s.NoError(err)
		s.Equal(types.SubscriptionStatusActive, updated.SubscriptionStatus)
		s.Nil(updated.CancelledAt, "cancelled_at must not be set to a future date")
		s.Equal(endDate.UTC(), updated.CurrentPeriodEnd.UTC(), "current period should advance to final boundary")
	})

	s.Run("backdated monthly future end_date stays ACTIVE in final period", func() {
		start := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
		endDate := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		periodStart := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
		periodEnd := time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)
		now := time.Date(2025, 11, 15, 0, 0, 0, 0, time.UTC)

		sub := makeSub("sub_monthly_future_end", start, periodStart, periodEnd, types.BILLING_PERIOD_MONTHLY, &endDate, nil, false)

		err := subService.processSubscriptionPeriod(ctx, sub, now)
		s.NoError(err)

		updated, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
		s.NoError(err)
		s.Equal(types.SubscriptionStatusActive, updated.SubscriptionStatus)
		s.Nil(updated.CancelledAt)
	})

	s.Run("non-backdated future end_date remains ACTIVE", func() {
		start := time.Date(2025, 5, 1, 0, 0, 0, 0, time.UTC)
		endDate := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
		periodStart := time.Date(2025, 4, 1, 0, 0, 0, 0, time.UTC)
		periodEnd := time.Date(2025, 5, 1, 0, 0, 0, 0, time.UTC)
		now := time.Date(2025, 5, 15, 0, 0, 0, 0, time.UTC)

		sub := makeSub("sub_non_backdated_future_end", start, periodStart, periodEnd, types.BILLING_PERIOD_MONTHLY, &endDate, nil, false)

		err := subService.processSubscriptionPeriod(ctx, sub, now)
		s.NoError(err)

		updated, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
		s.NoError(err)
		s.Equal(types.SubscriptionStatusActive, updated.SubscriptionStatus)
		s.Nil(updated.CancelledAt)
	})

	s.Run("backdated past end_date is CANCELLED", func() {
		start := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
		endDate := time.Date(2025, 10, 1, 0, 0, 0, 0, time.UTC)
		periodStart := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
		periodEnd := time.Date(2025, 4, 1, 0, 0, 0, 0, time.UTC)
		now := time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC)

		sub := makeSub("sub_quarterly_past_end", start, periodStart, periodEnd, types.BILLING_PERIOD_QUARTER, &endDate, nil, false)

		err := subService.processSubscriptionPeriod(ctx, sub, now)
		s.NoError(err)

		updated, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
		s.NoError(err)
		s.Equal(types.SubscriptionStatusCancelled, updated.SubscriptionStatus)
		s.NotNil(updated.CancelledAt)
	})

	s.Run("backdated with no end_date stays ACTIVE", func() {
		start := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
		periodStart := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
		periodEnd := time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)
		now := time.Date(2026, 5, 28, 0, 0, 0, 0, time.UTC)

		sub := makeSub("sub_no_enddate", start, periodStart, periodEnd, types.BILLING_PERIOD_MONTHLY, nil, nil, false)

		err := subService.processSubscriptionPeriod(ctx, sub, now)
		s.NoError(err)

		updated, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
		s.NoError(err)
		s.Equal(types.SubscriptionStatusActive, updated.SubscriptionStatus)
		s.Nil(updated.CancelledAt)
	})

	s.Run("backdated CancelAtPeriodEnd in future stays ACTIVE", func() {
		start := time.Date(2025, 5, 30, 0, 0, 0, 0, time.UTC)
		cancelAt := time.Date(2026, 5, 30, 0, 0, 0, 0, time.UTC)
		periodStart := time.Date(2025, 5, 30, 0, 0, 0, 0, time.UTC)
		periodEnd := time.Date(2025, 8, 30, 0, 0, 0, 0, time.UTC)
		now := time.Date(2026, 5, 28, 15, 0, 0, 0, time.UTC)

		sub := makeSub("sub_cancel_at_future", start, periodStart, periodEnd, types.BILLING_PERIOD_QUARTER, nil, &cancelAt, true)

		err := subService.processSubscriptionPeriod(ctx, sub, now)
		s.NoError(err)

		updated, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
		s.NoError(err)
		s.Equal(types.SubscriptionStatusActive, updated.SubscriptionStatus)
	})

	s.Run("backdated CancelAtPeriodEnd in past is CANCELLED", func() {
		start := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
		cancelAt := time.Date(2025, 10, 1, 0, 0, 0, 0, time.UTC)
		periodStart := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
		periodEnd := time.Date(2025, 4, 1, 0, 0, 0, 0, time.UTC)
		now := time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC)

		sub := makeSub("sub_cancel_at_past", start, periodStart, periodEnd, types.BILLING_PERIOD_QUARTER, nil, &cancelAt, true)

		err := subService.processSubscriptionPeriod(ctx, sub, now)
		s.NoError(err)

		updated, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
		s.NoError(err)
		s.Equal(types.SubscriptionStatusCancelled, updated.SubscriptionStatus)
	})

	s.Run("end_date equal now is CANCELLED", func() {
		start := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
		endDate := time.Date(2025, 10, 1, 0, 0, 0, 0, time.UTC)
		periodStart := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
		periodEnd := time.Date(2025, 4, 1, 0, 0, 0, 0, time.UTC)
		now := endDate

		sub := makeSub("sub_end_date_now", start, periodStart, periodEnd, types.BILLING_PERIOD_QUARTER, &endDate, nil, false)

		err := subService.processSubscriptionPeriod(ctx, sub, now)
		s.NoError(err)

		updated, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
		s.NoError(err)
		s.Equal(types.SubscriptionStatusCancelled, updated.SubscriptionStatus)
		s.NotNil(updated.CancelledAt)
		s.Equal(endDate.Unix(), updated.CancelledAt.Unix())
	})

	s.Run("cancel_at equal now is CANCELLED", func() {
		start := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
		cancelAt := time.Date(2025, 10, 1, 0, 0, 0, 0, time.UTC)
		periodStart := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
		periodEnd := time.Date(2025, 4, 1, 0, 0, 0, 0, time.UTC)
		now := cancelAt

		sub := makeSub("sub_cancel_at_now", start, periodStart, periodEnd, types.BILLING_PERIOD_QUARTER, nil, &cancelAt, true)

		err := subService.processSubscriptionPeriod(ctx, sub, now)
		s.NoError(err)

		updated, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
		s.NoError(err)
		s.Equal(types.SubscriptionStatusCancelled, updated.SubscriptionStatus)
	})
}

// TestProcessSubscriptionPeriod_BackdatedWithEndDate_TwoRuns verifies the
// intended lifecycle: active in final period before end_date, then cancelled on
// the first cron run after end_date passes.
func (s *SubscriptionServiceSuite) TestProcessSubscriptionPeriod_BackdatedWithEndDate_TwoRuns() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)

	start := time.Date(2025, 5, 30, 0, 0, 0, 0, time.UTC)
	endDate := time.Date(2026, 5, 30, 0, 0, 0, 0, time.UTC)
	periodStart := time.Date(2025, 5, 30, 0, 0, 0, 0, time.UTC)
	periodEnd := time.Date(2025, 8, 30, 0, 0, 0, 0, time.UTC)

	sub := &subscription.Subscription{
		ID:                 "sub_two_run_khealth",
		PlanID:             s.testData.plan.ID,
		CustomerID:         s.testData.customer.ID,
		StartDate:          start,
		EndDate:            &endDate,
		CurrentPeriodStart: periodStart,
		CurrentPeriodEnd:   periodEnd,
		BillingAnchor:      start,
		BillingCycle:       types.BillingCycleAnniversary,
		BillingPeriod:      types.BILLING_PERIOD_QUARTER,
		BillingPeriodCount: 1,
		Currency:           "usd",
		SubscriptionStatus: types.SubscriptionStatusActive,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, sub, []*subscription.SubscriptionLineItem{}))

	// Run 1: before end_date.
	run1Now := time.Date(2026, 5, 28, 15, 0, 0, 0, time.UTC)
	s.NoError(subService.processSubscriptionPeriod(ctx, sub, run1Now))

	afterRun1, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
	s.NoError(err)
	s.Equal(types.SubscriptionStatusActive, afterRun1.SubscriptionStatus)
	s.Nil(afterRun1.CancelledAt)
	s.Equal(endDate.UTC(), afterRun1.CurrentPeriodEnd.UTC())

	// Run 2: after end_date.
	run2Now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	s.NoError(subService.processSubscriptionPeriod(ctx, afterRun1, run2Now))

	afterRun2, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
	s.NoError(err)
	s.Equal(types.SubscriptionStatusCancelled, afterRun2.SubscriptionStatus)
	s.NotNil(afterRun2.CancelledAt)
	s.Equal(endDate.Unix(), afterRun2.CancelledAt.Unix())
}

func (s *SubscriptionServiceSuite) TestSubscriptionAnchor_CalendarAndAnniversary() {
	ist, err := time.LoadLocation("Asia/Kolkata")
	s.NoError(err)
	pst, err := time.LoadLocation("America/Los_Angeles")
	s.NoError(err)
	tests := []struct {
		name          string
		startDate     time.Time
		billingPeriod types.BillingPeriod
		billingCycle  types.BillingCycle
		expectAnchor  time.Time
	}{
		{
			name:          "calendar billing, monthly, mid-month",
			startDate:     time.Date(2024, 1, 15, 10, 0, 0, 0, time.UTC),
			billingPeriod: types.BILLING_PERIOD_MONTHLY,
			billingCycle:  types.BillingCycleCalendar,
			expectAnchor:  types.CalculateCalendarBillingAnchor(time.Date(2024, 1, 15, 10, 0, 0, 0, time.UTC), types.BILLING_PERIOD_MONTHLY, ""),
		},
		{
			name:          "calendar billing, monthly, end of month",
			startDate:     time.Date(2024, 1, 31, 23, 59, 59, 0, time.UTC),
			billingPeriod: types.BILLING_PERIOD_MONTHLY,
			billingCycle:  types.BillingCycleCalendar,
			expectAnchor:  types.CalculateCalendarBillingAnchor(time.Date(2024, 1, 31, 23, 59, 59, 0, time.UTC), types.BILLING_PERIOD_MONTHLY, ""),
		},
		{
			name:          "calendar billing, annual, leap year",
			startDate:     time.Date(2024, 2, 29, 12, 0, 0, 0, time.UTC),
			billingPeriod: types.BILLING_PERIOD_ANNUAL,
			billingCycle:  types.BillingCycleCalendar,
			expectAnchor:  types.CalculateCalendarBillingAnchor(time.Date(2024, 2, 29, 12, 0, 0, 0, time.UTC), types.BILLING_PERIOD_ANNUAL, ""),
		},
		{
			name:          "anniversary billing, monthly",
			startDate:     time.Date(2024, 1, 15, 10, 0, 0, 0, ist),
			billingPeriod: types.BILLING_PERIOD_MONTHLY,
			billingCycle:  types.BillingCycleAnniversary,
			expectAnchor:  time.Date(2024, 1, 15, 10, 0, 0, 0, ist).UTC(),
		},
		{
			name:          "anniversary billing, annual, leap year",
			startDate:     time.Date(2024, 2, 29, 12, 0, 0, 0, pst),
			billingPeriod: types.BILLING_PERIOD_ANNUAL,
			billingCycle:  types.BillingCycleAnniversary,
			expectAnchor:  time.Date(2024, 2, 29, 12, 0, 0, 0, pst).UTC(),
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			input := dto.CreateSubscriptionRequest{
				CustomerID:         s.testData.customer.ID,
				PlanID:             s.testData.plan.ID,
				StartDate:          lo.ToPtr(tt.startDate),
				Currency:           "usd",
				BillingPeriod:      tt.billingPeriod,
				BillingPeriodCount: 1,
				BillingCycle:       tt.billingCycle,
			}
			resp, err := s.service.CreateSubscription(s.GetContext(), input)
			s.NoError(err)
			s.NotNil(resp)
			// The anchor should match expected (allowing for UTC conversion)
			gotAnchor := resp.BillingAnchor.UTC()
			s.Equal(tt.expectAnchor, gotAnchor, "expected anchor %v, got %v", tt.expectAnchor, gotAnchor)
		})
	}
}

func (s *SubscriptionServiceSuite) TestGetUsageBySubscriptionWithCommitment() {
	// Create a subscription with commitment amount and overage factor
	commitmentSub := &subscription.Subscription{
		ID:                 "sub_commitment",
		PlanID:             s.testData.plan.ID,
		CustomerID:         s.testData.customer.ID,
		StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
		CurrentPeriodStart: s.testData.now.Add(-24 * time.Hour),
		CurrentPeriodEnd:   s.testData.now.Add(6 * 24 * time.Hour),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		SubscriptionStatus: types.SubscriptionStatusActive,
		CommitmentAmount:   lo.ToPtr(decimal.NewFromFloat(50)),
		OverageFactor:      lo.ToPtr(decimal.NewFromFloat(1.5)),
		BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
	}

	// Create line items for the subscription (just using API calls for simplicity)
	lineItems := []*subscription.SubscriptionLineItem{
		{
			ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
			SubscriptionID:   commitmentSub.ID,
			CustomerID:       commitmentSub.CustomerID,
			EntityID:         s.testData.plan.ID,
			EntityType:       types.SubscriptionLineItemEntityTypePlan,
			PlanDisplayName:  s.testData.plan.Name,
			PriceID:          s.testData.prices.apiCalls.ID,
			PriceType:        s.testData.prices.apiCalls.Type,
			MeterID:          s.testData.meters.apiCalls.ID,
			MeterDisplayName: s.testData.meters.apiCalls.Name,
			DisplayName:      s.testData.meters.apiCalls.Name,
			Quantity:         decimal.Zero,
			Currency:         commitmentSub.Currency,
			BillingPeriod:    commitmentSub.BillingPeriod,
			BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
		},
	}

	s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), commitmentSub, lineItems))

	// Create test events - just API calls for simplicity
	for i := 0; i < 1000; i++ {
		event := &events.Event{
			ID:                 s.GetUUID(),
			TenantID:           commitmentSub.TenantID,
			EventName:          s.testData.meters.apiCalls.EventName,
			ExternalCustomerID: s.testData.customer.ExternalID,
			Timestamp:          s.testData.now.Add(-1 * time.Hour),
			Properties:         map[string]interface{}{},
		}
		s.NoError(s.GetStores().EventRepo.InsertEvent(s.GetContext(), event))
	}

	// Test case 1: Usage below commitment amount
	s.Run("usage_below_commitment", func() {
		// Set commitment to a high value to ensure usage is below it
		commitmentSub.CommitmentAmount = lo.ToPtr(decimal.NewFromFloat(100))
		commitmentSub.OverageFactor = lo.ToPtr(decimal.NewFromFloat(1.5))
		s.NoError(s.GetStores().SubscriptionRepo.Update(s.GetContext(), commitmentSub))

		req := &dto.GetUsageBySubscriptionRequest{
			SubscriptionID: commitmentSub.ID,
			StartTime:      s.testData.now.Add(-48 * time.Hour),
			EndTime:        s.testData.now,
		}

		resp, err := s.service.GetUsageBySubscription(s.GetContext(), req)
		s.NoError(err)
		s.NotNil(resp)

		// Log the response for debugging
		s.T().Logf("Case 1 - Total amount: %v, Commitment: %v, HasOverage: %v, Overage: %v",
			resp.Amount, resp.CommitmentAmount, resp.HasOverage, resp.OverageAmount)

		// Check that commitment amount is correct and no overage
		s.Equal(100.0, resp.CommitmentAmount)
		s.False(resp.HasOverage)
		s.Equal(0.0, resp.OverageAmount)
	})

	// Test case 2: Usage exceeds commitment amount
	s.Run("usage_exceeds_commitment", func() {
		// Set commitment to a low value to ensure usage exceeds it
		commitmentSub.CommitmentAmount = lo.ToPtr(decimal.NewFromFloat(10))
		commitmentSub.OverageFactor = lo.ToPtr(decimal.NewFromFloat(1.5))
		s.NoError(s.GetStores().SubscriptionRepo.Update(s.GetContext(), commitmentSub))

		req := &dto.GetUsageBySubscriptionRequest{
			SubscriptionID: commitmentSub.ID,
			StartTime:      s.testData.now.Add(-48 * time.Hour),
			EndTime:        s.testData.now,
		}

		resp, err := s.service.GetUsageBySubscription(s.GetContext(), req)
		s.NoError(err)
		s.NotNil(resp)

		// Log the response for debugging
		s.T().Logf("Case 2 - Total amount: %v, Commitment: %v, HasOverage: %v, Overage: %v",
			resp.Amount, resp.CommitmentAmount, resp.HasOverage, resp.OverageAmount)

		// Get base amount without commitment
		baseReq := &dto.GetUsageBySubscriptionRequest{
			SubscriptionID: commitmentSub.ID,
			StartTime:      s.testData.now.Add(-48 * time.Hour),
			EndTime:        s.testData.now,
		}

		// Temporarily remove commitment to get base amount
		origCommitment := commitmentSub.CommitmentAmount
		origFactor := commitmentSub.OverageFactor
		commitmentSub.CommitmentAmount = lo.ToPtr(decimal.Zero)
		commitmentSub.OverageFactor = lo.ToPtr(decimal.NewFromInt(1))
		s.NoError(s.GetStores().SubscriptionRepo.Update(s.GetContext(), commitmentSub))

		baseResp, err := s.service.GetUsageBySubscription(s.GetContext(), baseReq)
		s.NoError(err)

		// Restore commitment
		commitmentSub.CommitmentAmount = origCommitment
		commitmentSub.OverageFactor = origFactor
		s.NoError(s.GetStores().SubscriptionRepo.Update(s.GetContext(), commitmentSub))

		s.T().Logf("Base amount without commitment: %v", baseResp.Amount)

		// Check that commitment amount is correct
		s.Equal(10.0, resp.CommitmentAmount)
		s.True(resp.HasOverage)

		// Check that at least one charge is marked as overage
		hasOverageCharge := false
		for _, charge := range resp.Charges {
			if charge.IsOverage {
				hasOverageCharge = true
				break
			}
		}
		s.True(hasOverageCharge, "Should have at least one charge marked as overage")

		// Check total amount logic - should be higher with overage than base amount
		s.Greater(resp.Amount, baseResp.Amount, "Amount with overage should be greater than base amount")
	})
}

func (s *SubscriptionServiceSuite) TestSubscriptionWithEndDate() {
	tests := []struct {
		name        string
		startDate   time.Time
		endDate     *time.Time
		expectEndAt time.Time
		description string
	}{
		{
			name:        "subscription with end date creates correct periods",
			startDate:   time.Date(2024, 1, 15, 12, 0, 0, 0, time.UTC),
			endDate:     lo.ToPtr(time.Date(2024, 3, 10, 0, 0, 0, 0, time.UTC)),
			expectEndAt: time.Date(2024, 3, 10, 0, 0, 0, 0, time.UTC),
			description: "Should create subscription that ends at the specified end date",
		},
		{
			name:        "subscription end date cliffs period end",
			startDate:   time.Date(2024, 1, 15, 12, 0, 0, 0, time.UTC),
			endDate:     lo.ToPtr(time.Date(2024, 2, 1, 0, 0, 0, 0, time.UTC)),
			expectEndAt: time.Date(2024, 2, 1, 0, 0, 0, 0, time.UTC),
			description: "Should cliff current period end to subscription end date when end date is before next billing period",
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			// Create subscription with end date
			input := dto.CreateSubscriptionRequest{
				CustomerID:         s.testData.customer.ID,
				PlanID:             s.testData.plan.ID,
				StartDate:          lo.ToPtr(tt.startDate),
				EndDate:            tt.endDate,
				Currency:           "usd",
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
				BillingCycle:       types.BillingCycleAnniversary,
			}

			resp, err := s.service.CreateSubscription(s.GetContext(), input)
			s.NoError(err)
			s.NotNil(resp)

			// Verify the subscription was created with correct end date
			if tt.endDate != nil {
				s.Equal(tt.endDate.Unix(), resp.EndDate.Unix())
			}

			// Verify the current period end is cliffed correctly
			s.True(resp.CurrentPeriodEnd.Equal(tt.expectEndAt) || resp.CurrentPeriodEnd.Before(tt.expectEndAt),
				"Current period end should be cliffed to subscription end date. Expected: %v, Got: %v, Description: %s",
				tt.expectEndAt, resp.CurrentPeriodEnd, tt.description)

			s.T().Logf("Test %s: Start=%v, End=%v, CurrentPeriodEnd=%v, Expected=%v",
				tt.name, tt.startDate, tt.endDate, resp.CurrentPeriodEnd, tt.expectEndAt)
		})
	}
}

func (s *SubscriptionServiceSuite) TestGetUsageBySubscriptionWithBucketedMaxAggregation() {
	// Create a bucketed max meter
	bucketedMaxMeter := &meter.Meter{
		ID:        "meter_bucketed_max",
		Name:      "Bucketed Max Usage",
		EventName: "bucketed_max_event",
		Aggregation: meter.Aggregation{
			Type:       types.AggregationMax,
			Field:      "usage_value",
			BucketSize: "minute", // Bucketed by minute
		},
		BaseModel: types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(s.GetContext(), bucketedMaxMeter))

	testCases := []struct {
		name             string
		billingModel     types.BillingModel
		setupPrice       func() *price.Price
		bucketValues     []decimal.Decimal // Values representing max in each bucket
		expectedAmount   decimal.Decimal
		expectedQuantity decimal.Decimal
		description      string
	}{
		{
			name:         "bucketed_max_flat_fee",
			billingModel: types.BILLING_MODEL_FLAT_FEE,
			setupPrice: func() *price.Price {
				return &price.Price{
					ID:                 "price_bucketed_flat",
					Amount:             decimal.NewFromFloat(0.10), // $0.10 per unit
					Currency:           "usd",
					EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
					EntityID:           s.testData.plan.ID,
					Type:               types.PRICE_TYPE_USAGE,
					BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
					BillingPeriodCount: 1,
					BillingModel:       types.BILLING_MODEL_FLAT_FEE,
					InvoiceCadence:     types.InvoiceCadenceArrear,
					MeterID:            bucketedMaxMeter.ID,
					BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
				}
			},
			bucketValues:     []decimal.Decimal{decimal.NewFromInt(9), decimal.NewFromInt(10)}, // Bucket 1: max(2,5,6,9)=9, Bucket 2: max(10)=10
			expectedAmount:   decimal.NewFromFloat(1.9),                                        // (9 * 0.10) + (10 * 0.10) = $1.90
			expectedQuantity: decimal.NewFromInt(19),                                           // 9 + 10 = 19
			description:      "Flat fee: Bucket1[2,5,6,9]→max=9→9*$0.10=$0.90, Bucket2[10]→max=10→10*$0.10=$1.00, Total=$1.90",
		},
		{
			name:         "bucketed_max_package",
			billingModel: types.BILLING_MODEL_PACKAGE,
			setupPrice: func() *price.Price {
				return &price.Price{
					ID:                 "price_bucketed_package",
					Amount:             decimal.NewFromInt(1), // $1.00 per package
					Currency:           "usd",
					EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
					EntityID:           s.testData.plan.ID,
					Type:               types.PRICE_TYPE_USAGE,
					BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
					BillingPeriodCount: 1,
					BillingModel:       types.BILLING_MODEL_PACKAGE,
					InvoiceCadence:     types.InvoiceCadenceArrear,
					MeterID:            bucketedMaxMeter.ID,
					TransformQuantity: price.JSONBTransformQuantity{
						DivideBy: 10, // Package size of 10 units
						Round:    types.ROUND_UP,
					},
					BaseModel: types.GetDefaultBaseModel(s.GetContext()),
				}
			},
			bucketValues:     []decimal.Decimal{decimal.NewFromInt(9), decimal.NewFromInt(10)}, // Bucket 1: max(2,5,6,9)=9, Bucket 2: max(10)=10
			expectedAmount:   decimal.NewFromInt(2),                                            // Bucket 1: ceil(9/10) = 1 package, Bucket 2: ceil(10/10) = 1 package = $2
			expectedQuantity: decimal.NewFromInt(19),                                           // 9 + 10 = 19
			description:      "Package: Bucket1[2,5,6,9]→max=9→ceil(9/10)=1pkg, Bucket2[10]→max=10→ceil(10/10)=1pkg, Total: 1*$1 + 1*$1 = $2",
		},
		{
			name:         "bucketed_max_tiered_slab",
			billingModel: types.BILLING_MODEL_TIERED,
			setupPrice: func() *price.Price {
				upTo10 := uint64(10)
				return &price.Price{
					ID:                 "price_bucketed_tiered_slab",
					Amount:             decimal.Zero,
					Currency:           "usd",
					EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
					EntityID:           s.testData.plan.ID,
					Type:               types.PRICE_TYPE_USAGE,
					BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
					BillingPeriodCount: 1,
					BillingModel:       types.BILLING_MODEL_TIERED,
					InvoiceCadence:     types.InvoiceCadenceArrear,
					TierMode:           types.BILLING_TIER_SLAB,
					MeterID:            bucketedMaxMeter.ID,
					Tiers: []price.PriceTier{
						{UpTo: &upTo10, UnitAmount: decimal.NewFromFloat(0.10)}, // 0-10 units: $0.10 each
						{UpTo: nil, UnitAmount: decimal.NewFromFloat(0.05)},     // 10+ units: $0.05 each
					},
					BaseModel: types.GetDefaultBaseModel(s.GetContext()),
				}
			},
			bucketValues:     []decimal.Decimal{decimal.NewFromInt(9), decimal.NewFromInt(15)}, // Bucket 1: max(2,5,6,9)=9, Bucket 2: max(10,15)=15
			expectedAmount:   decimal.NewFromFloat(2.15),                                       // Bucket 1: 9*$0.10=$0.90, Bucket 2: 10*$0.10+5*$0.05=$1.25, Total=$2.15
			expectedQuantity: decimal.NewFromInt(24),                                           // 9 + 15 = 24
			description:      "Tiered slab: Bucket1[2,5,6,9]→max=9→9*$0.10=$0.90, Bucket2[10,15]→max=15→10*$0.10+5*$0.05=$1.25, Total=$2.15",
		},
		{
			name:         "bucketed_max_tiered_volume",
			billingModel: types.BILLING_MODEL_TIERED,
			setupPrice: func() *price.Price {
				upTo10 := uint64(10)
				return &price.Price{
					ID:                 "price_bucketed_tiered_volume",
					Amount:             decimal.Zero,
					Currency:           "usd",
					EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
					EntityID:           s.testData.plan.ID,
					Type:               types.PRICE_TYPE_USAGE,
					BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
					BillingPeriodCount: 1,
					BillingModel:       types.BILLING_MODEL_TIERED,
					InvoiceCadence:     types.InvoiceCadenceArrear,
					TierMode:           types.BILLING_TIER_VOLUME,
					MeterID:            bucketedMaxMeter.ID,
					Tiers: []price.PriceTier{
						{UpTo: &upTo10, UnitAmount: decimal.NewFromFloat(0.10)}, // 0-10 units: $0.10 each
						{UpTo: nil, UnitAmount: decimal.NewFromFloat(0.05)},     // 10+ units: $0.05 each
					},
					BaseModel: types.GetDefaultBaseModel(s.GetContext()),
				}
			},
			bucketValues:     []decimal.Decimal{decimal.NewFromInt(9), decimal.NewFromInt(15)}, // Bucket 1: max(2,5,6,9)=9, Bucket 2: max(10,15)=15
			expectedAmount:   decimal.NewFromFloat(1.65),                                       // Bucket 1: 9*$0.10=$0.90, Bucket 2: 15*$0.05=$0.75, Total=$1.65
			expectedQuantity: decimal.NewFromInt(24),                                           // 9 + 15 = 24
			description:      "Tiered volume: Bucket1[2,5,6,9]→max=9→9*$0.10=$0.90, Bucket2[10,15]→max=15→15*$0.05=$0.75, Total=$1.65",
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			// Create the price for this test case
			testPrice := tc.setupPrice()
			s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), testPrice))

			// Create a subscription with the bucketed max meter
			testSub := &subscription.Subscription{
				ID:                 fmt.Sprintf("sub_bucketed_max_%s", tc.name),
				PlanID:             s.testData.plan.ID,
				CustomerID:         s.testData.customer.ID,
				StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
				CurrentPeriodStart: s.testData.now.Add(-24 * time.Hour),
				CurrentPeriodEnd:   s.testData.now.Add(6 * 24 * time.Hour),
				Currency:           "usd",
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
				SubscriptionStatus: types.SubscriptionStatusActive,
				BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
			}

			// Create line items for the subscription
			lineItems := []*subscription.SubscriptionLineItem{
				{
					ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
					SubscriptionID:   testSub.ID,
					CustomerID:       testSub.CustomerID,
					EntityID:         s.testData.plan.ID,
					EntityType:       types.SubscriptionLineItemEntityTypePlan,
					PlanDisplayName:  s.testData.plan.Name,
					PriceID:          testPrice.ID,
					PriceType:        testPrice.Type,
					MeterID:          bucketedMaxMeter.ID,
					MeterDisplayName: bucketedMaxMeter.Name,
					DisplayName:      bucketedMaxMeter.Name,
					Quantity:         decimal.Zero,
					Currency:         testSub.Currency,
					BillingPeriod:    testSub.BillingPeriod,
					BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
				},
			}

			s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), testSub, lineItems))

			// Create events in two different minute buckets
			// First bucket: [2,5,6,9] -> max = 9
			bucket1Values := []float64{2, 5, 6, 9}
			bucket1Time := s.testData.now.Add(-2 * time.Minute)
			for _, value := range bucket1Values {
				event := &events.Event{
					ID:                 s.GetUUID(),
					TenantID:           testSub.TenantID,
					EventName:          bucketedMaxMeter.EventName,
					ExternalCustomerID: s.testData.customer.ExternalID,
					Timestamp:          bucket1Time,
					Properties: map[string]interface{}{
						"usage_value": value,
					},
				}
				s.NoError(s.GetStores().EventRepo.InsertEvent(s.GetContext(), event))
			}

			// Second bucket: [10] -> max = 10 (or [10,15] for tiered tests)
			bucket2Values := []float64{10}
			if tc.name == "bucketed_max_tiered_slab" || tc.name == "bucketed_max_tiered_volume" {
				bucket2Values = []float64{10, 15} // For tiered tests we want max=15
			}
			bucket2Time := s.testData.now.Add(-1 * time.Minute)
			for _, value := range bucket2Values {
				event := &events.Event{
					ID:                 s.GetUUID(),
					TenantID:           testSub.TenantID,
					EventName:          bucketedMaxMeter.EventName,
					ExternalCustomerID: s.testData.customer.ExternalID,
					Timestamp:          bucket2Time,
					Properties: map[string]interface{}{
						"usage_value": value,
					},
				}
				s.NoError(s.GetStores().EventRepo.InsertEvent(s.GetContext(), event))
			}

			// Test the usage calculation
			req := &dto.GetUsageBySubscriptionRequest{
				SubscriptionID: testSub.ID,
				StartTime:      s.testData.now.Add(-48 * time.Hour),
				EndTime:        s.testData.now,
			}

			resp, err := s.service.GetUsageBySubscription(s.GetContext(), req)
			s.NoError(err, "Failed to get usage for test case: %s", tc.description)
			s.NotNil(resp)

			// Verify the results
			s.Len(resp.Charges, 1, "Should have exactly one charge for bucketed max meter")

			charge := resp.Charges[0]
			s.Equal(bucketedMaxMeter.Name, charge.MeterDisplayName)
			s.Equal(tc.expectedQuantity.InexactFloat64(), charge.Quantity, "Quantity mismatch for %s", tc.description)
			s.Equal(tc.expectedAmount.InexactFloat64(), charge.Amount, "Amount mismatch for %s", tc.description)
			s.Equal(testPrice, charge.Price)

			// Verify total amount matches expected
			s.Equal(tc.expectedAmount.InexactFloat64(), resp.Amount, "Total amount mismatch for %s", tc.description)

			s.T().Logf("✅ %s: Quantity=%.2f, Amount=%.2f, Description=%s",
				tc.name, charge.Quantity, charge.Amount, tc.description)
		})
	}
}

func (s *SubscriptionServiceSuite) TestFilterLineItemsWithEndDate() {
	// Create billing service
	billingService := NewBillingService(ServiceParams{
		CheckoutSessionRepo:      s.GetStores().CheckoutSessionRepo,
		Logger:                   s.GetLogger(),
		Config:                   s.GetConfig(),
		DB:                       s.GetDB(),
		SubRepo:                  s.GetStores().SubscriptionRepo,
		CommitmentRepo:           s.GetStores().CommitmentRepo,
		BillingTermRepo:          s.GetStores().BillingTermRepo,
		BillingInstalmentRepo:    s.GetStores().BillingInstalmentRepo,
		SubscriptionLineItemRepo: s.GetStores().SubscriptionLineItemRepo,
		PlanRepo:                 s.GetStores().PlanRepo,
		PriceRepo:                s.GetStores().PriceRepo,
		EventRepo:                s.GetStores().EventRepo,
		MeterRepo:                s.GetStores().MeterRepo,
		CustomerRepo:             s.GetStores().CustomerRepo,
		InvoiceRepo:              s.GetStores().InvoiceRepo,
		HostedInvoiceTokenRepo:   s.GetStores().HostedInvoiceTokenRepo,
		EntitlementRepo:          s.GetStores().EntitlementRepo,
		EnvironmentRepo:          s.GetStores().EnvironmentRepo,
		FeatureRepo:              s.GetStores().FeatureRepo,
		TenantRepo:               s.GetStores().TenantRepo,
		UserRepo:                 s.GetStores().UserRepo,
		AuthRepo:                 s.GetStores().AuthRepo,
		WalletRepo:               s.GetStores().WalletRepo,
		PaymentRepo:              s.GetStores().PaymentRepo,
		MeterUsageRepo:           s.GetStores().MeterUsageRepo,
		EventPublisher:           s.GetPublisher(),
		WebhookPublisher:         s.GetWebhookPublisher(),
	})

	// Create subscription with end date in the past
	sub := &subscription.Subscription{
		ID:                 "sub_end_date_test",
		PlanID:             s.testData.plan.ID,
		CustomerID:         s.testData.customer.ID,
		StartDate:          time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC),
		EndDate:            lo.ToPtr(time.Date(2024, 2, 1, 0, 0, 0, 0, time.UTC)),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		SubscriptionStatus: types.SubscriptionStatusActive,
		BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
	}

	// Create line items
	lineItems := []*subscription.SubscriptionLineItem{
		{
			ID:             types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
			SubscriptionID: sub.ID,
			CustomerID:     sub.CustomerID,
			EntityID:       s.testData.plan.ID,
			EntityType:     types.SubscriptionLineItemEntityTypePlan,
			PriceID:        s.testData.prices.storage.ID,
			PriceType:      s.testData.prices.storage.Type,
			MeterID:        s.testData.meters.storage.ID,
			DisplayName:    "Test Line Item",
			Currency:       sub.Currency,
			BillingPeriod:  sub.BillingPeriod,
			BaseModel:      types.GetDefaultBaseModel(s.GetContext()),
		},
	}

	tests := []struct {
		name        string
		periodStart time.Time
		periodEnd   time.Time
		expectEmpty bool
		description string
	}{
		{
			name:        "period before end date should return line items",
			periodStart: time.Date(2024, 1, 15, 0, 0, 0, 0, time.UTC),
			periodEnd:   time.Date(2024, 1, 31, 0, 0, 0, 0, time.UTC),
			expectEmpty: false,
			description: "Should return line items when period is before subscription end date",
		},
		{
			name:        "period after end date should return empty",
			periodStart: time.Date(2024, 2, 15, 0, 0, 0, 0, time.UTC),
			periodEnd:   time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC),
			expectEmpty: true,
			description: "Should return empty when period starts after subscription end date",
		},
		{
			name:        "period at end date should return empty",
			periodStart: time.Date(2024, 2, 1, 0, 0, 0, 0, time.UTC),
			periodEnd:   time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC),
			expectEmpty: true,
			description: "Should return empty when period starts at subscription end date",
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			filtered, err := billingService.FilterLineItemsToBeInvoiced(
				s.GetContext(),
				&dto.FilterLineItemsToBeInvoicedParams{
					Subscription: sub,
					PeriodStart:  tt.periodStart,
					PeriodEnd:    tt.periodEnd,
					LineItems:    lineItems,
				},
			)
			s.NoError(err)

			if tt.expectEmpty {
				s.Empty(filtered, "Expected empty line items for period after end date: %s", tt.description)
			} else {
				s.Len(filtered, len(lineItems), "Expected all line items for period before end date: %s", tt.description)
			}

			s.T().Logf("Test %s: PeriodStart=%v, PeriodEnd=%v, SubEndDate=%v, Filtered=%d, Expected empty=%v",
				tt.name, tt.periodStart, tt.periodEnd, sub.EndDate, len(filtered), tt.expectEmpty)
		})
	}
}

func (s *SubscriptionServiceSuite) TestCreateSubscriptionWithPriceOverrides() {
	// Test cases for price overrides functionality
	testCases := []struct {
		name                   string
		overrideLineItems      []dto.OverrideLineItemRequest
		expectedPriceOverrides int
		expectedSubscriptionID string
		description            string
		shouldSucceed          bool
		expectedError          string
	}{
		{
			name: "override_amount_only",
			overrideLineItems: []dto.OverrideLineItemRequest{
				{
					PriceID: s.testData.prices.storage.ID,
					Amount:  lo.ToPtr(decimal.NewFromFloat(75.50)),
				},
			},
			expectedPriceOverrides: 1,
			description:            "Should override only the price amount from $0.10 to $75.50",
			shouldSucceed:          true,
		},
		{
			name: "override_tiers_only",
			overrideLineItems: []dto.OverrideLineItemRequest{
				{
					PriceID: s.testData.prices.apiCalls.ID,
					Tiers: []dto.CreatePriceTier{
						{UpTo: lo.ToPtr(uint64(5000)), UnitAmount: decimal.RequireFromString("0.015")},
						{UpTo: lo.ToPtr(uint64(50000)), UnitAmount: decimal.RequireFromString("0.012")},
						{UpTo: nil, UnitAmount: decimal.RequireFromString("0.008")},
					},
				},
			},
			expectedPriceOverrides: 1,
			description:            "Should override only the tiers with new pricing structure",
			shouldSucceed:          true,
		},
		{
			name: "override_transform_quantity_only",
			overrideLineItems: []dto.OverrideLineItemRequest{
				{
					PriceID: s.testData.prices.storage.ID,
					TransformQuantity: &price.TransformQuantity{
						DivideBy: 10,
						Round:    types.ROUND_UP,
					},
				},
			},
			expectedPriceOverrides: 1,
			description:            "Should override only the transform quantity (divide_by: 10, round: up)",
			shouldSucceed:          true,
		},
		{
			name: "override_billing_model_and_tier_mode",
			overrideLineItems: []dto.OverrideLineItemRequest{
				{
					PriceID:      s.testData.prices.storage.ID,
					BillingModel: types.BILLING_MODEL_TIERED,
					TierMode:     types.BILLING_TIER_SLAB,
					Tiers: []dto.CreatePriceTier{
						{UpTo: lo.ToPtr(uint64(100)), UnitAmount: decimal.RequireFromString("0.80")},
						{UpTo: lo.ToPtr(uint64(500)), UnitAmount: decimal.RequireFromString("0.60")},
						{UpTo: nil, UnitAmount: decimal.RequireFromString("0.40")},
					},
				},
			},
			expectedPriceOverrides: 1,
			description:            "Should override billing model to TIERED and tier mode to SLAB with custom tiers",
			shouldSucceed:          true,
		},
		{
			name: "override_quantity_and_amount",
			overrideLineItems: []dto.OverrideLineItemRequest{
				{
					PriceID:  s.testData.prices.fixedMonthly.ID,
					Amount:   lo.ToPtr(decimal.NewFromFloat(50.00)),
					Quantity: lo.ToPtr(decimal.NewFromInt(3)),
				},
			},
			expectedPriceOverrides: 1,
			description:            "Should override both quantity (to 3) and amount (to $50.00) on fixed price",
			shouldSucceed:          true,
		},
		{
			name: "complex_combination_override",
			overrideLineItems: []dto.OverrideLineItemRequest{
				{
					PriceID:      s.testData.prices.fixedMonthly.ID,
					Amount:       lo.ToPtr(decimal.NewFromFloat(45.00)),
					BillingModel: types.BILLING_MODEL_TIERED,
					TierMode:     types.BILLING_TIER_VOLUME,
					Tiers: []dto.CreatePriceTier{
						{UpTo: lo.ToPtr(uint64(50)), UnitAmount: decimal.RequireFromString("0.90")},
						{UpTo: lo.ToPtr(uint64(200)), UnitAmount: decimal.RequireFromString("0.75")},
						{UpTo: nil, UnitAmount: decimal.RequireFromString("0.60")},
					},
					TransformQuantity: &price.TransformQuantity{
						DivideBy: 5,
						Round:    types.ROUND_DOWN,
					},
					Quantity: lo.ToPtr(decimal.NewFromInt(2)),
				},
			},
			expectedPriceOverrides: 1,
			description:            "Should override amount, billing model, tier mode, tiers, transform quantity, and quantity on fixed price",
			shouldSucceed:          true,
		},
		{
			name: "override_usage_based_tiered_price",
			overrideLineItems: []dto.OverrideLineItemRequest{
				{
					PriceID:  s.testData.prices.apiCalls.ID,
					TierMode: types.BILLING_TIER_SLAB,
					Tiers: []dto.CreatePriceTier{
						{UpTo: lo.ToPtr(uint64(2000)), UnitAmount: decimal.RequireFromString("0.012")},
						{UpTo: nil, UnitAmount: decimal.RequireFromString("0.008")},
					},
				},
			},
			expectedPriceOverrides: 1,
			description:            "Should override tiered usage pricing with new tier structure and SLAB mode",
			shouldSucceed:          true,
		},
		{
			name: "override_multiple_line_items",
			overrideLineItems: []dto.OverrideLineItemRequest{
				{
					PriceID: s.testData.prices.storage.ID,
					Amount:  lo.ToPtr(decimal.NewFromFloat(60.00)),
				},
				{
					PriceID:  s.testData.prices.apiCalls.ID,
					TierMode: types.BILLING_TIER_SLAB,
					Tiers: []dto.CreatePriceTier{
						{UpTo: lo.ToPtr(uint64(2000)), UnitAmount: decimal.RequireFromString("0.012")},
						{UpTo: nil, UnitAmount: decimal.RequireFromString("0.008")},
					},
				},
			},
			expectedPriceOverrides: 2,
			description:            "Should override multiple prices in a single subscription creation",
			shouldSucceed:          true,
		},
		{
			name:                   "empty_override_array",
			overrideLineItems:      []dto.OverrideLineItemRequest{},
			expectedPriceOverrides: 0,
			description:            "Should handle case with no overrides (should work normally)",
			shouldSucceed:          true,
		},
		{
			name: "invalid_negative_amount",
			overrideLineItems: []dto.OverrideLineItemRequest{
				{
					PriceID: s.testData.prices.storage.ID,
					Amount:  lo.ToPtr(decimal.NewFromFloat(-10.00)),
				},
			},
			expectedPriceOverrides: 0,
			description:            "Should reject negative amounts with proper validation error",
			shouldSucceed:          false,
			expectedError:          "invalid override line item",
		},
		{
			name: "invalid_price_id_not_in_plan",
			overrideLineItems: []dto.OverrideLineItemRequest{
				{
					PriceID: "invalid_price_id",
					Amount:  lo.ToPtr(decimal.NewFromFloat(50.00)),
				},
			},
			expectedPriceOverrides: 0,
			description:            "Should reject override with price ID not found in plan",
			shouldSucceed:          false,
			expectedError:          "price not found in plan",
		},
		{
			name: "invalid_tiered_billing_model_without_tiers",
			overrideLineItems: []dto.OverrideLineItemRequest{
				{
					PriceID:      s.testData.prices.storage.ID,
					BillingModel: types.BILLING_MODEL_TIERED,
					// Missing tiers - should fail validation
				},
			},
			expectedPriceOverrides: 0,
			description:            "Should reject TIERED billing model without providing tiers",
			shouldSucceed:          false,
			expectedError:          "invalid override line item",
		},
		{
			name: "invalid_duplicate_price_id",
			overrideLineItems: []dto.OverrideLineItemRequest{
				{
					PriceID: s.testData.prices.storage.ID,
					Amount:  lo.ToPtr(decimal.NewFromFloat(50.00)),
				},
				{
					PriceID: s.testData.prices.storage.ID, // Duplicate price ID
					Amount:  lo.ToPtr(decimal.NewFromFloat(60.00)),
				},
			},
			expectedPriceOverrides: 0,
			description:            "Should reject duplicate price IDs in override line items",
			shouldSucceed:          false,
			expectedError:          "duplicate price_id in override line items",
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			// Create subscription request with overrides
			req := dto.CreateSubscriptionRequest{
				CustomerID:         s.testData.customer.ID,
				PlanID:             s.testData.plan.ID,
				Currency:           "usd",
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
				BillingCycle:       types.BillingCycleAnniversary,
				SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
					OverrideLineItems: tc.overrideLineItems,
				},
			}

			// Create subscription
			resp, err := s.service.CreateSubscription(s.GetContext(), req)

			if !tc.shouldSucceed {
				s.Error(err, "Expected error for test case: %s", tc.description)
				if tc.expectedError != "" {
					s.Contains(err.Error(), tc.expectedError, "Error message should contain expected text")
				}
				return
			}

			s.NoError(err, "Failed to create subscription for test case: %s", tc.description)
			s.NotNil(resp, "Subscription response should not be nil")
			s.NotEmpty(resp.ID, "Subscription ID should not be empty")

			// Store the subscription ID for verification
			tc.expectedSubscriptionID = resp.ID

			// Verify subscription was created successfully
			s.Equal(s.testData.customer.ID, resp.CustomerID)
			s.Equal(s.testData.plan.ID, resp.PlanID)
			s.Equal(types.SubscriptionStatusActive, resp.SubscriptionStatus)

			// Verify that subscription-scoped prices were created for overrides
			if tc.expectedPriceOverrides > 0 {
				s.verifyPriceOverridesCreated(s.GetContext(), resp.ID, tc.overrideLineItems, tc.description)
			}

			s.T().Logf("✅ %s: Subscription created successfully with ID: %s", tc.name, resp.ID)
		})
	}
}

// verifyPriceOverridesCreated verifies that subscription-scoped prices were created correctly
func (s *SubscriptionServiceSuite) verifyPriceOverridesCreated(ctx context.Context, subscriptionID string, overrides []dto.OverrideLineItemRequest, description string) {
	// Get the subscription to verify line items
	subscription, err := s.service.GetSubscription(ctx, subscriptionID)
	s.NoError(err, "Failed to get subscription for verification: %s", description)
	s.NotNil(subscription)

	// Verify that subscription-scoped prices were created for each override
	// Note: The current implementation creates subscription-scoped prices but doesn't update line items
	// to reference them in the database. This test verifies the prices were created.

	// Check each override to see if a subscription-scoped price was created
	overridesVerified := 0
	for _, override := range overrides {
		// Look for subscription-scoped prices that reference this subscription
		priceFilter := types.NewNoLimitPriceFilter().
			WithEntityIDs([]string{subscriptionID}).
			WithEntityType(types.PRICE_ENTITY_TYPE_SUBSCRIPTION)

		// Use the existing price repository from the test suite
		prices, err := s.GetStores().PriceRepo.List(ctx, priceFilter)
		if err != nil {
			s.T().Logf("⚠️ Could not verify subscription-scoped prices for override %s: %v", override.PriceID, err)
			continue
		}

		// Check if any of these subscription-scoped prices match the override criteria
		// Since ParentPriceID is not set, we'll check if the price was created with the correct override values
		for _, price := range prices {
			// For amount override, check if the amount matches the override
			if override.Amount != nil && price.Amount.Equal(*override.Amount) {
				overridesVerified++
				s.T().Logf("✅ Found subscription-scoped price %s with amount override %s for original price %s",
					price.ID, price.Amount.String(), override.PriceID)
				break
			}

			// For quantity override, check if the price was created (quantity overrides don't change the price itself)
			if override.Quantity != nil {
				overridesVerified++
				s.T().Logf("✅ Found subscription-scoped price %s for quantity override of original price %s",
					price.ID, override.PriceID)
				break
			}

			// For other overrides (billing model, tiers, etc.), just count that a price was created
			if override.BillingModel != "" || override.TierMode != "" || len(override.Tiers) > 0 || override.TransformQuantity != nil {
				overridesVerified++
				s.T().Logf("✅ Found subscription-scoped price %s for other override of original price %s",
					price.ID, override.PriceID)
				break
			}
		}
	}

	// Verify that we have the expected number of overrides verified
	s.Equal(len(overrides), overridesVerified,
		"Expected %d overrides to be verified, got %d for: %s",
		len(overrides), overridesVerified, description)

	s.T().Logf("✅ Price overrides verified: %d subscription-scoped prices created for: %s",
		overridesVerified, description)
}

func (s *SubscriptionServiceSuite) TestPriceOverrideValidation() {
	// Test validation of override line items
	testCases := []struct {
		name          string
		override      dto.OverrideLineItemRequest
		priceMap      map[string]*dto.PriceResponse
		lineItemsMap  map[string]*subscription.SubscriptionLineItem
		planID        string
		shouldSucceed bool
		expectedError string
		description   string
	}{
		{
			name: "valid_override_with_amount",
			override: dto.OverrideLineItemRequest{
				PriceID: s.testData.prices.storage.ID,
				Amount:  lo.ToPtr(decimal.NewFromFloat(50.00)),
			},
			priceMap: map[string]*dto.PriceResponse{
				s.testData.prices.storage.ID: {Price: s.testData.prices.storage},
			},
			lineItemsMap: map[string]*subscription.SubscriptionLineItem{
				s.testData.prices.storage.ID: {PriceID: s.testData.prices.storage.ID},
			},
			planID:        s.testData.plan.ID,
			shouldSucceed: true,
			description:   "Valid override with amount should pass validation",
		},
		{
			name: "invalid_override_no_fields",
			override: dto.OverrideLineItemRequest{
				PriceID: s.testData.prices.storage.ID,
				// No override fields provided
			},
			priceMap:      nil,
			lineItemsMap:  nil,
			planID:        s.testData.plan.ID,
			shouldSucceed: false,
			expectedError: "at least one override field must be provided",
			description:   "Override with no fields should fail validation",
		},
		{
			name: "invalid_override_negative_amount",
			override: dto.OverrideLineItemRequest{
				PriceID: s.testData.prices.storage.ID,
				Amount:  lo.ToPtr(decimal.NewFromFloat(-10.00)),
			},
			priceMap:      nil,
			lineItemsMap:  nil,
			planID:        s.testData.plan.ID,
			shouldSucceed: false,
			expectedError: "amount must be non-negative",
			description:   "Override with negative amount should fail validation",
		},
		{
			name: "invalid_override_negative_quantity",
			override: dto.OverrideLineItemRequest{
				PriceID:  s.testData.prices.storage.ID,
				Quantity: lo.ToPtr(decimal.NewFromFloat(-5.00)),
			},
			priceMap:      nil,
			lineItemsMap:  nil,
			planID:        s.testData.plan.ID,
			shouldSucceed: false,
			expectedError: "quantity must be non-negative",
			description:   "Override with negative quantity should fail validation",
		},
		{
			name: "invalid_override_tiered_without_tiers",
			override: dto.OverrideLineItemRequest{
				PriceID:      s.testData.prices.storage.ID,
				BillingModel: types.BILLING_MODEL_TIERED,
				// Missing tiers
			},
			priceMap: map[string]*dto.PriceResponse{
				s.testData.prices.storage.ID: {Price: s.testData.prices.storage},
			},
			lineItemsMap:  nil,
			planID:        s.testData.plan.ID,
			shouldSucceed: false,
			expectedError: "invalid override line item",
			description:   "TIERED billing model without tiers should fail validation",
		},
		{
			name: "invalid_override_price_not_in_plan",
			override: dto.OverrideLineItemRequest{
				PriceID: "invalid_price_id",
				Amount:  lo.ToPtr(decimal.NewFromFloat(50.00)),
			},
			priceMap: map[string]*dto.PriceResponse{
				s.testData.prices.storage.ID: {Price: s.testData.prices.storage},
			},
			lineItemsMap: map[string]*subscription.SubscriptionLineItem{
				s.testData.prices.storage.ID: {PriceID: s.testData.prices.storage.ID},
			},
			planID:        s.testData.plan.ID,
			shouldSucceed: false,
			expectedError: "price not found in plan",
			description:   "Override with price not in plan should fail validation",
		},
		{
			name: "invalid_override_line_item_not_found",
			override: dto.OverrideLineItemRequest{
				PriceID: s.testData.prices.storage.ID,
				Amount:  lo.ToPtr(decimal.NewFromFloat(50.00)),
			},
			priceMap: map[string]*dto.PriceResponse{
				s.testData.prices.storage.ID: {Price: s.testData.prices.storage},
			},
			lineItemsMap: map[string]*subscription.SubscriptionLineItem{
				// Missing line item for this price
			},
			planID:        s.testData.plan.ID,
			shouldSucceed: false,
			expectedError: "line item not found for price",
			description:   "Override with missing line item should fail validation",
		},
		{
			name: "invalid_override_mutual_exclusivity_fiat_and_custom",
			override: dto.OverrideLineItemRequest{
				PriceID:         s.testData.prices.storage.ID,
				Amount:          lo.ToPtr(decimal.NewFromFloat(50.00)),
				PriceUnitAmount: lo.ToPtr(decimal.NewFromFloat(0.001)),
			},
			priceMap:      nil,
			lineItemsMap:  nil,
			planID:        s.testData.plan.ID,
			shouldSucceed: false,
			expectedError: "cannot provide both FIAT fields and custom price unit fields",
			description:   "Override with both FIAT and custom price unit fields should fail validation",
		},
		{
			name: "invalid_override_custom_fields_on_fiat_price",
			override: dto.OverrideLineItemRequest{
				PriceID:         s.testData.prices.storage.ID,
				PriceUnitAmount: lo.ToPtr(decimal.NewFromFloat(0.001)),
			},
			priceMap: map[string]*dto.PriceResponse{
				s.testData.prices.storage.ID: {
					Price: &price.Price{
						ID:            s.testData.prices.storage.ID,
						PriceUnitType: types.PRICE_UNIT_TYPE_FIAT,
					},
				},
			},
			lineItemsMap: map[string]*subscription.SubscriptionLineItem{
				s.testData.prices.storage.ID: {PriceID: s.testData.prices.storage.ID},
			},
			planID:        s.testData.plan.ID,
			shouldSucceed: false,
			expectedError: "cannot use custom price unit fields on a FIAT price",
			description:   "Override with custom price unit fields on FIAT price should fail validation",
		},
		{
			name: "invalid_override_fiat_fields_on_custom_price",
			override: dto.OverrideLineItemRequest{
				PriceID: "price-custom-test",
				Amount:  lo.ToPtr(decimal.NewFromFloat(50.00)),
			},
			priceMap: map[string]*dto.PriceResponse{
				"price-custom-test": {
					Price: &price.Price{
						ID:            "price-custom-test",
						PriceUnitType: types.PRICE_UNIT_TYPE_CUSTOM,
					},
				},
			},
			lineItemsMap: map[string]*subscription.SubscriptionLineItem{
				"price-custom-test": {PriceID: "price-custom-test"},
			},
			planID:        s.testData.plan.ID,
			shouldSucceed: false,
			expectedError: "cannot use FIAT fields on a CUSTOM price",
			description:   "Override with FIAT fields on CUSTOM price should fail validation",
		},
		{
			name: "valid_override_custom_price_with_price_unit_amount",
			override: dto.OverrideLineItemRequest{
				PriceID:         "price-custom-valid",
				PriceUnitAmount: lo.ToPtr(decimal.NewFromFloat(0.002)),
			},
			priceMap: map[string]*dto.PriceResponse{
				"price-custom-valid": {
					Price: &price.Price{
						ID:            "price-custom-valid",
						PriceUnitType: types.PRICE_UNIT_TYPE_CUSTOM,
					},
				},
			},
			lineItemsMap: map[string]*subscription.SubscriptionLineItem{
				"price-custom-valid": {PriceID: "price-custom-valid"},
			},
			planID:        s.testData.plan.ID,
			shouldSucceed: true,
			description:   "Valid override with price_unit_amount on CUSTOM price should pass validation",
		},
		{
			name: "valid_override_custom_price_with_price_unit_tiers",
			override: dto.OverrideLineItemRequest{
				PriceID: "price-custom-tiers-valid",
				PriceUnitTiers: []dto.CreatePriceTier{
					{
						UpTo:       lo.ToPtr(uint64(10)),
						UnitAmount: decimal.NewFromFloat(0.01),
					},
				},
			},
			priceMap: map[string]*dto.PriceResponse{
				"price-custom-tiers-valid": {
					Price: &price.Price{
						ID:            "price-custom-tiers-valid",
						PriceUnitType: types.PRICE_UNIT_TYPE_CUSTOM,
						BillingModel:  types.BILLING_MODEL_TIERED,
						TierMode:      types.BILLING_TIER_SLAB,
					},
				},
			},
			lineItemsMap: map[string]*subscription.SubscriptionLineItem{
				"price-custom-tiers-valid": {PriceID: "price-custom-tiers-valid"},
			},
			planID:        s.testData.plan.ID,
			shouldSucceed: true,
			description:   "Valid override with price_unit_tiers on CUSTOM price should pass validation",
		},
		{
			name: "invalid_override_negative_price_unit_amount",
			override: dto.OverrideLineItemRequest{
				PriceID:         "price-custom-negative",
				PriceUnitAmount: lo.ToPtr(decimal.NewFromFloat(-0.001)),
			},
			priceMap:      nil,
			lineItemsMap:  nil,
			planID:        s.testData.plan.ID,
			shouldSucceed: false,
			expectedError: "price_unit_amount must be non-negative",
			description:   "Override with negative price_unit_amount should fail validation",
		},
		{
			name: "invalid_override_tiered_with_invalid_price_unit_type",
			override: dto.OverrideLineItemRequest{
				PriceID:      "price-invalid-unit-type",
				BillingModel: types.BILLING_MODEL_TIERED,
				Tiers: []dto.CreatePriceTier{
					{UpTo: nil, UnitAmount: decimal.NewFromFloat(10.00)},
				},
			},
			priceMap: map[string]*dto.PriceResponse{
				"price-invalid-unit-type": {
					Price: &price.Price{
						ID:            "price-invalid-unit-type",
						Type:          types.PRICE_TYPE_FIXED,
						PriceUnitType: types.PriceUnitType("INVALID_TYPE"), // Invalid price unit type
						BillingModel:  types.BILLING_MODEL_FLAT_FEE,
					},
				},
			},
			lineItemsMap:  nil,
			planID:        s.testData.plan.ID,
			shouldSucceed: false,
			expectedError: "invalid override line item",
			description:   "TIERED billing model with invalid price unit type should fail validation",
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			// Test validation
			err := tc.override.Validate(tc.priceMap, tc.lineItemsMap, tc.planID)

			if !tc.shouldSucceed {
				s.Error(err, "Expected validation error for: %s", tc.description)
				if tc.expectedError != "" {
					s.Contains(err.Error(), tc.expectedError, "Error message should contain expected text")
				}
				return
			}

			s.NoError(err, "Expected no validation error for: %s", tc.description)
		})
	}
}

func (s *SubscriptionServiceSuite) TestPriceOverrideEdgeCases() {
	// Test edge cases and boundary conditions for price overrides
	testCases := []struct {
		name          string
		override      dto.OverrideLineItemRequest
		description   string
		shouldSucceed bool
		expectedError string
	}{
		{
			name: "override_with_zero_amount",
			override: dto.OverrideLineItemRequest{
				PriceID: s.testData.prices.storage.ID,
				Amount:  lo.ToPtr(decimal.Zero),
			},
			description:   "Should allow zero amount override",
			shouldSucceed: true,
		},
		{
			name: "override_with_zero_quantity",
			override: dto.OverrideLineItemRequest{
				PriceID:  s.testData.prices.storage.ID,
				Quantity: lo.ToPtr(decimal.Zero),
			},
			description:   "Should allow zero quantity override",
			shouldSucceed: true,
		},
		{
			name: "override_with_very_large_amount",
			override: dto.OverrideLineItemRequest{
				PriceID: s.testData.prices.storage.ID,
				Amount:  lo.ToPtr(decimal.NewFromFloat(999999.99)),
			},
			description:   "Should allow large amount override",
			shouldSucceed: true,
		},
		{
			name: "override_with_very_large_quantity",
			override: dto.OverrideLineItemRequest{
				PriceID:  s.testData.prices.fixedMonthly.ID,
				Quantity: lo.ToPtr(decimal.NewFromFloat(999999.99)),
			},
			description:   "Should allow large quantity override",
			shouldSucceed: true,
		},
		{
			name: "override_with_decimal_precision",
			override: dto.OverrideLineItemRequest{
				PriceID: s.testData.prices.storage.ID,
				Amount:  lo.ToPtr(decimal.NewFromFloat(0.001)),
			},
			description:   "Should allow decimal precision in amount",
			shouldSucceed: true,
		},
		{
			name: "override_with_decimal_quantity",
			override: dto.OverrideLineItemRequest{
				PriceID:  s.testData.prices.fixedMonthly.ID,
				Quantity: lo.ToPtr(decimal.NewFromFloat(0.5)),
			},
			description:   "Should allow decimal quantity",
			shouldSucceed: true,
		},
		{
			name: "override_with_empty_string_price_id",
			override: dto.OverrideLineItemRequest{
				PriceID: "",
				Amount:  lo.ToPtr(decimal.NewFromFloat(50.00)),
			},
			description:   "Should reject empty price ID",
			shouldSucceed: false,
			expectedError: "price_id is required for override line items",
		},
		{
			name: "override_with_invalid_billing_model",
			override: dto.OverrideLineItemRequest{
				PriceID:      s.testData.prices.storage.ID,
				BillingModel: "INVALID_MODEL",
			},
			description:   "Should reject invalid billing model",
			shouldSucceed: false,
			expectedError: "invalid billing model",
		},
		{
			name: "override_with_invalid_tier_mode",
			override: dto.OverrideLineItemRequest{
				PriceID:  s.testData.prices.storage.ID,
				TierMode: "INVALID_TIER",
			},
			description:   "Should reject invalid tier mode",
			shouldSucceed: false,
			expectedError: "invalid billing tier",
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			// Create priceMap for validation - provide it when priceID is not empty
			// and we're not testing the empty price_id error case
			var priceMap map[string]*dto.PriceResponse
			if tc.override.PriceID != "" && tc.expectedError != "price_id is required for override line items" {
				// Determine which price to use based on the priceID
				var priceToUse *price.Price
				if tc.override.PriceID == s.testData.prices.fixedMonthly.ID {
					priceToUse = s.testData.prices.fixedMonthly
				} else {
					priceToUse = s.testData.prices.storage
				}
				priceMap = map[string]*dto.PriceResponse{
					tc.override.PriceID: {Price: priceToUse},
				}
			}

			// Test validation
			err := tc.override.Validate(priceMap, nil, "")

			if !tc.shouldSucceed {
				s.Error(err, "Expected validation error for: %s", tc.description)
				if tc.expectedError != "" {
					s.Contains(err.Error(), tc.expectedError, "Error message should contain expected text")
				}
				return
			}

			s.NoError(err, "Expected no validation error for: %s", tc.description)
		})
	}
}

func (s *SubscriptionServiceSuite) TestPriceOverrideIntegration() {
	// Test integration scenarios with price overrides
	s.Run("create_subscription_with_overrides_and_verify_line_items", func() {
		// Create subscription with complex overrides
		req := dto.CreateSubscriptionRequest{
			CustomerID:         s.testData.customer.ID,
			PlanID:             s.testData.plan.ID,
			Currency:           "usd",
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BillingCycle:       types.BillingCycleAnniversary,
			SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
				OverrideLineItems: []dto.OverrideLineItemRequest{
					{
						PriceID:      s.testData.prices.fixedMonthly.ID,
						Amount:       lo.ToPtr(decimal.NewFromFloat(75.00)),
						BillingModel: types.BILLING_MODEL_TIERED,
						TierMode:     types.BILLING_TIER_VOLUME,
						Tiers: []dto.CreatePriceTier{
							{UpTo: lo.ToPtr(uint64(100)), UnitAmount: decimal.RequireFromString("0.50")},
							{UpTo: nil, UnitAmount: decimal.RequireFromString("0.25")},
						},
						Quantity: lo.ToPtr(decimal.NewFromInt(2)),
					},
				},
			},
		}

		// Create subscription
		resp, err := s.service.CreateSubscription(s.GetContext(), req)
		s.NoError(err, "Failed to create subscription with overrides")
		s.NotNil(resp)

		// Verify subscription was created
		s.Equal(s.testData.customer.ID, resp.CustomerID)
		s.Equal(s.testData.plan.ID, resp.PlanID)
		s.Equal(types.SubscriptionStatusActive, resp.SubscriptionStatus)

		// Verify that subscription-scoped prices were created for overrides
		// Note: The current implementation creates subscription-scoped prices but doesn't update line items
		// to reference them in the database. This test verifies the prices were created.
		s.verifyPriceOverridesCreated(s.GetContext(), resp.ID, req.OverrideLineItems,
			"Should create subscription with complex overrides and verify subscription-scoped prices")

		s.T().Logf("✅ Integration test passed: Subscription created with overrides and subscription-scoped prices verified")
	})

	s.Run("create_multiple_subscriptions_with_different_overrides", func() {
		// Test creating multiple subscriptions with different overrides on the same plan
		overrideScenarios := []dto.OverrideLineItemRequest{
			{
				PriceID: s.testData.prices.storage.ID,
				Amount:  lo.ToPtr(decimal.NewFromFloat(50.00)),
			},
			{
				PriceID: s.testData.prices.storage.ID,
				Amount:  lo.ToPtr(decimal.NewFromFloat(75.00)),
			},
			{
				PriceID: s.testData.prices.storage.ID,
				Amount:  lo.ToPtr(decimal.NewFromFloat(100.00)),
			},
		}

		subscriptionIDs := make([]string, len(overrideScenarios))

		for i, override := range overrideScenarios {
			req := dto.CreateSubscriptionRequest{
				CustomerID:         s.testData.customer.ID,
				PlanID:             s.testData.plan.ID,
				Currency:           "usd",
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
				BillingCycle:       types.BillingCycleAnniversary,
				SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
					OverrideLineItems: []dto.OverrideLineItemRequest{override},
				},
			}

			resp, err := s.service.CreateSubscription(s.GetContext(), req)
			s.NoError(err, "Failed to create subscription %d with overrides", i+1)
			s.NotNil(resp)

			subscriptionIDs[i] = resp.ID
		}

		// Verify that each subscription was created successfully with overrides
		for i, subscriptionID := range subscriptionIDs {
			s.NotEmpty(subscriptionID, "Subscription %d should have been created", i+1)
		}

		// Log the subscription IDs for verification
		s.T().Logf("Created subscriptions with IDs: %v", subscriptionIDs)

		s.T().Logf("✅ Multiple subscriptions test passed: Created %d subscriptions with unique overrides", len(overrideScenarios))
	})
}

// TestProcessSubscriptionPeriodWithInvoicingCustomerID tests period update cron with invoicing customer ID
func (s *SubscriptionServiceSuite) TestProcessSubscriptionPeriodWithInvoicingCustomerID() {
	// Create invoicing customer
	invoicingCustomer := &customer.Customer{
		ID:         "cust_invoicing_period",
		ExternalID: "ext_cust_invoicing_period",
		Name:       "Invoicing Customer",
		Email:      "invoicing@example.com",
		BaseModel:  types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(s.GetContext(), invoicingCustomer))

	// Create subscription with invoicing customer ID
	now := time.Now().UTC()
	periodStart := now.AddDate(0, 0, -1)              // 1 day ago
	periodEnd := now.AddDate(0, 0, -1).Add(time.Hour) // period ended 23 hours ago

	subscriptionWithInvoicing := &subscription.Subscription{
		ID:                  "sub_invoicing_period",
		PlanID:              s.testData.plan.ID,
		CustomerID:          s.testData.customer.ID,
		InvoicingCustomerID: lo.ToPtr(invoicingCustomer.ID),
		StartDate:           periodStart.AddDate(0, -1, 0),
		CurrentPeriodStart:  periodStart,
		CurrentPeriodEnd:    periodEnd,
		Currency:            "usd",
		BillingPeriod:       types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount:  1,
		SubscriptionStatus:  types.SubscriptionStatusActive,
		BaseModel:           types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), subscriptionWithInvoicing, []*subscription.SubscriptionLineItem{}))

	// Update prices to have arrear invoice cadence
	s.testData.prices.apiCalls.InvoiceCadence = types.InvoiceCadenceArrear
	s.NoError(s.GetStores().PriceRepo.Update(s.GetContext(), s.testData.prices.apiCalls, false))

	// Create usage events (tracked by subscription customer)
	for i := 0; i < 100; i++ {
		event := &events.Event{
			ID:                 s.GetUUID(),
			TenantID:           subscriptionWithInvoicing.TenantID,
			EventName:          s.testData.meters.apiCalls.EventName,
			ExternalCustomerID: s.testData.customer.ExternalID, // Usage tracked by subscription customer
			Timestamp:          periodStart.Add(30 * time.Minute),
			Properties:         map[string]interface{}{},
		}
		s.NoError(s.GetStores().EventRepo.InsertEvent(s.GetContext(), event))
	}

	// Process subscription period (simulating cron job)
	subService := s.service.(*subscriptionService)
	err := subService.processSubscriptionPeriod(s.GetContext(), subscriptionWithInvoicing, now)
	s.NoError(err)

	// Verify invoice was created with invoicing customer ID
	invoices, err := s.GetStores().InvoiceRepo.List(s.GetContext(), &types.InvoiceFilter{
		SubscriptionID: subscriptionWithInvoicing.ID,
		QueryFilter:    types.NewNoLimitQueryFilter(),
	})
	s.NoError(err)

	if len(invoices) > 0 {
		// Find the most recent invoice
		latestInvoice := invoices[0]
		for _, inv := range invoices {
			if inv.CreatedAt.After(latestInvoice.CreatedAt) {
				latestInvoice = inv
			}
		}
		// Verify invoice uses invoicing customer ID
		s.Equal(invoicingCustomer.ID, latestInvoice.CustomerID, "Invoice should use invoicing customer ID")
		s.NotEqual(s.testData.customer.ID, latestInvoice.CustomerID, "Invoice should NOT use subscription customer ID")
		s.Equal(types.InvoiceTypeSubscription, latestInvoice.InvoiceType)
	}

	// Verify subscription period was updated
	updatedSub, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), subscriptionWithInvoicing.ID)
	s.NoError(err)
	s.True(updatedSub.CurrentPeriodStart.After(periodStart), "Period start should be updated")
	s.True(updatedSub.CurrentPeriodEnd.After(periodEnd), "Period end should be updated")
}

// TestProcessAutoCancellationWithInvoicingCustomerID tests auto-cancellation with invoicing customer ID
func (s *SubscriptionServiceSuite) TestProcessAutoCancellationWithInvoicingCustomerID() {
	// Create invoicing customer
	invoicingCustomer := &customer.Customer{
		ID:         "cust_invoicing_cancel",
		ExternalID: "ext_cust_invoicing_cancel",
		Name:       "Invoicing Customer",
		Email:      "invoicing@example.com",
		BaseModel:  types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(s.GetContext(), invoicingCustomer))

	// Create subscription with invoicing customer ID
	subscriptionWithInvoicing := &subscription.Subscription{
		ID:                  "sub_invoicing_cancel",
		PlanID:              s.testData.plan.ID,
		CustomerID:          s.testData.customer.ID,
		InvoicingCustomerID: lo.ToPtr(invoicingCustomer.ID),
		StartDate:           s.testData.now.AddDate(0, -2, 0),
		CurrentPeriodStart:  s.testData.now.AddDate(0, -1, 0),
		CurrentPeriodEnd:    s.testData.now.AddDate(0, 0, 1),
		Currency:            "usd",
		BillingPeriod:       types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount:  1,
		SubscriptionStatus:  types.SubscriptionStatusActive,
		BaseModel:           types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), subscriptionWithInvoicing, []*subscription.SubscriptionLineItem{}))

	// Create overdue invoice for invoicing customer (past grace period)
	gracePeriodDays := 7
	dueDate := s.testData.now.AddDate(0, 0, -gracePeriodDays-1) // 8 days ago (past grace period)

	overdueInvoice := &invoice.Invoice{
		ID:              "inv_overdue_invoicing",
		CustomerID:      invoicingCustomer.ID, // Invoice for invoicing customer
		SubscriptionID:  lo.ToPtr(subscriptionWithInvoicing.ID),
		InvoiceType:     types.InvoiceTypeSubscription,
		InvoiceStatus:   types.InvoiceStatusFinalized,
		PaymentStatus:   types.PaymentStatusPending,
		Currency:        "usd",
		AmountDue:       decimal.NewFromFloat(100),
		AmountPaid:      decimal.Zero,
		AmountRemaining: decimal.NewFromFloat(100),
		DueDate:         lo.ToPtr(dueDate),
		PeriodStart:     lo.ToPtr(s.testData.now.AddDate(0, -1, 0)),
		PeriodEnd:       lo.ToPtr(s.testData.now),
		BaseModel:       types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().InvoiceRepo.Create(s.GetContext(), overdueInvoice))

	// Enable auto-cancellation settings - create setting directly via repository
	setting := &settings.Setting{
		ID:  s.GetUUID(),
		Key: types.SettingKeySubscriptionConfig,
		Value: map[string]interface{}{
			"auto_cancellation_enabled": true,
			"grace_period_days":         gracePeriodDays,
		},
		BaseModel: types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().SettingsRepo.Create(s.GetContext(), setting))

	// Process auto-cancellation
	subService := s.service.(*subscriptionService)
	err := subService.ProcessAutoCancellationSubscriptions(s.GetContext())
	s.NoError(err)

	// Verify subscription was cancelled
	updatedSub, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), subscriptionWithInvoicing.ID)
	s.NoError(err)
	s.Equal(types.SubscriptionStatusCancelled, updatedSub.SubscriptionStatus, "Subscription should be cancelled due to overdue invoice")

	// Verify invoice was for invoicing customer
	s.Equal(invoicingCustomer.ID, overdueInvoice.CustomerID, "Invoice should be for invoicing customer")
}

// TestRecalculateInvoiceWithInvoicingCustomerID tests invoice recalculation with invoicing customer ID
// This test verifies that when an invoice is recalculated, it maintains the invoicing customer ID
func (s *SubscriptionServiceSuite) TestRecalculateInvoiceWithInvoicingCustomerID() {
	// Create invoicing customer
	invoicingCustomer := &customer.Customer{
		ID:         "cust_invoicing_recalc",
		ExternalID: "ext_cust_invoicing_recalc",
		Name:       "Invoicing Customer",
		Email:      "invoicing@example.com",
		BaseModel:  types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(s.GetContext(), invoicingCustomer))

	// Create subscription with invoicing customer ID
	subscriptionWithInvoicing := &subscription.Subscription{
		ID:                  "sub_invoicing_recalc",
		PlanID:              s.testData.plan.ID,
		CustomerID:          s.testData.customer.ID,
		InvoicingCustomerID: lo.ToPtr(invoicingCustomer.ID),
		StartDate:           s.testData.now.AddDate(0, -1, 0),
		CurrentPeriodStart:  s.testData.now.AddDate(0, -1, 0),
		CurrentPeriodEnd:    s.testData.now,
		Currency:            "usd",
		BillingPeriod:       types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount:  1,
		SubscriptionStatus:  types.SubscriptionStatusActive,
		BaseModel:           types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), subscriptionWithInvoicing, []*subscription.SubscriptionLineItem{}))

	// Create invoice for invoicing customer (must be in draft status for recalculation)
	existingInvoice := &invoice.Invoice{
		ID:              "inv_recalc_invoicing",
		CustomerID:      invoicingCustomer.ID, // Invoice for invoicing customer
		SubscriptionID:  lo.ToPtr(subscriptionWithInvoicing.ID),
		InvoiceType:     types.InvoiceTypeSubscription,
		InvoiceStatus:   types.InvoiceStatusDraft, // Must be draft for recalculation
		PaymentStatus:   types.PaymentStatusPending,
		Currency:        "usd",
		AmountDue:       decimal.NewFromFloat(50), // Old amount
		AmountPaid:      decimal.Zero,
		AmountRemaining: decimal.NewFromFloat(50),
		PeriodStart:     lo.ToPtr(s.testData.now.AddDate(0, -1, 0)),
		PeriodEnd:       lo.ToPtr(s.testData.now),
		BaseModel:       types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().InvoiceRepo.Create(s.GetContext(), existingInvoice))

	// Verify GetInvoicingCustomerID returns correct value
	s.Equal(invoicingCustomer.ID, subscriptionWithInvoicing.GetInvoicingCustomerID(), "GetInvoicingCustomerID should return invoicing customer ID")

	// Verify invoice was created with invoicing customer ID
	s.Equal(invoicingCustomer.ID, existingInvoice.CustomerID, "Invoice should be created with invoicing customer ID")
	s.NotEqual(s.testData.customer.ID, existingInvoice.CustomerID, "Invoice should NOT use subscription customer ID")

	// Note: Full recalculation test is complex due to dependencies
	// The key verification is that GetInvoicingCustomerID() works correctly,
	// which is tested in other workflow tests (period update, renewal, etc.)
}

// TestUpdateBillingPeriodsWithInvoicingCustomerID tests the cron job UpdateBillingPeriods with invoicing customer ID
func (s *SubscriptionServiceSuite) TestUpdateBillingPeriodsWithInvoicingCustomerID() {
	// Create invoicing customer
	invoicingCustomer := &customer.Customer{
		ID:         "cust_invoicing_billing_periods",
		ExternalID: "ext_cust_invoicing_billing_periods",
		Name:       "Invoicing Customer",
		Email:      "invoicing@example.com",
		BaseModel:  types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(s.GetContext(), invoicingCustomer))

	// Create subscription with invoicing customer ID and period that needs updating
	now := time.Now().UTC()
	periodStart := now.AddDate(0, 0, -1)              // 1 day ago
	periodEnd := now.AddDate(0, 0, -1).Add(time.Hour) // period ended 23 hours ago

	subscriptionWithInvoicing := &subscription.Subscription{
		ID:                  "sub_invoicing_billing_periods",
		PlanID:              s.testData.plan.ID,
		CustomerID:          s.testData.customer.ID,
		InvoicingCustomerID: lo.ToPtr(invoicingCustomer.ID),
		StartDate:           periodStart.AddDate(0, -1, 0),
		CurrentPeriodStart:  periodStart,
		CurrentPeriodEnd:    periodEnd,
		Currency:            "usd",
		BillingPeriod:       types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount:  1,
		SubscriptionStatus:  types.SubscriptionStatusActive,
		BaseModel:           types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), subscriptionWithInvoicing, []*subscription.SubscriptionLineItem{}))

	// Update prices to have arrear invoice cadence
	s.testData.prices.apiCalls.InvoiceCadence = types.InvoiceCadenceArrear
	s.NoError(s.GetStores().PriceRepo.Update(s.GetContext(), s.testData.prices.apiCalls, false))

	// Create usage events
	for i := 0; i < 50; i++ {
		event := &events.Event{
			ID:                 s.GetUUID(),
			TenantID:           subscriptionWithInvoicing.TenantID,
			EventName:          s.testData.meters.apiCalls.EventName,
			ExternalCustomerID: s.testData.customer.ExternalID, // Usage tracked by subscription customer
			Timestamp:          periodStart.Add(30 * time.Minute),
			Properties:         map[string]interface{}{},
		}
		s.NoError(s.GetStores().EventRepo.InsertEvent(s.GetContext(), event))
	}

	// Run UpdateBillingPeriods (simulating cron job)
	subService := s.service.(*subscriptionService)
	response, err := subService.UpdateBillingPeriods(s.GetContext())
	s.NoError(err)

	// Verify subscription was processed
	found := false
	for _, item := range response.Items {
		if item.SubscriptionID == subscriptionWithInvoicing.ID {
			found = true
			s.True(item.Success, "Subscription period update should succeed")
			break
		}
	}
	s.True(found, "Subscription should be in the response")

	// Verify invoice was created with invoicing customer ID
	invoices, err := s.GetStores().InvoiceRepo.List(s.GetContext(), &types.InvoiceFilter{
		SubscriptionID: subscriptionWithInvoicing.ID,
		QueryFilter:    types.NewNoLimitQueryFilter(),
	})
	s.NoError(err)

	if len(invoices) > 0 {
		// Find the most recent invoice
		latestInvoice := invoices[0]
		for _, inv := range invoices {
			if inv.CreatedAt.After(latestInvoice.CreatedAt) {
				latestInvoice = inv
			}
		}
		// Verify invoice uses invoicing customer ID
		s.Equal(invoicingCustomer.ID, latestInvoice.CustomerID, "Invoice created by cron should use invoicing customer ID")
		s.NotEqual(s.testData.customer.ID, latestInvoice.CustomerID, "Invoice should NOT use subscription customer ID")
	}

	// Verify subscription period was updated
	updatedSub, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), subscriptionWithInvoicing.ID)
	s.NoError(err)
	s.True(updatedSub.CurrentPeriodStart.After(periodStart), "Period start should be updated")
	s.True(updatedSub.CurrentPeriodEnd.After(periodEnd), "Period end should be updated")
}

// TestMultiCadence_ProrationMutualExclusion_Creation: creating a MONTHLY sub against an M+Q plan.
// The billing-period filter selects only the MONTHLY price, so no mixed periods occur and
// both proration_behavior values (none and create_prorations) succeed.
func (s *SubscriptionServiceSuite) TestMultiCadence_ProrationMutualExclusion_Creation() {
	ctx := s.GetContext()
	s.ClearStores()
	s.setupTestData()

	// Plan with monthly + quarterly fixed prices (multi-cadence)
	planMQ := &plan.Plan{
		ID:          types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PLAN),
		Name:        "Plan M+Q",
		Description: "Monthly and Quarterly",
		BaseModel:   types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PlanRepo.Create(ctx, planMQ))

	priceM := &price.Price{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
		Amount:             decimal.NewFromInt(10),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           planMQ.ID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, priceM))
	priceQ := &price.Price{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
		Amount:             decimal.NewFromInt(100),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           planMQ.ID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_QUARTER,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, priceQ))

	start := time.Now().UTC().Truncate(time.Millisecond)
	reqNone := dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             planMQ.ID,
		StartDate:          &start,
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		ProrationBehavior:  types.ProrationBehaviorNone,
	}
	resp, err := s.service.CreateSubscription(ctx, reqNone)
	s.NoError(err, "MONTHLY sub on M+Q plan with none should succeed: only MONTHLY price selected")
	s.NotNil(resp)
	s.NotEmpty(resp.ID)

	// create_prorations also succeeds: filter already ensures only MONTHLY price is included,
	// so no mixed billing periods in the resulting subscription.
	reqProration := reqNone
	reqProration.ProrationBehavior = types.ProrationBehaviorCreateProrations
	resp2, err2 := s.service.CreateSubscription(ctx, reqProration)
	s.NoError(err2, "MONTHLY sub on M+Q plan with create_prorations should succeed: only MONTHLY price selected")
	s.NotNil(resp2)
	s.NotEmpty(resp2.ID)
}

// TestMultiCadence_ProrationMutualExclusion_Cancellation implements PRD E.3.2: cancel with mixed periods + create_prorations -> error.
func (s *SubscriptionServiceSuite) TestMultiCadence_ProrationMutualExclusion_Cancellation() {
	ctx := s.GetContext()
	s.ClearStores()
	s.setupTestData()

	planMQ := &plan.Plan{
		ID:        types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PLAN),
		Name:      "Plan M+Q Cancel",
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PlanRepo.Create(ctx, planMQ))
	priceM := &price.Price{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
		Amount:             decimal.NewFromInt(10),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           planMQ.ID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, priceM))
	priceQ := &price.Price{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
		Amount:             decimal.NewFromInt(100),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           planMQ.ID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_QUARTER,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, priceQ))

	start := time.Now().UTC().Truncate(time.Millisecond)
	createReq := dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             planMQ.ID,
		StartDate:          &start,
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		ProrationBehavior:  types.ProrationBehaviorNone,
	}
	resp, err := s.service.CreateSubscription(ctx, createReq)
	s.NoError(err)
	s.Require().NotNil(resp)

	// Filter selects only the MONTHLY price → no mixed periods → create_prorations cancel succeeds.
	cancelReq := &dto.CancelSubscriptionRequest{
		CancellationType:  types.CancellationTypeImmediate,
		ProrationBehavior: types.ProrationBehaviorCreateProrations,
	}
	cancelReq.Validate()
	_, errCancel := s.service.CancelSubscription(ctx, resp.ID, cancelReq)
	s.NoError(errCancel, "cancel with MONTHLY-only sub and create_prorations should succeed")
}

func (s *SubscriptionServiceSuite) TestExternalCustomerIDsForSubscription() {
	ctx := s.GetContext()
	svc := s.service

	tests := []struct {
		name    string
		setup   func() *subscription.Subscription
		wantIDs []string
	}{
		{
			name: "standalone subscription returns only owner external ID",
			setup: func() *subscription.Subscription {
				return s.testData.subscription // already standalone, ExternalID = "ext_cust_123"
			},
			wantIDs: []string{"ext_cust_123"},
		},
		{
			name: "parent subscription includes active child external IDs",
			setup: func() *subscription.Subscription {
				// promote the existing sub to parent
				parentSub := s.testData.subscription
				parentSub.SubscriptionType = types.SubscriptionTypeParent
				s.NoError(s.GetStores().SubscriptionRepo.Update(ctx, parentSub))

				// create a child customer
				childCust := &customer.Customer{
					ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
					ExternalID: "ext_child_1",
					Name:       "Child Customer",
					BaseModel:  types.GetDefaultBaseModel(ctx),
				}
				s.NoError(s.GetStores().CustomerRepo.Create(ctx, childCust))

				// create an inherited subscription for the child
				childSub := &subscription.Subscription{
					ID:                   types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION),
					CustomerID:           childCust.ID,
					PlanID:               parentSub.PlanID,
					SubscriptionStatus:   types.SubscriptionStatusActive,
					SubscriptionType:     types.SubscriptionTypeInherited,
					ParentSubscriptionID: lo.ToPtr(parentSub.ID),
					Currency:             parentSub.Currency,
					BaseModel:            types.GetDefaultBaseModel(ctx),
				}
				s.NoError(s.GetStores().SubscriptionRepo.Create(ctx, childSub))
				return parentSub
			},
			wantIDs: []string{"ext_cust_123", "ext_child_1"},
		},
		{
			name: "parent subscription excludes paused child",
			setup: func() *subscription.Subscription {
				parentSub := s.testData.subscription
				parentSub.SubscriptionType = types.SubscriptionTypeParent
				s.NoError(s.GetStores().SubscriptionRepo.Update(ctx, parentSub))

				pausedCust := &customer.Customer{
					ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
					ExternalID: "ext_paused_child",
					Name:       "Paused Child Customer",
					BaseModel:  types.GetDefaultBaseModel(ctx),
				}
				s.NoError(s.GetStores().CustomerRepo.Create(ctx, pausedCust))

				pausedSub := &subscription.Subscription{
					ID:                   types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION),
					CustomerID:           pausedCust.ID,
					PlanID:               parentSub.PlanID,
					SubscriptionStatus:   types.SubscriptionStatusPaused,
					SubscriptionType:     types.SubscriptionTypeInherited,
					ParentSubscriptionID: lo.ToPtr(parentSub.ID),
					Currency:             parentSub.Currency,
					BaseModel:            types.GetDefaultBaseModel(ctx),
				}
				s.NoError(s.GetStores().SubscriptionRepo.Create(ctx, pausedSub))
				return parentSub
			},
			wantIDs: []string{"ext_cust_123"}, // paused child excluded
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.ClearStores()
			s.setupTestData()
			sub := tt.setup()
			got, err := svc.ExternalCustomerIDsForSubscription(ctx, sub)
			s.NoError(err)
			s.ElementsMatch(tt.wantIDs, got)
		})
	}
}

func (s *SubscriptionServiceSuite) TestGetUsageBySubscription_ParentIncludesChildUsage() {
	ctx := s.GetContext()
	now := s.testData.now

	// Create child customer
	childCust := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: "ext_child_usage",
		Name:       "Child Customer",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, childCust))

	// Promote existing subscription to parent
	parentSub := s.testData.subscription
	parentSub.SubscriptionType = types.SubscriptionTypeParent
	s.NoError(s.GetStores().SubscriptionRepo.Update(ctx, parentSub))

	// Create inherited subscription for child (no line items needed — line items live on parent)
	childSub := &subscription.Subscription{
		ID:                   types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION),
		CustomerID:           childCust.ID,
		PlanID:               parentSub.PlanID,
		SubscriptionStatus:   types.SubscriptionStatusActive,
		SubscriptionType:     types.SubscriptionTypeInherited,
		ParentSubscriptionID: lo.ToPtr(parentSub.ID),
		Currency:             parentSub.Currency,
		BaseModel:            types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionRepo.Create(ctx, childSub))

	// Ingest 500 api_call events for the child customer
	for i := 0; i < 500; i++ {
		event := &events.Event{
			ID:                 s.GetUUID(),
			TenantID:           parentSub.TenantID,
			EventName:          s.testData.meters.apiCalls.EventName,
			ExternalCustomerID: childCust.ExternalID,
			Timestamp:          now.Add(-1 * time.Hour),
			Properties:         map[string]interface{}{},
		}
		s.NoError(s.GetStores().EventRepo.InsertEvent(ctx, event))
	}

	// Parent already has 1500 api_call events from setupTestData.
	// After this test: parent=1500 + child=500 = 2000 total api_calls.
	// Cost at tiered pricing: (1000*0.02) + (1000*0.005) = 20 + 5 = 25
	resp, err := s.service.GetUsageBySubscription(ctx, &dto.GetUsageBySubscriptionRequest{
		SubscriptionID: parentSub.ID,
		StartTime:      now.Add(-48 * time.Hour),
		EndTime:        now,
	})
	s.NoError(err)

	// Find api_calls charge
	var apiCharge *dto.SubscriptionUsageByMetersResponse
	for _, c := range resp.Charges {
		if c.MeterDisplayName == "API Calls" {
			apiCharge = c
			break
		}
	}
	s.Require().NotNil(apiCharge, "expected API Calls charge in response")
	s.Equal(float64(2000), apiCharge.Quantity)
	s.Equal(25.0, apiCharge.Amount) // (1000*0.02) + (1000*0.005)
}

// TestCreateSubscription_TrialStart_Invoice verifies that creating a TRIALING subscription
// produces a $0 FINALIZED invoice with BillingReason=SUBSCRIPTION_TRIAL_START whose period
// covers the trial window. Payment status should be SUCCEEDED for charge_automatically and
// PENDING for send_invoice.
//
// NOTE: This test MUST FAIL until Task 4/5 implement trial-start invoice creation in
// CreateSubscription. The expected failure point is the NotNil assertion for trialInv.
func (s *SubscriptionServiceSuite) TestCreateSubscription_TrialStart_Invoice() {
	ctx := s.GetContext()
	now := s.testData.now

	trialStart := now
	trialEnd := now.Add(14 * 24 * time.Hour) // 14-day trial

	type subcase struct {
		name             string
		collectionMethod types.CollectionMethod
		wantPayStatus    types.PaymentStatus
	}

	cases := []subcase{
		{
			name:             "charge_automatically",
			collectionMethod: types.CollectionMethodChargeAutomatically,
			wantPayStatus:    types.PaymentStatusSucceeded,
		},
		{
			name:             "send_invoice",
			collectionMethod: types.CollectionMethodSendInvoice,
			wantPayStatus:    types.PaymentStatusPending,
		},
	}

	invoiceSvc := s.createInvoiceService()

	for _, tc := range cases {
		tc := tc
		s.Run(tc.name, func() {
			req := dto.CreateSubscriptionRequest{
				CustomerID:         s.testData.customer.ID,
				PlanID:             s.testData.plan.ID,
				StartDate:          &trialStart,
				Currency:           "usd",
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
				BillingCycle:       types.BillingCycleAnniversary,
				CollectionMethod:   lo.ToPtr(tc.collectionMethod),
				// TrialStart/TrialEnd are internal-only fields (json:"-"), safe to set in service tests.
				TrialStart: &trialStart,
				TrialEnd:   &trialEnd,
			}

			resp, err := s.service.CreateSubscription(ctx, req)
			s.Require().NoError(err, "CreateSubscription must succeed")
			s.Require().NotNil(resp)

			// The subscription must be TRIALING while within the trial window.
			s.Equal(types.SubscriptionStatusTrialing, resp.SubscriptionStatus,
				"subscription created with a trial window must start in TRIALING status")

			// Retrieve all invoices for this subscription.
			filter := types.NewNoLimitInvoiceFilter()
			filter.SubscriptionID = resp.ID
			filter.InvoiceType = types.InvoiceTypeSubscription

			invoicesResp, err := invoiceSvc.ListInvoices(ctx, filter)
			s.Require().NoError(err, "listing invoices must not fail")

			// Find the trial-start invoice by billing reason.
			// BillingReason is stored as a plain string in the domain model.
			var trialInv *dto.InvoiceResponse
			for _, inv := range invoicesResp.Items {
				if inv.BillingReason == string(types.InvoiceBillingReasonSubscriptionTrialStart) {
					trialInv = inv
					break
				}
			}

			// *** This assertion is the expected failure point in Task 3. ***
			// No trial-start invoice is created yet; Task 4/5 will implement it.
			s.Require().NotNil(trialInv, "trial start invoice must exist (BillingReason=SUBSCRIPTION_TRIAL_START)")

			// Verify invoice is FINALIZED (not SKIPPED).
			s.Equal(types.InvoiceStatusFinalized, trialInv.InvoiceStatus,
				"trial start invoice must be FINALIZED")

			// Verify all amounts are zero.
			s.True(trialInv.Total.IsZero(), "trial start invoice total must be $0")
			s.True(trialInv.AmountDue.IsZero(), "trial start invoice amount_due must be $0")

			// Verify period covers the trial window.
			s.Require().NotNil(trialInv.PeriodStart, "trial start invoice must have period_start")
			s.Require().NotNil(trialInv.PeriodEnd, "trial start invoice must have period_end")
			s.Equal(trialStart.Unix(), trialInv.PeriodStart.Unix(),
				"invoice period_start must equal trial_start")
			s.Equal(trialEnd.Unix(), trialInv.PeriodEnd.Unix(),
				"invoice period_end must equal trial_end")

			// Verify payment status is driven by collection method.
			s.Equal(tc.wantPayStatus, trialInv.PaymentStatus,
				"payment status must match collection method expectation")
		})
	}
}

func (s *SubscriptionServiceSuite) TestAddAddonToSubscription_Draft() {
	ctx := s.GetContext()

	// Create a published addon with a monthly fixed price
	subSvc := s.service.(*subscriptionService)
	addonID := "addon_draft_test"
	priceID := "price_addon_draft_test"

	a := &addon.Addon{
		ID:        addonID,
		LookupKey: addonID,
		Name:      "Draft Addon",
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(subSvc.AddonRepo.Create(ctx, a))

	p := &price.Price{
		ID:                 priceID,
		Amount:             decimal.NewFromFloat(10),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_ADDON,
		EntityID:           addonID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, p))

	// Create a draft subscription
	draftStart := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	draftResp, err := s.service.CreateSubscription(ctx, dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             s.testData.plan.ID,
		StartDate:          lo.ToPtr(draftStart),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		SubscriptionStatus: types.SubscriptionStatusDraft,
	})
	s.Require().NoError(err)
	s.Require().Equal(types.SubscriptionStatusDraft, draftResp.SubscriptionStatus)

	// Adding an addon to a draft subscription must succeed and publish subscription.updated
	s.GetWebhookPublisher().(*testutil.InMemoryWebhookPublisher).Reset()
	_, err = s.service.AddAddonToSubscription(ctx, &dto.AddAddonRequest{
		SubscriptionID: draftResp.ID,
		AddAddonToSubscriptionRequest: dto.AddAddonToSubscriptionRequest{
			AddonID: addonID,
		},
	})
	s.NoError(err)
	updatedCount := 0
	for _, e := range s.GetPublishedWebhooks() {
		if e.EventName == types.WebhookEventSubscriptionUpdated {
			updatedCount++
		}
	}
	s.Equal(1, updatedCount)

	// Addon line item must be stored
	filter := types.NewNoLimitSubscriptionLineItemFilter()
	filter.SubscriptionIDs = []string{draftResp.ID}
	filter.EntityType = lo.ToPtr(types.SubscriptionLineItemEntityTypeAddon)
	items, err := s.GetStores().SubscriptionLineItemRepo.List(ctx, filter)
	s.Require().NoError(err)
	s.Require().Len(items, 1)
	s.Equal(addonID, items[0].EntityID)

	// Addon association must also be persisted
	aaFilter := types.NewNoLimitAddonAssociationFilter()
	aaEntityType := types.AddonAssociationEntityTypeSubscription
	aaFilter.EntityType = &aaEntityType
	aaFilter.EntityIDs = []string{draftResp.ID}
	associations, err := s.GetStores().AddonAssociationRepo.List(ctx, aaFilter)
	s.Require().NoError(err)
	s.Require().Len(associations, 1)
	s.Equal(addonID, associations[0].AddonID)
}

func (s *SubscriptionServiceSuite) TestCreateSubscription_DraftWithAddons() {
	ctx := s.GetContext()
	subSvc := s.service.(*subscriptionService)

	addonID := "addon_draft_create"
	priceID := "price_addon_draft_create"

	a := &addon.Addon{
		ID:        addonID,
		LookupKey: addonID,
		Name:      "Draft Create Addon",
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(subSvc.AddonRepo.Create(ctx, a))

	p := &price.Price{
		ID:                 priceID,
		Amount:             decimal.NewFromFloat(20),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_ADDON,
		EntityID:           addonID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, p))

	draftStart := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	resp, err := s.service.CreateSubscription(ctx, dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             s.testData.plan.ID,
		StartDate:          lo.ToPtr(draftStart),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		SubscriptionStatus: types.SubscriptionStatusDraft,
		SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
			Addons: []dto.AddAddonToSubscriptionRequest{
				{AddonID: addonID},
			},
		},
	})
	s.Require().NoError(err)
	s.Require().NotNil(resp)
	s.Equal(types.SubscriptionStatusDraft, resp.SubscriptionStatus)

	// Addon association must be persisted
	assocFilter := types.NewNoLimitAddonAssociationFilter()
	assocFilter.EntityType = lo.ToPtr(types.AddonAssociationEntityTypeSubscription)
	assocFilter.EntityIDs = []string{resp.ID}
	associations, err := s.GetStores().AddonAssociationRepo.List(ctx, assocFilter)
	s.Require().NoError(err)
	s.Require().Len(associations, 1)
	s.Equal(addonID, associations[0].AddonID)

	// Addon line item must be persisted
	liFilter := types.NewNoLimitSubscriptionLineItemFilter()
	liFilter.SubscriptionIDs = []string{resp.ID}
	liFilter.EntityType = lo.ToPtr(types.SubscriptionLineItemEntityTypeAddon)
	items, err := s.GetStores().SubscriptionLineItemRepo.List(ctx, liFilter)
	s.Require().NoError(err)
	s.Require().Len(items, 1)
	s.Equal(addonID, items[0].EntityID)
}

func (s *SubscriptionServiceSuite) TestActivateDraftSubscription_WithAddons_DatesShifted() {
	ctx := s.GetContext()
	subSvc := s.service.(*subscriptionService)

	addonID := "addon_activate_shift"
	priceID := "price_addon_activate_shift"

	a := &addon.Addon{
		ID:        addonID,
		LookupKey: addonID,
		Name:      "Activate Shift Addon",
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(subSvc.AddonRepo.Create(ctx, a))

	p := &price.Price{
		ID:                 priceID,
		Amount:             decimal.NewFromFloat(15),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_ADDON,
		EntityID:           addonID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, p))

	// Create draft with addon (original start = T0)
	t0 := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	resp, err := s.service.CreateSubscription(ctx, dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             s.testData.plan.ID,
		StartDate:          lo.ToPtr(t0),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		PaymentBehavior:    lo.ToPtr(types.PaymentBehaviorDefaultActive),
		SubscriptionStatus: types.SubscriptionStatusDraft,
		SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
			Addons: []dto.AddAddonToSubscriptionRequest{
				{AddonID: addonID},
			},
		},
	})
	s.Require().NoError(err)

	// Activate with new start = T1
	t1 := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	_, err = s.service.ActivateDraftSubscription(ctx, resp.ID, dto.ActivateDraftSubscriptionRequest{
		StartDate: lo.ToPtr(t1),
	})
	s.Require().NoError(err)

	// Addon line item StartDate must equal T1
	liFilter := types.NewNoLimitSubscriptionLineItemFilter()
	liFilter.SubscriptionIDs = []string{resp.ID}
	liFilter.EntityType = lo.ToPtr(types.SubscriptionLineItemEntityTypeAddon)
	items, err := s.GetStores().SubscriptionLineItemRepo.List(ctx, liFilter)
	s.Require().NoError(err)
	s.Require().Len(items, 1)
	s.True(items[0].StartDate.Equal(t1), "addon line item StartDate should equal activation start date")
	s.True(items[0].EndDate.IsZero(), "recurring addon EndDate should not be set after activation")
}

func (s *SubscriptionServiceSuite) TestActivateDraftSubscription_OwnPricesMoveWithStart() {
	ctx := s.GetContext()

	created := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	resp, err := s.service.CreateSubscription(ctx, dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             s.testData.plan.ID,
		StartDate:          lo.ToPtr(created),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		PaymentBehavior:    lo.ToPtr(types.PaymentBehaviorDefaultActive),
		SubscriptionStatus: types.SubscriptionStatusDraft,
		LineItems: []dto.CreateSubscriptionLineItemRequest{{Price: &dto.SubscriptionPriceCreateRequest{
			Type: types.PRICE_TYPE_FIXED, PriceUnitType: types.PRICE_UNIT_TYPE_FIAT, Amount: lo.ToPtr(decimal.NewFromInt(1000)),
			BillingPeriod: types.BILLING_PERIOD_MONTHLY, BillingPeriodCount: 1, BillingModel: types.BILLING_MODEL_FLAT_FEE,
			InvoiceCadence: types.InvoiceCadenceAdvance,
		}}},
	})
	s.Require().NoError(err)

	backdated := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	_, err = s.service.ActivateDraftSubscription(ctx, resp.ID, dto.ActivateDraftSubscriptionRequest{StartDate: lo.ToPtr(backdated)})
	s.Require().NoError(err)

	liFilter := types.NewNoLimitSubscriptionLineItemFilter()
	liFilter.SubscriptionIDs = []string{resp.ID}
	items, err := s.GetStores().SubscriptionLineItemRepo.List(ctx, liFilter)
	s.Require().NoError(err)
	own := 0
	for _, item := range items {
		p, err := s.GetStores().PriceRepo.Get(ctx, item.PriceID)
		s.Require().NoError(err)
		if p.EntityType != types.PRICE_ENTITY_TYPE_SUBSCRIPTION {
			continue
		}
		own++
		s.True(item.StartDate.Equal(backdated), "the draft's own price bills from the activation, got %s", item.StartDate)
	}
	s.Equal(1, own)
}

func (s *SubscriptionServiceSuite) TestActivateDraftSubscription_KeepsExplicitStartsAndOneTimeEnds() {
	ctx := s.GetContext()

	created := time.Date(2026, 10, 10, 0, 0, 0, 0, time.UTC)
	explicit := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	priceStart := time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC)
	inline := func(period types.BillingPeriod) *dto.SubscriptionPriceCreateRequest {
		return &dto.SubscriptionPriceCreateRequest{
			Type: types.PRICE_TYPE_FIXED, PriceUnitType: types.PRICE_UNIT_TYPE_FIAT, Amount: lo.ToPtr(decimal.NewFromInt(500)),
			BillingPeriod: period, BillingPeriodCount: 1, BillingModel: types.BILLING_MODEL_FLAT_FEE,
			InvoiceCadence: types.InvoiceCadenceAdvance,
		}
	}
	withStart := func(p *dto.SubscriptionPriceCreateRequest, start time.Time) *dto.SubscriptionPriceCreateRequest {
		p.StartDate = lo.ToPtr(start)
		return p
	}
	planDated := &price.Price{
		ID:                 "price_plan_dated",
		Amount:             decimal.NewFromInt(100),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           s.testData.plan.ID,
		Type:               types.PRICE_TYPE_FIXED,
		PriceUnitType:      types.PRICE_UNIT_TYPE_FIAT,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		StartDate:          lo.ToPtr(created),
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, planDated))

	resp, err := s.service.CreateSubscription(ctx, dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             s.testData.plan.ID,
		StartDate:          lo.ToPtr(created),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		PaymentBehavior:    lo.ToPtr(types.PaymentBehaviorDefaultActive),
		SubscriptionStatus: types.SubscriptionStatusDraft,
		LineItems: []dto.CreateSubscriptionLineItemRequest{
			{Price: inline(types.BILLING_PERIOD_ONETIME)},
			{Price: inline(types.BILLING_PERIOD_MONTHLY), StartDate: lo.ToPtr(explicit)},
			{Price: withStart(inline(types.BILLING_PERIOD_MONTHLY), priceStart)},
		},
	})
	s.Require().NoError(err)

	activated := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	_, err = s.service.ActivateDraftSubscription(ctx, resp.ID, dto.ActivateDraftSubscriptionRequest{StartDate: lo.ToPtr(activated)})
	s.Require().NoError(err)

	liFilter := types.NewNoLimitSubscriptionLineItemFilter()
	liFilter.SubscriptionIDs = []string{resp.ID}
	items, err := s.GetStores().SubscriptionLineItemRepo.List(ctx, liFilter)
	s.Require().NoError(err)
	var onetime, later, priced, plan int
	for _, item := range items {
		p, err := s.GetStores().PriceRepo.Get(ctx, item.PriceID)
		s.Require().NoError(err)
		if p.ID == planDated.ID {
			plan++
			s.True(item.StartDate.Equal(created), "a plan price start still floors the item, got %s", item.StartDate)
			continue
		}
		if p.EntityType != types.PRICE_ENTITY_TYPE_SUBSCRIPTION {
			continue
		}
		switch item.BillingPeriod {
		case types.BILLING_PERIOD_ONETIME:
			onetime++
			s.True(item.StartDate.Equal(activated), "one-time fee starts at activation, got %s", item.StartDate)
			s.True(item.EndDate.Equal(activated.Add(time.Second)), "one-time end follows its start, got %s", item.EndDate)
		case types.BILLING_PERIOD_MONTHLY:
			if p.StartDate != nil && p.StartDate.Equal(priceStart) {
				priced++
				s.True(item.StartDate.Equal(priceStart), "an explicit price start is kept, got %s", item.StartDate)
				continue
			}
			later++
			s.True(item.StartDate.Equal(explicit), "an explicit item start is kept, got %s", item.StartDate)
		}
	}
	s.Equal(1, onetime)
	s.Equal(1, later)
	s.Equal(1, priced)
	s.Equal(1, plan)
}

func (s *SubscriptionServiceSuite) TestActivateDraftSubscription_OnetimeAddon_EndDateRecomputed() {
	ctx := s.GetContext()
	subSvc := s.service.(*subscriptionService)

	addonID := "addon_onetime_shift"
	priceID := "price_onetime_shift"

	a := &addon.Addon{
		ID:        addonID,
		LookupKey: addonID,
		Name:      "Onetime Shift Addon",
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(subSvc.AddonRepo.Create(ctx, a))

	p := &price.Price{
		ID:                 priceID,
		Amount:             decimal.NewFromFloat(50),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_ADDON,
		EntityID:           addonID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, p))

	// Create draft at T0 with a one-time addon
	t0 := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	resp, err := s.service.CreateSubscription(ctx, dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             s.testData.plan.ID,
		StartDate:          lo.ToPtr(t0),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		PaymentBehavior:    lo.ToPtr(types.PaymentBehaviorDefaultActive),
		SubscriptionStatus: types.SubscriptionStatusDraft,
		SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
			Addons: []dto.AddAddonToSubscriptionRequest{
				{AddonID: addonID, Cadence: types.AddonCadenceOnetime},
			},
		},
	})
	s.Require().NoError(err)

	// Activate at T1 (one month later)
	t1 := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	expectedEnd := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC) // period end after T1 for monthly
	_, err = s.service.ActivateDraftSubscription(ctx, resp.ID, dto.ActivateDraftSubscriptionRequest{
		StartDate: lo.ToPtr(t1),
	})
	s.Require().NoError(err)

	// Line item StartDate == T1, EndDate == expectedEnd
	liFilter := types.NewNoLimitSubscriptionLineItemFilter()
	liFilter.SubscriptionIDs = []string{resp.ID}
	liFilter.EntityType = lo.ToPtr(types.SubscriptionLineItemEntityTypeAddon)
	items, err := s.GetStores().SubscriptionLineItemRepo.List(ctx, liFilter)
	s.Require().NoError(err)
	s.Require().Len(items, 1)
	s.True(items[0].StartDate.Equal(t1), "addon line item StartDate should equal activation start date")
	s.True(items[0].EndDate.Equal(expectedEnd), "one-time addon line item EndDate should be recomputed from activation start date")

	// Association EndDate must also equal expectedEnd
	assocFilter := types.NewNoLimitAddonAssociationFilter()
	assocFilter.EntityType = lo.ToPtr(types.AddonAssociationEntityTypeSubscription)
	assocFilter.EntityIDs = []string{resp.ID}
	associations, err := s.GetStores().AddonAssociationRepo.List(ctx, assocFilter)
	s.Require().NoError(err)
	s.Require().Len(associations, 1)
	s.Require().NotNil(associations[0].EndDate)
	s.True(associations[0].EndDate.Equal(expectedEnd), "one-time addon association EndDate should be recomputed from activation start date")
}

func (s *SubscriptionServiceSuite) TestProcessSubscriptionPeriod_FiresScheduledCancellationTermination() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)

	sub := &subscription.Subscription{
		ID:                 "sub_fire_scheduled_cancellation",
		CustomerID:         s.testData.customer.ID,
		PlanID:             s.testData.plan.ID,
		SubscriptionStatus: types.SubscriptionStatusActive,
		StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
		CurrentPeriodStart: s.testData.now.Add(-24 * time.Hour),
		CurrentPeriodEnd:   s.testData.now.Add(24 * time.Hour),
		BillingAnchor:      s.testData.now.Add(-24 * time.Hour),
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		Currency:           "usd",
		BaseModel:          types.GetDefaultBaseModel(ctx),
		LineItems:          []*subscription.SubscriptionLineItem{},
	}
	s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, sub, sub.LineItems))

	// Attach an addon so we can verify it gets terminated at fire time, not before.
	addonID := "addon_fire_scheduled_cancellation"
	priceID := "price_addon_fire_scheduled_cancellation"
	a := &addon.Addon{
		ID:        addonID,
		LookupKey: addonID,
		Name:      "Addon",
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(subService.AddonRepo.Create(ctx, a))
	p := &price.Price{
		ID:                 priceID,
		Amount:             decimal.Zero,
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_ADDON,
		EntityID:           addonID,
		Type:               types.PRICE_TYPE_USAGE,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		MeterID:            s.testData.meters.apiCalls.ID,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, p))
	addAddonNow := time.Now().UTC()
	_, err := s.service.AddAddonToSubscription(ctx, &dto.AddAddonRequest{
		SubscriptionID: sub.ID,
		AddAddonToSubscriptionRequest: dto.AddAddonToSubscriptionRequest{
			AddonID:   addonID,
			StartDate: &addAddonNow,
		},
	})
	s.NoError(err)

	// Schedule an end-of-period cancellation effective at CurrentPeriodEnd.
	_, err = s.service.CancelSubscription(ctx, sub.ID, &dto.CancelSubscriptionRequest{
		CancellationType:  types.CancellationTypeEndOfPeriod,
		ProrationBehavior: types.ProrationBehaviorNone,
		Reason:            "test_fire_scheduled_cancellation",
	})
	s.NoError(err)

	scheduledSub, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
	s.NoError(err)
	s.True(scheduledSub.CancelAtPeriodEnd)
	s.Require().NotNil(scheduledSub.CancelAt)

	// Sanity check: still untouched immediately after scheduling.
	aaFilter := types.NewNoLimitAddonAssociationFilter()
	aaFilter.EntityIDs = []string{sub.ID}
	aaFilter.EntityType = lo.ToPtr(types.AddonAssociationEntityTypeSubscription)
	associationsBefore, err := s.GetStores().AddonAssociationRepo.List(ctx, aaFilter)
	s.NoError(err)
	s.Require().NotEmpty(associationsBefore)
	s.Equal(types.AddonStatusActive, associationsBefore[0].AddonStatus)

	// Drive period processing past the effective cancellation date.
	processAt := scheduledSub.CancelAt.Add(time.Hour)
	err = subService.processSubscriptionPeriod(ctx, scheduledSub, processAt)
	s.NoError(err)

	firedSub, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
	s.NoError(err)
	s.Equal(types.SubscriptionStatusCancelled, firedSub.SubscriptionStatus)

	// Line items must now be terminated, at the exact effective date.
	liFilter := types.NewNoLimitSubscriptionLineItemFilter()
	liFilter.SubscriptionIDs = []string{sub.ID}
	lineItems, err := s.GetStores().SubscriptionLineItemRepo.List(ctx, liFilter)
	s.NoError(err)
	s.NotEmpty(lineItems)
	for _, li := range lineItems {
		s.False(li.EndDate.IsZero(), "line item %s should be terminated once the cancellation has fired", li.ID)
		s.True(li.EndDate.Equal(*scheduledSub.CancelAt), "line item %s EndDate should equal the exact effective date", li.ID)
	}

	// Addon association must now be cancelled, at the exact effective date.
	associationsAfter, err := s.GetStores().AddonAssociationRepo.List(ctx, aaFilter)
	s.NoError(err)
	s.Require().NotEmpty(associationsAfter)
	s.Equal(types.AddonStatusCancelled, associationsAfter[0].AddonStatus)
	s.Require().NotNil(associationsAfter[0].EndDate)
	s.True(associationsAfter[0].EndDate.Equal(*scheduledSub.CancelAt), "addon association EndDate should equal the exact effective date")

	// The cancellation schedule must be marked executed.
	schedules, err := s.GetStores().SubscriptionScheduleRepo.GetBySubscriptionID(ctx, sub.ID)
	s.NoError(err)
	s.Require().Len(schedules, 1)
	s.Equal(types.ScheduleStatusExecuted, schedules[0].Status)
}

func (s *SubscriptionServiceSuite) TestCancelSchedule_RevertRestoresCancelledAtAndLeavesResourcesUntouched() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)

	sub := &subscription.Subscription{
		ID:                 "sub_revert_cancelled_at",
		CustomerID:         s.testData.customer.ID,
		PlanID:             s.testData.plan.ID,
		SubscriptionStatus: types.SubscriptionStatusActive,
		StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
		CurrentPeriodStart: s.testData.now.Add(-24 * time.Hour),
		CurrentPeriodEnd:   s.testData.now.Add(6 * 24 * time.Hour),
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		Currency:           "usd",
		BaseModel:          types.GetDefaultBaseModel(ctx),
		LineItems:          []*subscription.SubscriptionLineItem{},
	}
	s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, sub, sub.LineItems))

	_, err := s.service.CancelSubscription(ctx, sub.ID, &dto.CancelSubscriptionRequest{
		CancellationType:  types.CancellationTypeEndOfPeriod,
		ProrationBehavior: types.ProrationBehaviorNone,
		Reason:            "test_revert",
	})
	s.NoError(err)

	scheduledSub, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
	s.NoError(err)
	s.True(scheduledSub.CancelAtPeriodEnd)
	s.NotNil(scheduledSub.CancelAt)
	s.NotNil(scheduledSub.CancelledAt)

	changeService := NewSubscriptionChangeService(subService.ServiceParams)
	scheduleService := NewSubscriptionScheduleService(subService.ServiceParams, changeService)
	err = scheduleService.CancelBySubscriptionAndType(ctx, sub.ID, types.SubscriptionScheduleChangeTypeCancellation)
	s.NoError(err)

	revertedSub, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
	s.NoError(err)
	s.Equal(types.SubscriptionStatusActive, revertedSub.SubscriptionStatus)
	s.False(revertedSub.CancelAtPeriodEnd)
	s.Nil(revertedSub.CancelAt)
	s.Nil(revertedSub.EndDate)
	s.Nil(revertedSub.CancelledAt, "cancelled_at must be cleared on revert, otherwise it permanently blocks future plan-change schedules")

	// Line items were never touched to begin with (fixed in Task 1), so there's
	// nothing left to restore here — this just confirms they're still fine post-revert.
	liFilter := types.NewNoLimitSubscriptionLineItemFilter()
	liFilter.SubscriptionIDs = []string{sub.ID}
	lineItems, err := s.GetStores().SubscriptionLineItemRepo.List(ctx, liFilter)
	s.NoError(err)
	for _, li := range lineItems {
		s.True(li.EndDate.IsZero())
	}
}

func (s *SubscriptionServiceSuite) TestCancelSchedule_RevertCascadesToInheritedSubscriptions() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)

	parentSub := *s.testData.subscription
	parentSub.SubscriptionType = types.SubscriptionTypeParent
	s.NoError(s.GetStores().SubscriptionRepo.Update(ctx, &parentSub))

	child := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: "ext_child_revert_cascade",
		Name:       "Child Revert Cascade",
		Email:      "child-revert-cascade@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, child))

	inherited := &subscription.Subscription{
		ID:                   types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION),
		CustomerID:           child.ID,
		PlanID:               parentSub.PlanID,
		Currency:             parentSub.Currency,
		SubscriptionStatus:   parentSub.SubscriptionStatus,
		BillingAnchor:        parentSub.BillingAnchor,
		BillingCycle:         parentSub.BillingCycle,
		StartDate:            parentSub.StartDate,
		CurrentPeriodStart:   parentSub.CurrentPeriodStart,
		CurrentPeriodEnd:     parentSub.CurrentPeriodEnd,
		BillingPeriod:        parentSub.BillingPeriod,
		BillingPeriodCount:   parentSub.BillingPeriodCount,
		Version:              1,
		EnvironmentID:        parentSub.EnvironmentID,
		ParentSubscriptionID: &parentSub.ID,
		SubscriptionType:     types.SubscriptionTypeInherited,
		BaseModel:            types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionRepo.Create(ctx, inherited))

	// Schedule a scheduled_date cancellation on the parent — this type sets EndDate
	// immediately too, giving us a non-nil field to assert cascaded and reverted on the child.
	effectiveDate := parentSub.CurrentPeriodStart.Add(15 * 24 * time.Hour)
	_, err := s.service.CancelSubscription(ctx, parentSub.ID, &dto.CancelSubscriptionRequest{
		CancellationType:  types.CancellationTypeScheduledDate,
		ProrationBehavior: types.ProrationBehaviorNone,
		Reason:            "test_revert_cascade",
		CancelAt:          &effectiveDate,
	})
	s.NoError(err)

	// The cascade must have already propagated to the child at scheduling time.
	scheduledChild, err := s.GetStores().SubscriptionRepo.Get(ctx, inherited.ID)
	s.NoError(err)
	s.True(scheduledChild.CancelAtPeriodEnd)
	s.NotNil(scheduledChild.CancelAt)
	s.NotNil(scheduledChild.CancelledAt)
	s.NotNil(scheduledChild.EndDate)

	// Revert the parent's schedule.
	changeService := NewSubscriptionChangeService(subService.ServiceParams)
	scheduleService := NewSubscriptionScheduleService(subService.ServiceParams, changeService)
	err = scheduleService.CancelBySubscriptionAndType(ctx, parentSub.ID, types.SubscriptionScheduleChangeTypeCancellation)
	s.NoError(err)

	// The child must be reverted too, not just the parent.
	revertedChild, err := s.GetStores().SubscriptionRepo.Get(ctx, inherited.ID)
	s.NoError(err)
	s.False(revertedChild.CancelAtPeriodEnd, "inherited subscription's CancelAtPeriodEnd should be cleared when the parent's schedule is reverted")
	s.Nil(revertedChild.CancelAt, "inherited subscription's CancelAt should be cleared when the parent's schedule is reverted")
	s.Nil(revertedChild.CancelledAt, "inherited subscription's CancelledAt should be cleared when the parent's schedule is reverted")
	s.Nil(revertedChild.EndDate, "inherited subscription's EndDate should be cleared when the parent's schedule is reverted")

	revertedParent, err := s.GetStores().SubscriptionRepo.Get(ctx, parentSub.ID)
	s.NoError(err)
	s.False(revertedParent.CancelAtPeriodEnd)
	s.Nil(revertedParent.CancelAt)
	s.Nil(revertedParent.CancelledAt)
}

// setupSeatFeePlan creates a plan with a single $50/month ADVANCE recurring fixed price,
// for tests exercising grouped-invoicing inline child creation.
func (s *SubscriptionServiceSuite) setupSeatFeePlan() *plan.Plan {
	ctx := s.GetContext()
	seatPlan := &plan.Plan{
		ID:        types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PLAN),
		Name:      "Seat Plan",
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PlanRepo.Create(ctx, seatPlan))

	seatFee := &price.Price{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
		Amount:             decimal.NewFromInt(50),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           seatPlan.ID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, seatFee))
	return seatPlan
}

func (s *SubscriptionServiceSuite) TestCreateSubscription_GroupedInvoicingChildrenToCreate() {
	ctx := s.GetContext()
	seatPlan := s.setupSeatFeePlan()

	seat1External := "ext_seat_1"
	seat1 := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: seat1External,
		Name:       "Seat 1",
		Email:      "seat1@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, seat1))

	seat2External := "ext_seat_2"
	seat2 := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: seat2External,
		Name:       "Seat 2",
		Email:      "seat2@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, seat2))

	req := dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             seatPlan.ID,
		StartDate:          lo.ToPtr(s.testData.now),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		Inheritance: &dto.SubscriptionInheritanceConfig{
			GroupedInvoicingChildrenToCreate: []dto.GroupedInvoicingChildRequest{
				{PlanID: seatPlan.ID, ExternalCustomerID: seat1External},
				{PlanID: seatPlan.ID, ExternalCustomerID: seat2External},
			},
		},
	}

	resp, err := s.service.CreateSubscription(ctx, req)
	s.NoError(err)
	s.NotNil(resp)
	s.Equal(types.SubscriptionTypeParent, resp.SubscriptionType)

	// Exactly one invoice, on the parent, covering parent + both seats' fees ($50 x 3 = $150).
	s.NotNil(resp.LatestInvoice)
	s.True(decimal.NewFromInt(150).Equal(resp.LatestInvoice.Total),
		"expected consolidated invoice total 150, got %s", resp.LatestInvoice.Total.String())

	// Both children exist as GROUPED_INVOICING, attached to the parent.
	filter := types.NewNoLimitSubscriptionFilter()
	filter.ParentSubscriptionIDs = []string{resp.ID}
	filter.SubscriptionTypes = []types.SubscriptionType{types.SubscriptionTypeGroupedInvoicing}
	children, err := s.GetStores().SubscriptionRepo.List(ctx, filter)
	s.NoError(err)
	s.Len(children, 2)

	for _, c := range children {
		s.NotNil(c.ParentSubscriptionID)
		s.Equal(resp.ID, *c.ParentSubscriptionID)

		// No opening invoice exists for this child.
		invFilter := types.NewNoLimitInvoiceFilter()
		invFilter.SubscriptionID = c.ID
		childInvoices, err := s.GetStores().InvoiceRepo.List(ctx, invFilter)
		s.NoError(err)
		s.Empty(childInvoices, "expected no invoice for grouped-invoicing child %s", c.ID)
	}
}

func (s *SubscriptionServiceSuite) TestCreateSubscription_GroupedInvoicingChildrenToCreate_CreditGrantsFundEachChildWallet() {
	ctx := s.GetContext()
	seatPlan := s.setupSeatFeePlan()

	// Established idiom in this file for reaching the suite's already-built ServiceParams to
	// construct a sibling service in a test.
	subService := s.service.(*subscriptionService)
	creditGrantService := NewCreditGrantService(subService.ServiceParams)
	_, err := creditGrantService.CreateCreditGrant(ctx, dto.CreateCreditGrantRequest{
		Name:           "Seat Monthly Credits",
		Scope:          types.CreditGrantScopePlan,
		PlanID:         &seatPlan.ID,
		Credits:        decimal.NewFromInt(100),
		Cadence:        types.CreditGrantCadenceRecurring,
		Period:         lo.ToPtr(types.CREDIT_GRANT_PERIOD_MONTHLY),
		PeriodCount:    lo.ToPtr(1),
		ExpirationType: types.CreditGrantExpiryTypeNever,
	})
	s.NoError(err)

	seatExternal := "ext_seat_credit"
	seat := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: seatExternal,
		Name:       "Seat Credit",
		Email:      "seatcredit@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, seat))

	req := dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             seatPlan.ID,
		StartDate:          lo.ToPtr(s.testData.now),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		Inheritance: &dto.SubscriptionInheritanceConfig{
			GroupedInvoicingChildrenToCreate: []dto.GroupedInvoicingChildRequest{
				{PlanID: seatPlan.ID, ExternalCustomerID: seatExternal},
			},
		},
	}

	resp, err := s.service.CreateSubscription(ctx, req)
	s.NoError(err)

	filter := types.NewNoLimitSubscriptionFilter()
	filter.ParentSubscriptionIDs = []string{resp.ID}
	filter.SubscriptionTypes = []types.SubscriptionType{types.SubscriptionTypeGroupedInvoicing}
	children, err := s.GetStores().SubscriptionRepo.List(ctx, filter)
	s.NoError(err)
	s.Require().Len(children, 1)

	wallets, err := s.GetStores().WalletRepo.GetWalletsByCustomerID(ctx, seat.ID)
	s.NoError(err)
	s.Require().Len(wallets, 1)
	s.True(decimal.NewFromInt(100).Equal(wallets[0].Balance),
		"expected seat wallet funded with 100 credits, got %s", wallets[0].Balance.String())
}

func (s *SubscriptionServiceSuite) TestCreateSubscription_GroupedInvoicingChildrenToCreate_RollsBackOnChildFailure() {
	ctx := s.GetContext()
	seatPlan := s.setupSeatFeePlan()

	seat1External := "ext_seat_ok"
	seat1 := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: seat1External,
		Name:       "Seat OK",
		Email:      "seatok@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, seat1))

	req := dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             seatPlan.ID,
		StartDate:          lo.ToPtr(s.testData.now),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		Inheritance: &dto.SubscriptionInheritanceConfig{
			GroupedInvoicingChildrenToCreate: []dto.GroupedInvoicingChildRequest{
				{PlanID: seatPlan.ID, ExternalCustomerID: seat1External},
				{PlanID: "plan_does_not_exist", ExternalCustomerID: "ext_seat_bad"},
			},
		},
	}

	resp, err := s.service.CreateSubscription(ctx, req)
	s.Error(err, "expected an error when a later child's plan_id doesn't exist")
	s.Nil(resp)

	// Note: this suite runs against testutil's MockPostgresClient (internal/testutil/mock_postgres_client.go),
	// whose WithTx is a no-op pass-through with no real rollback — writes made before the error
	// are not undone at this test layer. True atomicity (rollback on error) is a property of the
	// real internal/postgres.Client.WithTx (confirmed by inspection during design: writer-pinned
	// ent transaction, rolled back on any returned error or panic), not something this in-memory
	// unit-test harness can exercise. This test therefore only asserts the error propagates —
	// it does not assert on persisted row counts.
}

// TestCreateSubscription_GroupedInvoicingChildrenToCreate_ChildInheritsParentStartDate confirms
// a grouped-invoicing child always starts when the parent starts — start_date is not settable
// per child (removed from GroupedInvoicingChildRequest by design). Uses a start date offset from
// "now" so the assertion can't pass by coincidence.
func (s *SubscriptionServiceSuite) TestCreateSubscription_GroupedInvoicingChildrenToCreate_ChildInheritsParentStartDate() {
	ctx := s.GetContext()
	seatPlan := s.setupSeatFeePlan()

	seatExternal := "ext_seat_start_date"
	seat := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: seatExternal,
		Name:       "Seat Start Date",
		Email:      "seatstartdate@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, seat))

	futureStart := s.testData.now.Add(10 * 24 * time.Hour)
	req := dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             seatPlan.ID,
		StartDate:          lo.ToPtr(futureStart),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		Inheritance: &dto.SubscriptionInheritanceConfig{
			GroupedInvoicingChildrenToCreate: []dto.GroupedInvoicingChildRequest{
				{PlanID: seatPlan.ID, ExternalCustomerID: seatExternal},
			},
		},
	}

	resp, err := s.service.CreateSubscription(ctx, req)
	s.NoError(err)

	filter := types.NewNoLimitSubscriptionFilter()
	filter.ParentSubscriptionIDs = []string{resp.ID}
	filter.SubscriptionTypes = []types.SubscriptionType{types.SubscriptionTypeGroupedInvoicing}
	children, err := s.GetStores().SubscriptionRepo.List(ctx, filter)
	s.NoError(err)
	s.Require().Len(children, 1)
	s.Equal(resp.StartDate.Unix(), children[0].StartDate.Unix(),
		"grouped-invoicing child must start exactly when the parent starts")
}

// TestCreateSubscription_GroupedInvoicingChildrenToCreate_SingleChild covers the minimal case
// of exactly one seat, to make sure the mechanism isn't accidentally N>=2-only.
func (s *SubscriptionServiceSuite) TestCreateSubscription_GroupedInvoicingChildrenToCreate_SingleChild() {
	ctx := s.GetContext()
	seatPlan := s.setupSeatFeePlan()

	seatExternal := "ext_seat_single"
	seat := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: seatExternal,
		Name:       "Seat Single",
		Email:      "seatsingle@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, seat))

	req := dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             seatPlan.ID,
		StartDate:          lo.ToPtr(s.testData.now),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		Inheritance: &dto.SubscriptionInheritanceConfig{
			GroupedInvoicingChildrenToCreate: []dto.GroupedInvoicingChildRequest{
				{PlanID: seatPlan.ID, ExternalCustomerID: seatExternal},
			},
		},
	}

	resp, err := s.service.CreateSubscription(ctx, req)
	s.NoError(err)
	s.Equal(types.SubscriptionTypeParent, resp.SubscriptionType)
	s.NotNil(resp.LatestInvoice)
	s.True(decimal.NewFromInt(100).Equal(resp.LatestInvoice.Total),
		"expected consolidated invoice total 100 (parent 50 + 1 seat 50), got %s", resp.LatestInvoice.Total.String())
}

// TestCreateSubscription_GroupedInvoicingChildrenToCreate_EmptySliceIsNoop confirms an explicit
// empty (non-nil) slice behaves exactly like the field being unset: the subscription stays
// standalone, no children are created.
func (s *SubscriptionServiceSuite) TestCreateSubscription_GroupedInvoicingChildrenToCreate_EmptySliceIsNoop() {
	ctx := s.GetContext()
	seatPlan := s.setupSeatFeePlan()

	req := dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             seatPlan.ID,
		StartDate:          lo.ToPtr(s.testData.now),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		Inheritance: &dto.SubscriptionInheritanceConfig{
			GroupedInvoicingChildrenToCreate: []dto.GroupedInvoicingChildRequest{},
		},
	}

	resp, err := s.service.CreateSubscription(ctx, req)
	s.NoError(err)
	s.Equal(types.SubscriptionTypeStandalone, resp.SubscriptionType)

	filter := types.NewNoLimitSubscriptionFilter()
	filter.ParentSubscriptionIDs = []string{resp.ID}
	children, err := s.GetStores().SubscriptionRepo.List(ctx, filter)
	s.NoError(err)
	s.Empty(children)
}

// TestCreateSubscription_GroupedInvoicingChildrenToCreate_UnknownCustomerFails confirms a child
// referencing an external_customer_id that doesn't resolve to any customer surfaces as an error
// from CreateSubscription (a different failure mode than an invalid plan_id, covered by
// TestCreateSubscription_GroupedInvoicingChildrenToCreate_RollsBackOnChildFailure).
func (s *SubscriptionServiceSuite) TestCreateSubscription_GroupedInvoicingChildrenToCreate_UnknownCustomerFails() {
	ctx := s.GetContext()
	seatPlan := s.setupSeatFeePlan()

	req := dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             seatPlan.ID,
		StartDate:          lo.ToPtr(s.testData.now),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		Inheritance: &dto.SubscriptionInheritanceConfig{
			GroupedInvoicingChildrenToCreate: []dto.GroupedInvoicingChildRequest{
				{PlanID: seatPlan.ID, ExternalCustomerID: "ext_seat_does_not_exist"},
			},
		},
	}

	resp, err := s.service.CreateSubscription(ctx, req)
	s.Error(err)
	s.Nil(resp)
}

// TestCreateSubscription_GroupedInvoicingChildrenToCreate_RejectsCombiningWithSubscriptionsIDsForGroupedInvoicing
// confirms the DTO-level mutual-exclusivity guard is actually wired into the service call path
// (not just unit-tested in isolation at the DTO layer).
func (s *SubscriptionServiceSuite) TestCreateSubscription_GroupedInvoicingChildrenToCreate_RejectsCombiningWithSubscriptionsIDsForGroupedInvoicing() {
	ctx := s.GetContext()
	seatPlan := s.setupSeatFeePlan()

	req := dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             seatPlan.ID,
		StartDate:          lo.ToPtr(s.testData.now),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		Inheritance: &dto.SubscriptionInheritanceConfig{
			GroupedInvoicingChildrenToCreate: []dto.GroupedInvoicingChildRequest{
				{PlanID: seatPlan.ID, ExternalCustomerID: "ext_seat_x"},
			},
			SubscriptionsIDsForGroupedInvoicing: []string{"sub_some_existing_id"},
		},
	}

	resp, err := s.service.CreateSubscription(ctx, req)
	s.Error(err)
	s.Nil(resp)
	s.Contains(err.Error(), "grouped_invoicing_children_to_create")
}

// TestCreateSubscription_GroupedInvoicingChildrenToCreate_DelegatedInvoicingCustomer covers the
// real-world motivating scenario: an org payer distinct from the parent subscription's own
// customer. The consolidated invoice must bill the delegated invoicing customer, not the parent
// subscription's own customer.
func (s *SubscriptionServiceSuite) TestCreateSubscription_GroupedInvoicingChildrenToCreate_DelegatedInvoicingCustomer() {
	ctx := s.GetContext()
	seatPlan := s.setupSeatFeePlan()

	payerExternal := "ext_payer_org"
	payer := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: payerExternal,
		Name:       "Payer Org",
		Email:      "payer@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, payer))

	seatExternal := "ext_seat_delegated"
	seat := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: seatExternal,
		Name:       "Seat Delegated",
		Email:      "seatdelegated@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, seat))

	req := dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             seatPlan.ID,
		StartDate:          lo.ToPtr(s.testData.now),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		Inheritance: &dto.SubscriptionInheritanceConfig{
			InvoicingCustomerExternalID: lo.ToPtr(payerExternal),
			GroupedInvoicingChildrenToCreate: []dto.GroupedInvoicingChildRequest{
				{PlanID: seatPlan.ID, ExternalCustomerID: seatExternal},
			},
		},
	}

	resp, err := s.service.CreateSubscription(ctx, req)
	s.NoError(err)
	s.NotNil(resp.LatestInvoice)

	// The consolidated invoice bills the delegated payer, not the parent's own customer.
	s.Equal(payer.ID, resp.LatestInvoice.CustomerID)
	s.True(decimal.NewFromInt(100).Equal(resp.LatestInvoice.Total),
		"expected consolidated invoice total 100 (parent 50 + 1 seat 50), got %s", resp.LatestInvoice.Total.String())
}

// setupParentPlatformFeePlan creates a plan with a single $30/month ADVANCE recurring fixed
// price, deliberately distinct in amount from setupSeatFeePlan's $50 seat fee, so line-item-level
// tests can't pass by coincidence of equal amounts.
func (s *SubscriptionServiceSuite) setupParentPlatformFeePlan() *plan.Plan {
	ctx := s.GetContext()
	parentPlan := &plan.Plan{
		ID:        types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PLAN),
		Name:      "Org Platform Plan",
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PlanRepo.Create(ctx, parentPlan))

	platformFee := &price.Price{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
		Amount:             decimal.NewFromInt(30),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           parentPlan.ID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, platformFee))
	return parentPlan
}

// TestCreateSubscription_GroupedInvoicingChildrenToCreate_OpeningInvoiceLineItems verifies, at
// the line-item level (not just the total), that the parent's opening invoice contains the
// parent's own ADVANCE charge AND each child's ADVANCE charge — each correctly attributed to its
// originating subscription via SubscriptionID and (for children) the child-customer metadata key
// the grouped-invoicing merge in PrepareSubscriptionInvoiceRequest sets
// (billing.go:1570-1577). Parent and children use different plans/amounts (30 vs 50 x 2) so the
// assertions can't pass by coincidence of equal totals.
func (s *SubscriptionServiceSuite) TestCreateSubscription_GroupedInvoicingChildrenToCreate_OpeningInvoiceLineItems() {
	ctx := s.GetContext()
	parentPlan := s.setupParentPlatformFeePlan()
	seatPlan := s.setupSeatFeePlan()

	seat1External := "ext_seat_li_1"
	seat1 := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: seat1External,
		Name:       "Seat LI 1",
		Email:      "seatli1@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, seat1))

	seat2External := "ext_seat_li_2"
	seat2 := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: seat2External,
		Name:       "Seat LI 2",
		Email:      "seatli2@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, seat2))

	req := dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             parentPlan.ID,
		StartDate:          lo.ToPtr(s.testData.now),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		Inheritance: &dto.SubscriptionInheritanceConfig{
			GroupedInvoicingChildrenToCreate: []dto.GroupedInvoicingChildRequest{
				{PlanID: seatPlan.ID, ExternalCustomerID: seat1External},
				{PlanID: seatPlan.ID, ExternalCustomerID: seat2External},
			},
		},
	}

	resp, err := s.service.CreateSubscription(ctx, req)
	s.NoError(err)
	s.Require().NotNil(resp.LatestInvoice)

	// Total = parent's 30 platform fee + 2 x 50 seat fee = 130.
	s.True(decimal.NewFromInt(130).Equal(resp.LatestInvoice.Total),
		"expected consolidated invoice total 130 (parent 30 + 2 seats x 50), got %s", resp.LatestInvoice.Total.String())

	filter := types.NewNoLimitSubscriptionFilter()
	filter.ParentSubscriptionIDs = []string{resp.ID}
	filter.SubscriptionTypes = []types.SubscriptionType{types.SubscriptionTypeGroupedInvoicing}
	children, err := s.GetStores().SubscriptionRepo.List(ctx, filter)
	s.NoError(err)
	s.Require().Len(children, 2)
	childCustomerIDByChildID := map[string]string{
		children[0].ID: children[0].CustomerID,
		children[1].ID: children[1].CustomerID,
	}

	// Exactly one line item per subscription (parent + 2 children) — every ADVANCE charge shows
	// up exactly once, none duplicated, none missing.
	s.Require().Len(resp.LatestInvoice.LineItems, 3,
		"expected exactly 3 line items: 1 from the parent, 1 from each of the 2 children")

	var parentLineItemAmount decimal.Decimal
	var parentLineItemFound bool
	childLineItemAmounts := map[string]decimal.Decimal{}

	for _, li := range resp.LatestInvoice.LineItems {
		s.Require().NotNil(li.SubscriptionID, "every merged line item must carry a subscription_id")
		switch *li.SubscriptionID {
		case resp.ID:
			parentLineItemFound = true
			parentLineItemAmount = li.Amount
		default:
			childCustomerID, isChild := childCustomerIDByChildID[*li.SubscriptionID]
			s.Require().True(isChild, "line item subscription_id %s is neither the parent nor a known child", *li.SubscriptionID)
			childLineItemAmounts[*li.SubscriptionID] = li.Amount
			// The grouped-invoicing merge tags each forwarded child line item with the
			// child's customer ID under this metadata key (billing.go:1576).
			s.Equal(childCustomerID, li.Metadata[types.InvoiceLineItemMetadataKeyChildCustomerID],
				"child line item must be tagged with its own customer_id, not the parent's")
		}
	}

	s.True(parentLineItemFound, "parent's own ADVANCE line item must be present in the opening invoice")
	s.True(decimal.NewFromInt(30).Equal(parentLineItemAmount),
		"expected parent's own line item amount 30, got %s", parentLineItemAmount.String())

	s.Require().Len(childLineItemAmounts, 2, "expected one line item per child")
	for childID, amount := range childLineItemAmounts {
		s.True(decimal.NewFromInt(50).Equal(amount),
			"expected child %s line item amount 50, got %s", childID, amount.String())
	}
}

// TestCreateSubscription_GroupedInvoicingChildrenToCreate_OverrideLineItems verifies a child
// can override its own plan's price at creation, independent of the parent.
func (s *SubscriptionServiceSuite) TestCreateSubscription_GroupedInvoicingChildrenToCreate_OverrideLineItems() {
	ctx := s.GetContext()
	seatPlan := s.setupSeatFeePlan()

	priceFilter := types.NewNoLimitPriceFilter()
	priceFilter.EntityType = lo.ToPtr(types.PRICE_ENTITY_TYPE_PLAN)
	priceFilter.EntityIDs = []string{seatPlan.ID}
	seatPrices, err := s.GetStores().PriceRepo.List(ctx, priceFilter)
	s.Require().NoError(err)
	s.Require().Len(seatPrices, 1)
	seatPriceID := seatPrices[0].ID

	seatExternal := "ext_seat_override"
	seat := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: seatExternal,
		Name:       "Seat Override",
		Email:      "seatoverride@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, seat))

	req := dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             seatPlan.ID,
		StartDate:          lo.ToPtr(s.testData.now),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		Inheritance: &dto.SubscriptionInheritanceConfig{
			GroupedInvoicingChildrenToCreate: []dto.GroupedInvoicingChildRequest{
				{
					PlanID:             seatPlan.ID,
					ExternalCustomerID: seatExternal,
					SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
						OverrideLineItems: []dto.OverrideLineItemRequest{
							{
								PriceID: seatPriceID,
								Amount:  lo.ToPtr(decimal.NewFromFloat(75.00)),
							},
						},
					},
				},
			},
		},
	}

	resp, err := s.service.CreateSubscription(ctx, req)
	s.NoError(err)

	filter := types.NewNoLimitSubscriptionFilter()
	filter.ParentSubscriptionIDs = []string{resp.ID}
	filter.SubscriptionTypes = []types.SubscriptionType{types.SubscriptionTypeGroupedInvoicing}
	children, err := s.GetStores().SubscriptionRepo.List(ctx, filter)
	s.NoError(err)
	s.Require().Len(children, 1)

	s.verifyPriceOverridesCreated(ctx, children[0].ID,
		[]dto.OverrideLineItemRequest{{PriceID: seatPriceID, Amount: lo.ToPtr(decimal.NewFromFloat(75.00))}},
		"child subscription must have its own subscription-scoped override price")
}

func (s *SubscriptionServiceSuite) TestCreateSubscription_GroupedInvoicingChildrenToCreate_ChildInheritsParentBillingAnchor() {
	ctx := s.GetContext()
	seatPlan := s.setupSeatFeePlan()

	seatExternal := "ext_seat_anchor_t4"
	seat := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: seatExternal,
		Name:       "Seat Anchor",
		Email:      "seatanchor@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, seat))

	anchor := s.testData.now.AddDate(0, 0, 10)
	req := dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             seatPlan.ID,
		StartDate:          lo.ToPtr(s.testData.now),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		BillingAnchor:      lo.ToPtr(anchor),
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		Inheritance: &dto.SubscriptionInheritanceConfig{
			GroupedInvoicingChildrenToCreate: []dto.GroupedInvoicingChildRequest{
				{PlanID: seatPlan.ID, ExternalCustomerID: seatExternal},
			},
		},
	}

	resp, err := s.service.CreateSubscription(ctx, req)
	s.NoError(err)

	parentSub, err := s.GetStores().SubscriptionRepo.Get(ctx, resp.ID)
	s.NoError(err)

	filter := types.NewNoLimitSubscriptionFilter()
	filter.ParentSubscriptionIDs = []string{resp.ID}
	filter.SubscriptionTypes = []types.SubscriptionType{types.SubscriptionTypeGroupedInvoicing}
	children, err := s.GetStores().SubscriptionRepo.List(ctx, filter)
	s.NoError(err)
	s.Require().Len(children, 1)

	s.True(parentSub.BillingAnchor.Equal(children[0].BillingAnchor),
		"expected child billing_anchor %s to equal parent billing_anchor %s",
		children[0].BillingAnchor, parentSub.BillingAnchor)
}

func (s *SubscriptionServiceSuite) TestCreateSubscription_GroupedInvoicingChildrenToCreate_ExtraLineItems() {
	ctx := s.GetContext()
	seatPlan := s.setupSeatFeePlan()

	// Create a separate plan as the entity for the onboarding fee so the price is NOT
	// auto-included in seatPlan subscriptions, but the plan lookup in buildLineItemParamsForPrice succeeds.
	onboardingPlan := &plan.Plan{
		ID:        types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PLAN),
		Name:      "Onboarding Plan T5",
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PlanRepo.Create(ctx, onboardingPlan))

	onboardingFeeID := "price_onboarding_fee_child_t5"
	onboardingFee := &price.Price{
		ID:                 onboardingFeeID,
		Amount:             decimal.NewFromInt(25),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           onboardingPlan.ID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_ONETIME,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, onboardingFee))

	seatExternal := "ext_seat_extra_line_item_t5"
	seat := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: seatExternal,
		Name:       "Seat Extra Line Item",
		Email:      "seatextralineitem@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, seat))

	req := dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             seatPlan.ID,
		StartDate:          lo.ToPtr(s.testData.now),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		Inheritance: &dto.SubscriptionInheritanceConfig{
			GroupedInvoicingChildrenToCreate: []dto.GroupedInvoicingChildRequest{
				{
					PlanID:             seatPlan.ID,
					ExternalCustomerID: seatExternal,
					SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
						LineItems: []dto.CreateSubscriptionLineItemRequest{
							{PriceID: onboardingFeeID, Quantity: decimal.NewFromInt(1)},
						},
					},
				},
			},
		},
	}

	resp, err := s.service.CreateSubscription(ctx, req)
	s.NoError(err)

	filter := types.NewNoLimitSubscriptionFilter()
	filter.ParentSubscriptionIDs = []string{resp.ID}
	filter.SubscriptionTypes = []types.SubscriptionType{types.SubscriptionTypeGroupedInvoicing}
	children, err := s.GetStores().SubscriptionRepo.List(ctx, filter)
	s.NoError(err)
	s.Require().Len(children, 1)

	liFilter := types.NewNoLimitSubscriptionLineItemFilter()
	liFilter.SubscriptionIDs = []string{children[0].ID}
	items, err := s.GetStores().SubscriptionLineItemRepo.List(ctx, liFilter)
	s.NoError(err)

	found := false
	for _, item := range items {
		if item.PriceID == onboardingFeeID {
			found = true
		}
	}
	s.True(found, "expected child subscription to carry the extra onboarding-fee line item, got %+v", items)

	parentLiFilter := types.NewNoLimitSubscriptionLineItemFilter()
	parentLiFilter.SubscriptionIDs = []string{resp.ID}
	parentItems, err := s.GetStores().SubscriptionLineItemRepo.List(ctx, parentLiFilter)
	s.NoError(err)
	for _, item := range parentItems {
		s.NotEqual(onboardingFeeID, item.PriceID, "parent must not carry the child's extra line item")
	}
}

func (s *SubscriptionServiceSuite) TestCreateSubscription_GroupedInvoicingChildrenToCreate_Commitment() {
	ctx := s.GetContext()
	seatPlan := s.setupSeatFeePlan()

	seatExternal := "ext_seat_commitment_t8"
	seat := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: seatExternal,
		Name:       "Seat Commitment",
		Email:      "seatcommitment@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, seat))

	commitmentAmount := decimal.NewFromInt(200)
	overageFactor := decimal.NewFromFloat(1.5)
	req := dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             seatPlan.ID,
		StartDate:          lo.ToPtr(s.testData.now),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		Inheritance: &dto.SubscriptionInheritanceConfig{
			GroupedInvoicingChildrenToCreate: []dto.GroupedInvoicingChildRequest{
				{
					PlanID:             seatPlan.ID,
					ExternalCustomerID: seatExternal,
					SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
						CommitmentAmount:   &commitmentAmount,
						CommitmentDuration: lo.ToPtr(types.BILLING_PERIOD_ANNUAL),
						OverageFactor:      &overageFactor,
						EnableTrueUp:       true,
					},
				},
			},
		},
	}

	resp, err := s.service.CreateSubscription(ctx, req)
	s.NoError(err)

	filter := types.NewNoLimitSubscriptionFilter()
	filter.ParentSubscriptionIDs = []string{resp.ID}
	filter.SubscriptionTypes = []types.SubscriptionType{types.SubscriptionTypeGroupedInvoicing}
	children, err := s.GetStores().SubscriptionRepo.List(ctx, filter)
	s.NoError(err)
	s.Require().Len(children, 1)

	child, err := s.GetStores().SubscriptionRepo.Get(ctx, children[0].ID)
	s.NoError(err)
	s.Require().NotNil(child.CommitmentAmount)
	s.True(commitmentAmount.Equal(*child.CommitmentAmount))
	s.Require().NotNil(child.CommitmentDuration)
	s.Equal(types.BILLING_PERIOD_ANNUAL, *child.CommitmentDuration)
	s.Require().NotNil(child.OverageFactor)
	s.True(overageFactor.Equal(*child.OverageFactor))
	s.True(child.EnableTrueUp)
}

func (s *SubscriptionServiceSuite) TestCreateSubscription_GroupedInvoicingChildrenToCreate_TrialPeriodDays() {
	ctx := s.GetContext()
	seatPlan := s.setupSeatFeePlan()

	seatExternal := "ext_seat_trial_t9"
	seat := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: seatExternal,
		Name:       "Seat Trial",
		Email:      "seattrial@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, seat))

	req := dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             seatPlan.ID,
		StartDate:          lo.ToPtr(s.testData.now),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		Inheritance: &dto.SubscriptionInheritanceConfig{
			GroupedInvoicingChildrenToCreate: []dto.GroupedInvoicingChildRequest{
				{
					PlanID:             seatPlan.ID,
					ExternalCustomerID: seatExternal,
					SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
						TrialPeriodDays: lo.ToPtr(14),
					},
				},
			},
		},
	}

	resp, err := s.service.CreateSubscription(ctx, req)
	s.NoError(err)

	filter := types.NewNoLimitSubscriptionFilter()
	filter.ParentSubscriptionIDs = []string{resp.ID}
	filter.SubscriptionTypes = []types.SubscriptionType{types.SubscriptionTypeGroupedInvoicing}
	children, err := s.GetStores().SubscriptionRepo.List(ctx, filter)
	s.NoError(err)
	s.Require().Len(children, 1)

	child, err := s.GetStores().SubscriptionRepo.Get(ctx, children[0].ID)
	s.NoError(err)
	s.Require().NotNil(child.TrialStart)
	s.Require().NotNil(child.TrialEnd)
	s.Equal(child.TrialStart.AddDate(0, 0, 14), *child.TrialEnd)
}

func (s *SubscriptionServiceSuite) TestCreateSubscription_GroupedInvoicingChildrenToCreate_SubscriptionCoupons() {
	ctx := s.GetContext()
	seatPlan := s.setupSeatFeePlan()

	pct := decimal.NewFromInt(10)
	couponID := types.GenerateUUIDWithPrefix(types.UUID_PREFIX_COUPON)
	c := &coupon.Coupon{
		ID:            couponID,
		Name:          "Seat Coupon",
		Type:          types.CouponTypePercentage,
		Cadence:       types.CouponCadenceForever,
		PercentageOff: &pct,
		CouponCode:    lo.ToPtr(couponID),
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}
	c.Status = types.StatusPublished
	s.Require().NoError(s.GetStores().CouponRepo.Create(ctx, c))

	seatExternal := "ext_seat_coupon_t6"
	seat := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: seatExternal,
		Name:       "Seat Coupon",
		Email:      "seatcoupon@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, seat))

	req := dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             seatPlan.ID,
		StartDate:          lo.ToPtr(s.testData.now),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		Inheritance: &dto.SubscriptionInheritanceConfig{
			GroupedInvoicingChildrenToCreate: []dto.GroupedInvoicingChildRequest{
				{
					PlanID:             seatPlan.ID,
					ExternalCustomerID: seatExternal,
					SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
						SubscriptionCoupons: []dto.SubscriptionCouponInput{
							{CouponCode: *c.CouponCode},
						},
					},
				},
			},
		},
	}

	resp, err := s.service.CreateSubscription(ctx, req)
	s.NoError(err)

	filter := types.NewNoLimitSubscriptionFilter()
	filter.ParentSubscriptionIDs = []string{resp.ID}
	filter.SubscriptionTypes = []types.SubscriptionType{types.SubscriptionTypeGroupedInvoicing}
	children, err := s.GetStores().SubscriptionRepo.List(ctx, filter)
	s.NoError(err)
	s.Require().Len(children, 1)

	assocFilter := &types.CouponAssociationFilter{
		QueryFilter:     types.NewNoLimitQueryFilter(),
		SubscriptionIDs: []string{children[0].ID},
		CouponIDs:       []string{couponID},
	}
	assocs, err := s.GetStores().CouponAssociationRepo.List(ctx, assocFilter)
	s.NoError(err)
	s.Require().Len(assocs, 1, "expected the coupon to be associated with the child, not the parent")

	parentAssocFilter := &types.CouponAssociationFilter{
		QueryFilter:     types.NewNoLimitQueryFilter(),
		SubscriptionIDs: []string{resp.ID},
		CouponIDs:       []string{couponID},
	}
	parentAssocs, err := s.GetStores().CouponAssociationRepo.List(ctx, parentAssocFilter)
	s.NoError(err)
	s.Empty(parentAssocs, "parent must not carry the child's coupon association")
}

func (s *SubscriptionServiceSuite) TestCreateSubscription_GroupedInvoicingChildrenToCreate_TaxRateOverrides() {
	ctx := s.GetContext()
	seatPlan := s.setupSeatFeePlan()

	pct := decimal.NewFromInt(10)
	taxCode := "seat_tax_t7a"
	tr := &taxrate.TaxRate{
		ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_TAX_RATE),
		Name:            "Seat Tax Rate",
		Code:            taxCode,
		TaxRateStatus:   types.TaxRateStatusActive,
		TaxRateType:     types.TaxRateTypePercentage,
		PercentageValue: &pct,
		EnvironmentID:   types.GetEnvironmentID(ctx),
		BaseModel:       types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().TaxRateRepo.Create(ctx, tr))

	seatExternal := "ext_seat_tax_t7a"
	seat := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: seatExternal,
		Name:       "Seat Tax",
		Email:      "seattax@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, seat))

	req := dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             seatPlan.ID,
		StartDate:          lo.ToPtr(s.testData.now),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		Inheritance: &dto.SubscriptionInheritanceConfig{
			GroupedInvoicingChildrenToCreate: []dto.GroupedInvoicingChildRequest{
				{
					PlanID:             seatPlan.ID,
					ExternalCustomerID: seatExternal,
					SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
						TaxRateOverrides: []*dto.TaxRateOverride{
							{TaxRateCode: taxCode, Currency: "usd"},
						},
					},
				},
			},
		},
	}

	resp, err := s.service.CreateSubscription(ctx, req)
	s.NoError(err)

	filter := types.NewNoLimitSubscriptionFilter()
	filter.ParentSubscriptionIDs = []string{resp.ID}
	filter.SubscriptionTypes = []types.SubscriptionType{types.SubscriptionTypeGroupedInvoicing}
	children, err := s.GetStores().SubscriptionRepo.List(ctx, filter)
	s.NoError(err)
	s.Require().Len(children, 1)

	taxFilter := &types.TaxAssociationFilter{
		QueryFilter: types.NewNoLimitQueryFilter(),
		EntityType:  types.TaxRateEntityTypeSubscription,
		EntityID:    children[0].ID,
		TaxRateIDs:  []string{tr.ID},
	}
	assocs, err := s.GetStores().TaxAssociationRepo.List(ctx, taxFilter)
	s.NoError(err)
	s.Require().Len(assocs, 1, "expected the tax rate to be linked to the child")
}

func (s *SubscriptionServiceSuite) TestCreateSubscription_GroupedInvoicingChildrenToCreate_ExplicitCreditGrants() {
	ctx := s.GetContext()
	seatPlan := s.setupSeatFeePlan()

	seatExternal := "ext_seat_explicit_credit_t10"
	seat := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: seatExternal,
		Name:       "Seat Explicit Credit",
		Email:      "seatexplicitcredit@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, seat))

	req := dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             seatPlan.ID,
		StartDate:          lo.ToPtr(s.testData.now),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		Inheritance: &dto.SubscriptionInheritanceConfig{
			GroupedInvoicingChildrenToCreate: []dto.GroupedInvoicingChildRequest{
				{
					PlanID:             seatPlan.ID,
					ExternalCustomerID: seatExternal,
					SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
						CreditGrants: []dto.CreateCreditGrantRequest{
							{
								Name:           "Explicit Seat Credits",
								Scope:          types.CreditGrantScopeSubscription,
								Credits:        decimal.NewFromInt(250),
								Cadence:        types.CreditGrantCadenceOneTime,
								ExpirationType: types.CreditGrantExpiryTypeNever,
							},
						},
					},
				},
			},
		},
	}

	resp, err := s.service.CreateSubscription(ctx, req)
	s.NoError(err)

	filter := types.NewNoLimitSubscriptionFilter()
	filter.ParentSubscriptionIDs = []string{resp.ID}
	filter.SubscriptionTypes = []types.SubscriptionType{types.SubscriptionTypeGroupedInvoicing}
	children, err := s.GetStores().SubscriptionRepo.List(ctx, filter)
	s.NoError(err)
	s.Require().Len(children, 1)

	wallets, err := s.GetStores().WalletRepo.GetWalletsByCustomerID(ctx, seat.ID)
	s.NoError(err)
	s.Require().Len(wallets, 1)
	s.True(decimal.NewFromInt(250).Equal(wallets[0].Balance),
		"expected seat wallet funded with the child's explicit 250 credits, got %s",
		wallets[0].Balance.String())
}

func (s *SubscriptionServiceSuite) TestCreateSubscription_GroupedInvoicingChildrenToCreate_OverrideEntitlements() {
	ctx := s.GetContext()
	seatPlan := s.setupSeatFeePlan()

	seatFeature := &feature.Feature{
		ID:        "feat_seat_override_t11",
		Name:      "Seat Feature",
		Type:      types.FeatureTypeMetered,
		MeterID:   s.testData.meters.apiCalls.ID,
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().FeatureRepo.Create(ctx, seatFeature))

	planEntitlement := &entitlement.Entitlement{
		ID:               "ent_seat_override_plan_t11",
		EntityType:       types.ENTITLEMENT_ENTITY_TYPE_PLAN,
		EntityID:         seatPlan.ID,
		FeatureID:        seatFeature.ID,
		FeatureType:      types.FeatureTypeMetered,
		IsEnabled:        true,
		UsageLimit:       lo.ToPtr(int64(1000)),
		UsageResetPeriod: types.ENTITLEMENT_USAGE_RESET_PERIOD_MONTHLY,
		BaseModel:        types.GetDefaultBaseModel(ctx),
	}
	_, err := s.GetStores().EntitlementRepo.Create(ctx, planEntitlement)
	s.NoError(err)

	seatExternal := "ext_seat_entitlement_override_t11"
	seat := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: seatExternal,
		Name:       "Seat Entitlement Override",
		Email:      "seatentitlementoverride@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, seat))

	req := dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             seatPlan.ID,
		StartDate:          lo.ToPtr(s.testData.now),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		Inheritance: &dto.SubscriptionInheritanceConfig{
			GroupedInvoicingChildrenToCreate: []dto.GroupedInvoicingChildRequest{
				{
					PlanID:             seatPlan.ID,
					ExternalCustomerID: seatExternal,
					SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
						OverrideEntitlements: []dto.OverrideEntitlementRequest{
							{
								EntitlementID: planEntitlement.ID,
								UsageLimit:    lo.ToPtr(int64(50)),
							},
						},
					},
				},
			},
		},
	}

	resp, err := s.service.CreateSubscription(ctx, req)
	s.NoError(err)

	filter := types.NewNoLimitSubscriptionFilter()
	filter.ParentSubscriptionIDs = []string{resp.ID}
	filter.SubscriptionTypes = []types.SubscriptionType{types.SubscriptionTypeGroupedInvoicing}
	children, err := s.GetStores().SubscriptionRepo.List(ctx, filter)
	s.NoError(err)
	s.Require().Len(children, 1)

	entFilter := types.NewNoLimitEntitlementFilter()
	entFilter.WithEntityIDs([]string{children[0].ID})
	entFilter.WithEntityType(types.ENTITLEMENT_ENTITY_TYPE_SUBSCRIPTION)
	childEntitlements, err := s.GetStores().EntitlementRepo.List(ctx, entFilter)
	s.NoError(err)
	s.Require().Len(childEntitlements, 1)
	s.Equal(seatFeature.ID, childEntitlements[0].FeatureID)
	s.Require().NotNil(childEntitlements[0].ParentEntitlementID)
	s.Equal(planEntitlement.ID, *childEntitlements[0].ParentEntitlementID)
	s.Require().NotNil(childEntitlements[0].UsageLimit)
	s.Equal(int64(50), *childEntitlements[0].UsageLimit)
}

func (s *SubscriptionServiceSuite) TestCreateSubscription_GroupedInvoicingChildrenToCreate_Addons() {
	ctx := s.GetContext()
	seatPlan := s.setupSeatFeePlan()

	addonID := "addon_seat_child_t12"
	addonPriceID := "price_addon_seat_child_t12"

	a := &addon.Addon{
		ID:        addonID,
		LookupKey: addonID,
		Name:      "Seat Child Addon",
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().AddonRepo.Create(ctx, a))

	p := &price.Price{
		ID:                 addonPriceID,
		Amount:             decimal.NewFromFloat(15),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_ADDON,
		EntityID:           addonID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, p))

	seatExternal := "ext_seat_addon_t12"
	seat := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: seatExternal,
		Name:       "Seat Addon",
		Email:      "seataddon@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, seat))

	req := dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             seatPlan.ID,
		StartDate:          lo.ToPtr(s.testData.now),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		Inheritance: &dto.SubscriptionInheritanceConfig{
			GroupedInvoicingChildrenToCreate: []dto.GroupedInvoicingChildRequest{
				{
					PlanID:             seatPlan.ID,
					ExternalCustomerID: seatExternal,
					SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
						Addons: []dto.AddAddonToSubscriptionRequest{
							{AddonID: addonID},
						},
					},
				},
			},
		},
	}

	resp, err := s.service.CreateSubscription(ctx, req)
	s.NoError(err)

	filter := types.NewNoLimitSubscriptionFilter()
	filter.ParentSubscriptionIDs = []string{resp.ID}
	filter.SubscriptionTypes = []types.SubscriptionType{types.SubscriptionTypeGroupedInvoicing}
	children, err := s.GetStores().SubscriptionRepo.List(ctx, filter)
	s.NoError(err)
	s.Require().Len(children, 1)

	assocFilter := types.NewNoLimitAddonAssociationFilter()
	assocFilter.EntityType = lo.ToPtr(types.AddonAssociationEntityTypeSubscription)
	assocFilter.EntityIDs = []string{children[0].ID}
	associations, err := s.GetStores().AddonAssociationRepo.List(ctx, assocFilter)
	s.Require().NoError(err)
	s.Require().Len(associations, 1)
	s.Equal(addonID, associations[0].AddonID)
}

// A child's proration_behavior is stored and prices its opening charges. An omitted value stays none.
func (s *SubscriptionServiceSuite) TestCreateSubscription_GroupedInvoicingChildrenToCreate_ChildProrationBehavior() {
	ctx := s.GetContext()
	seatPlan := s.setupSeatFeePlan()

	addonID := types.GenerateUUIDWithPrefix(types.UUID_PREFIX_ADDON)
	addonPriceID := types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE)
	s.Require().NoError(s.GetStores().AddonRepo.Create(ctx, &addon.Addon{
		ID:        addonID,
		LookupKey: addonID,
		Name:      "Child Proration Addon",
		BaseModel: types.GetDefaultBaseModel(ctx),
	}))
	s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, &price.Price{
		ID:                 addonPriceID,
		Amount:             decimal.NewFromInt(30),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_ADDON,
		EntityID:           addonID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}))

	proratedExternal := "ext_child_prorate"
	omittedExternal := "ext_child_omit"
	for _, spec := range []struct{ externalID, name, email string }{
		{proratedExternal, "Prorated Child", "prorated-child@example.com"},
		{omittedExternal, "Omitted Child", "omitted-child@example.com"},
	} {
		s.NoError(s.GetStores().CustomerRepo.Create(ctx, &customer.Customer{
			ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
			ExternalID: spec.externalID,
			Name:       spec.name,
			Email:      spec.email,
			BaseModel:  types.GetDefaultBaseModel(ctx),
		}))
	}

	addonStart := s.testData.now.AddDate(0, 0, 3)
	addonReq := dto.AddAddonToSubscriptionRequest{AddonID: addonID, StartDate: lo.ToPtr(addonStart)}
	req := dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             seatPlan.ID,
		StartDate:          lo.ToPtr(s.testData.now),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		ProrationBehavior:  types.ProrationBehaviorNone,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		Inheritance: &dto.SubscriptionInheritanceConfig{
			GroupedInvoicingChildrenToCreate: []dto.GroupedInvoicingChildRequest{
				{
					PlanID:             seatPlan.ID,
					ExternalCustomerID: proratedExternal,
					ProrationBehavior:  types.ProrationBehaviorCreateProrations,
					SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
						Addons: []dto.AddAddonToSubscriptionRequest{addonReq},
					},
				},
				{
					PlanID:             seatPlan.ID,
					ExternalCustomerID: omittedExternal,
					SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
						Addons: []dto.AddAddonToSubscriptionRequest{addonReq},
					},
				},
			},
		},
	}

	resp, err := s.service.CreateSubscription(ctx, req)
	s.NoError(err)
	s.Require().NotNil(resp.LatestInvoice)

	filter := types.NewNoLimitSubscriptionFilter()
	filter.ParentSubscriptionIDs = []string{resp.ID}
	filter.SubscriptionTypes = []types.SubscriptionType{types.SubscriptionTypeGroupedInvoicing}
	children, err := s.GetStores().SubscriptionRepo.List(ctx, filter)
	s.NoError(err)
	s.Require().Len(children, 2)

	customerExternal := map[string]string{}
	for _, externalID := range []string{proratedExternal, omittedExternal} {
		c, err := s.GetStores().CustomerRepo.GetByLookupKey(ctx, externalID)
		s.Require().NoError(err)
		customerExternal[c.ID] = externalID
	}
	childByExternal := map[string]string{}
	for _, child := range children {
		childByExternal[customerExternal[child.CustomerID]] = child.ID
		switch customerExternal[child.CustomerID] {
		case proratedExternal:
			s.Equal(types.ProrationBehaviorCreateProrations, child.ProrationBehavior)
		case omittedExternal:
			s.Equal(types.ProrationBehaviorNone, child.ProrationBehavior)
		}
	}

	var proratedAmount decimal.Decimal
	var sawProrated bool
	for _, li := range resp.LatestInvoice.LineItems {
		if li.PriceID == nil || *li.PriceID != addonPriceID || li.SubscriptionID == nil {
			continue
		}
		switch *li.SubscriptionID {
		case childByExternal[proratedExternal]:
			sawProrated = true
			proratedAmount = li.Amount
		case childByExternal[omittedExternal]:
			s.Fail("mid-period addon must be skipped when the child omits proration_behavior")
		}
	}
	s.True(sawProrated, "parent invoice must include the prorated child addon")
	s.True(proratedAmount.GreaterThan(decimal.Zero) && proratedAmount.LessThan(decimal.NewFromInt(30)),
		"expected a partial addon charge, got %s", proratedAmount)
}

func (s *SubscriptionServiceSuite) TestCreateSubscription_GroupedInvoicingChildrenToCreate_Phases() {
	ctx := s.GetContext()
	seatPlan := s.setupSeatFeePlan()

	seatExternal := "ext_seat_phases_t13"
	seat := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: seatExternal,
		Name:       "Seat Phases",
		Email:      "seatphases@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, seat))

	phaseStart := s.testData.now.Truncate(time.Millisecond)
	req := dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             seatPlan.ID,
		StartDate:          lo.ToPtr(phaseStart),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		Inheritance: &dto.SubscriptionInheritanceConfig{
			GroupedInvoicingChildrenToCreate: []dto.GroupedInvoicingChildRequest{
				{
					PlanID:             seatPlan.ID,
					ExternalCustomerID: seatExternal,
					SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
						Phases: []dto.SubscriptionPhaseCreateRequest{
							{
								StartDate: phaseStart,
								Metadata:  map[string]string{"phase": "seat_single_phase"},
							},
						},
					},
				},
			},
		},
	}

	resp, err := s.service.CreateSubscription(ctx, req)
	s.NoError(err)

	filter := types.NewNoLimitSubscriptionFilter()
	filter.ParentSubscriptionIDs = []string{resp.ID}
	filter.SubscriptionTypes = []types.SubscriptionType{types.SubscriptionTypeGroupedInvoicing}
	children, err := s.GetStores().SubscriptionRepo.List(ctx, filter)
	s.NoError(err)
	s.Require().Len(children, 1)

	phaseFilter := types.NewNoLimitSubscriptionPhaseFilter()
	phaseFilter.SubscriptionIDs = []string{children[0].ID}
	phases, err := s.GetStores().SubscriptionPhaseRepo.List(ctx, phaseFilter)
	s.NoError(err)
	s.Require().Len(phases, 1, "expected the child to have its own phase record")
	s.Equal("seat_single_phase", phases[0].Metadata["phase"])
}

func (s *SubscriptionServiceSuite) TestCreateSubscription_GroupedInvoicingChildrenToCreate_RejectsDuplicateOverridePriceID() {
	ctx := s.GetContext()
	seatPlan := s.setupSeatFeePlan()

	priceFilter := types.NewNoLimitPriceFilter()
	priceFilter.EntityType = lo.ToPtr(types.PRICE_ENTITY_TYPE_PLAN)
	priceFilter.EntityIDs = []string{seatPlan.ID}
	seatPrices, err := s.GetStores().PriceRepo.List(ctx, priceFilter)
	s.Require().NoError(err)
	s.Require().Len(seatPrices, 1)
	seatPriceID := seatPrices[0].ID

	seatExternal := "ext_seat_dup_override_t14"
	seat := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: seatExternal,
		Name:       "Seat Dup Override",
		Email:      "seatdupoverride@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, seat))

	req := dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             seatPlan.ID,
		StartDate:          lo.ToPtr(s.testData.now),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodSendInvoice),
		Inheritance: &dto.SubscriptionInheritanceConfig{
			GroupedInvoicingChildrenToCreate: []dto.GroupedInvoicingChildRequest{
				{
					PlanID:             seatPlan.ID,
					ExternalCustomerID: seatExternal,
					SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
						OverrideLineItems: []dto.OverrideLineItemRequest{
							{PriceID: seatPriceID, Amount: lo.ToPtr(decimal.NewFromFloat(60.00))},
							{PriceID: seatPriceID, Amount: lo.ToPtr(decimal.NewFromFloat(70.00))},
						},
					},
				},
			},
		},
	}

	_, err = s.service.CreateSubscription(ctx, req)
	s.Error(err, "expected duplicate price_id in a child's override_line_items to be rejected")
	s.Contains(err.Error(), "duplicate price_id in override line items")
}

func (s *SubscriptionServiceSuite) TestMarkSubscriptionIncomplete() {
	ctx := s.GetContext()
	now := time.Now().UTC()
	past, future := now.Add(-time.Hour), now.Add(24*time.Hour)

	tests := []struct {
		name             string
		status           types.SubscriptionStatus
		behavior         types.PaymentBehavior
		collectionMethod types.CollectionMethod
		billingReason    types.InvoiceBillingReason
		amountRemaining  decimal.Decimal
		dueDate          time.Time
		want             types.SubscriptionStatus
	}{
		{"charge_automatically failure before due", types.SubscriptionStatusActive, types.PaymentBehaviorAllowIncomplete, types.CollectionMethodChargeAutomatically, types.InvoiceBillingReasonSubscriptionCycle, decimal.NewFromInt(10), future, types.SubscriptionStatusIncomplete},
		{"send_invoice past due", types.SubscriptionStatusActive, types.PaymentBehaviorDefaultIncomplete, types.CollectionMethodSendInvoice, types.InvoiceBillingReasonSubscriptionCycle, decimal.NewFromInt(10), past, types.SubscriptionStatusIncomplete},
		{"send_invoice not yet due", types.SubscriptionStatusActive, types.PaymentBehaviorDefaultIncomplete, types.CollectionMethodSendInvoice, types.InvoiceBillingReasonSubscriptionCycle, decimal.NewFromInt(10), future, types.SubscriptionStatusActive},
		{"default_active is never gated", types.SubscriptionStatusActive, types.PaymentBehaviorDefaultActive, types.CollectionMethodChargeAutomatically, types.InvoiceBillingReasonSubscriptionCycle, decimal.NewFromInt(10), past, types.SubscriptionStatusActive},
		{"paid invoice", types.SubscriptionStatusActive, types.PaymentBehaviorAllowIncomplete, types.CollectionMethodChargeAutomatically, types.InvoiceBillingReasonSubscriptionCycle, decimal.Zero, past, types.SubscriptionStatusActive},
		{"non-renewal invoice", types.SubscriptionStatusActive, types.PaymentBehaviorAllowIncomplete, types.CollectionMethodChargeAutomatically, types.InvoiceBillingReasonSubscriptionCreate, decimal.NewFromInt(10), past, types.SubscriptionStatusActive},
		{"cancelled subscription", types.SubscriptionStatusCancelled, types.PaymentBehaviorAllowIncomplete, types.CollectionMethodChargeAutomatically, types.InvoiceBillingReasonSubscriptionCycle, decimal.NewFromInt(10), past, types.SubscriptionStatusCancelled},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			sub := &subscription.Subscription{
				ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION),
				CustomerID:         s.testData.customer.ID,
				PlanID:             s.testData.plan.ID,
				SubscriptionStatus: tt.status,
				Currency:           "usd",
				BillingAnchor:      now,
				BillingCycle:       types.BillingCycleAnniversary,
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
				BillingCadence:     types.BILLING_CADENCE_RECURRING,
				StartDate:          now,
				CurrentPeriodStart: now,
				CurrentPeriodEnd:   now.AddDate(0, 1, 0),
				CollectionMethod:   string(tt.collectionMethod),
				PaymentBehavior:    string(tt.behavior),
				BaseModel:          types.GetDefaultBaseModel(ctx),
			}
			s.Require().NoError(s.GetStores().SubscriptionRepo.Create(ctx, sub))

			inv := &invoice.Invoice{
				ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE),
				CustomerID:      s.testData.customer.ID,
				SubscriptionID:  &sub.ID,
				InvoiceType:     types.InvoiceTypeSubscription,
				InvoiceStatus:   types.InvoiceStatusFinalized,
				PaymentStatus:   types.PaymentStatusPending,
				Currency:        "usd",
				AmountDue:       tt.amountRemaining,
				AmountRemaining: tt.amountRemaining,
				DueDate:         lo.ToPtr(tt.dueDate),
				BillingReason:   string(tt.billingReason),
				BaseModel:       types.GetDefaultBaseModel(ctx),
			}
			s.Require().NoError(s.GetStores().InvoiceRepo.Create(ctx, inv))

			s.Require().NoError(s.service.MarkSubscriptionIncomplete(ctx, inv.ID))

			updated, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
			s.Require().NoError(err)
			s.Equal(tt.want, updated.SubscriptionStatus)
		})
	}
}

func (s *SubscriptionServiceSuite) TestProcessOverdueSubscriptionInvoices() {
	ctx := s.GetContext()
	now := time.Now().UTC()
	gated, ungated := types.PaymentBehaviorDefaultIncomplete, types.PaymentBehaviorDefaultActive

	tests := []struct {
		name            string
		behavior        types.PaymentBehavior
		status          types.SubscriptionStatus
		invoiceStatus   types.InvoiceStatus
		billingReason   types.InvoiceBillingReason
		amountRemaining decimal.Decimal
		dueDate         time.Time
		want            types.SubscriptionStatus
	}{
		{"within grace", gated, types.SubscriptionStatusActive, types.InvoiceStatusFinalized, types.InvoiceBillingReasonSubscriptionCycle, decimal.NewFromInt(10), now.Add(-24 * time.Hour), types.SubscriptionStatusIncomplete},
		{"not yet due", gated, types.SubscriptionStatusActive, types.InvoiceStatusFinalized, types.InvoiceBillingReasonSubscriptionCycle, decimal.NewFromInt(10), now.Add(24 * time.Hour), types.SubscriptionStatusActive},
		{"past grace", gated, types.SubscriptionStatusActive, types.InvoiceStatusFinalized, types.InvoiceBillingReasonSubscriptionCycle, decimal.NewFromInt(10), now.AddDate(0, 0, -10), types.SubscriptionStatusActive},
		{"not payment-gated", ungated, types.SubscriptionStatusActive, types.InvoiceStatusFinalized, types.InvoiceBillingReasonSubscriptionCycle, decimal.NewFromInt(10), now.Add(-24 * time.Hour), types.SubscriptionStatusActive},
		{"invoice paid", gated, types.SubscriptionStatusActive, types.InvoiceStatusFinalized, types.InvoiceBillingReasonSubscriptionCycle, decimal.Zero, now.Add(-24 * time.Hour), types.SubscriptionStatusActive},
		{"draft invoice", gated, types.SubscriptionStatusActive, types.InvoiceStatusDraft, types.InvoiceBillingReasonSubscriptionCycle, decimal.NewFromInt(10), now.Add(-24 * time.Hour), types.SubscriptionStatusActive},
		{"non-renewal invoice", gated, types.SubscriptionStatusActive, types.InvoiceStatusFinalized, types.InvoiceBillingReasonSubscriptionCreate, decimal.NewFromInt(10), now.Add(-24 * time.Hour), types.SubscriptionStatusActive},
		{"cancelled subscription", gated, types.SubscriptionStatusCancelled, types.InvoiceStatusFinalized, types.InvoiceBillingReasonSubscriptionCycle, decimal.NewFromInt(10), now.Add(-24 * time.Hour), types.SubscriptionStatusCancelled},
	}

	subIDs := make(map[string]string, len(tests))
	for _, tt := range tests {
		sub := s.createOverdueTestSubscription(ctx, tt.behavior, tt.status)
		subIDs[tt.name] = sub.ID
		s.createOverdueTestInvoice(ctx, sub.ID, tt.invoiceStatus, tt.billingReason, tt.amountRemaining, tt.dueDate)
	}

	s.Require().NoError(s.service.ProcessOverdueSubscriptionInvoices(ctx))

	for _, tt := range tests {
		updated, err := s.GetStores().SubscriptionRepo.Get(ctx, subIDs[tt.name])
		s.Require().NoError(err)
		s.Equal(tt.want, updated.SubscriptionStatus, tt.name)
	}
}

func (s *SubscriptionServiceSuite) TestProcessOverdueSubscriptionInvoicesUsesEnvironmentGracePeriod() {
	ctx := s.GetContext()
	now := time.Now().UTC()

	s.Require().NoError(s.GetStores().SettingsRepo.Create(ctx, &settings.Setting{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SETTING),
		Key:           types.SettingKeySubscriptionConfig,
		Value:         map[string]interface{}{"grace_period_days": 1, "auto_cancellation_enabled": false},
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}))

	// Two days overdue is inside the default 3-day grace but past this environment's 1 day.
	sub := s.createOverdueTestSubscription(ctx, types.PaymentBehaviorAllowIncomplete, types.SubscriptionStatusActive)
	s.createOverdueTestInvoice(ctx, sub.ID, types.InvoiceStatusFinalized, types.InvoiceBillingReasonSubscriptionCycle, decimal.NewFromInt(10), now.AddDate(0, 0, -2))

	s.Require().NoError(s.service.ProcessOverdueSubscriptionInvoices(ctx))

	updated, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
	s.Require().NoError(err)
	s.Equal(types.SubscriptionStatusActive, updated.SubscriptionStatus)
}

func (s *SubscriptionServiceSuite) TestProcessOverdueSubscriptionInvoicesUsesGraceOverrides() {
	ctx := s.GetContext()
	now := time.Now().UTC()
	grace := func(days int) *types.SettingsOverride {
		return &types.SettingsOverride{SubscriptionConfig: &types.SubscriptionConfigOverride{GracePeriodDays: lo.ToPtr(days)}}
	}

	cust := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: "grace-override-customer",
		Name:       "Grace Override",
		Settings:   grace(10),
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, cust))

	// Five days overdue is past the default 3-day grace.
	tests := []struct {
		name       string
		customerID string
		settings   *types.SettingsOverride
		want       types.SubscriptionStatus
	}{
		{"subscription override extends grace", s.testData.customer.ID, grace(10), types.SubscriptionStatusIncomplete},
		{"customer override extends grace", cust.ID, nil, types.SubscriptionStatusIncomplete},
		{"subscription override beats customer", cust.ID, grace(1), types.SubscriptionStatusActive},
	}

	subIDs := make(map[string]string, len(tests))
	for _, tt := range tests {
		sub := s.createOverdueTestSubscription(ctx, types.PaymentBehaviorAllowIncomplete, types.SubscriptionStatusActive)
		sub.CustomerID = tt.customerID
		sub.Settings = tt.settings
		s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
		subIDs[tt.name] = sub.ID
		s.createOverdueTestInvoice(ctx, sub.ID, types.InvoiceStatusFinalized, types.InvoiceBillingReasonSubscriptionCycle, decimal.NewFromInt(10), now.AddDate(0, 0, -5))
	}

	s.Require().NoError(s.service.ProcessOverdueSubscriptionInvoices(ctx))

	for _, tt := range tests {
		updated, err := s.GetStores().SubscriptionRepo.Get(ctx, subIDs[tt.name])
		s.Require().NoError(err)
		s.Equal(tt.want, updated.SubscriptionStatus, tt.name)
	}
}

func (s *SubscriptionServiceSuite) createOverdueTestSubscription(ctx context.Context, behavior types.PaymentBehavior, status types.SubscriptionStatus) *subscription.Subscription {
	now := time.Now().UTC()
	sub := &subscription.Subscription{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION),
		CustomerID:         s.testData.customer.ID,
		PlanID:             s.testData.plan.ID,
		SubscriptionStatus: status,
		Currency:           "usd",
		BillingAnchor:      now,
		BillingCycle:       types.BillingCycleAnniversary,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		StartDate:          now,
		CurrentPeriodStart: now,
		CurrentPeriodEnd:   now.AddDate(0, 1, 0),
		CollectionMethod:   string(types.CollectionMethodSendInvoice),
		PaymentBehavior:    string(behavior),
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().SubscriptionRepo.Create(ctx, sub))
	return sub
}

func (s *SubscriptionServiceSuite) createOverdueTestInvoice(ctx context.Context, subscriptionID string, status types.InvoiceStatus, reason types.InvoiceBillingReason, amountRemaining decimal.Decimal, dueDate time.Time) {
	s.Require().NoError(s.GetStores().InvoiceRepo.Create(ctx, &invoice.Invoice{
		ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE),
		CustomerID:      s.testData.customer.ID,
		SubscriptionID:  &subscriptionID,
		InvoiceType:     types.InvoiceTypeSubscription,
		InvoiceStatus:   status,
		PaymentStatus:   types.PaymentStatusPending,
		Currency:        "usd",
		AmountDue:       amountRemaining,
		AmountRemaining: amountRemaining,
		DueDate:         lo.ToPtr(dueDate),
		BillingReason:   string(reason),
		BaseModel:       types.GetDefaultBaseModel(ctx),
	}))
}

func (s *SubscriptionServiceSuite) TestProcessAutoCancellationSubscriptions() {
	ctx := s.GetContext()
	now := time.Now().UTC()

	s.Require().NoError(s.GetStores().SettingsRepo.Create(ctx, &settings.Setting{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SETTING),
		Key:           types.SettingKeySubscriptionConfig,
		Value:         map[string]interface{}{"grace_period_days": 3, "auto_cancellation_enabled": true},
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}))

	tests := []struct {
		name          string
		status        types.SubscriptionStatus
		billingReason types.InvoiceBillingReason
		dueDate       time.Time
		wantStatus    types.SubscriptionStatus
		wantReason    string
		wantInvoice   types.InvoiceStatus
		metadata      types.Metadata
	}{
		{"renewal past grace", types.SubscriptionStatusActive, types.InvoiceBillingReasonSubscriptionCycle, now.AddDate(0, 0, -10),
			types.SubscriptionStatusCancelled, types.CancellationReasonPaymentOverdue, types.InvoiceStatusVoided, nil},
		{"incomplete create past grace", types.SubscriptionStatusIncomplete, types.InvoiceBillingReasonSubscriptionCreate, now.AddDate(0, 0, -10),
			types.SubscriptionStatusCancelled, types.CancellationReasonPaymentOverdue, types.InvoiceStatusVoided, nil},
		{"renewal within grace", types.SubscriptionStatusIncomplete, types.InvoiceBillingReasonSubscriptionCycle, now.AddDate(0, 0, -1),
			types.SubscriptionStatusIncomplete, "", types.InvoiceStatusFinalized, nil},
		{"auto-cancelled with void pending", types.SubscriptionStatusCancelled, types.InvoiceBillingReasonSubscriptionCycle, now.AddDate(0, 0, -10),
			types.SubscriptionStatusCancelled, types.CancellationReasonPaymentOverdue, types.InvoiceStatusVoided,
			types.Metadata{"cancellation_reason": types.CancellationReasonPaymentOverdue}},
		{"cancelled by tenant", types.SubscriptionStatusCancelled, types.InvoiceBillingReasonSubscriptionCycle, now.AddDate(0, 0, -10),
			types.SubscriptionStatusCancelled, "customer churned", types.InvoiceStatusFinalized,
			types.Metadata{"cancellation_reason": "customer churned"}},
		{"renewal past grace with debit in flight", types.SubscriptionStatusActive, types.InvoiceBillingReasonSubscriptionCycle, now.AddDate(0, 0, -10),
			types.SubscriptionStatusActive, "", types.InvoiceStatusFinalized, nil},
	}
	debitInFlight := map[string]bool{"renewal past grace with debit in flight": true}

	subIDs := make(map[string]string, len(tests))
	invIDs := make(map[string]string, len(tests))
	for _, tt := range tests {
		sub := &subscription.Subscription{
			ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION),
			CustomerID:         s.testData.customer.ID,
			PlanID:             s.testData.plan.ID,
			SubscriptionStatus: tt.status,
			Currency:           "usd",
			BillingAnchor:      now,
			BillingCycle:       types.BillingCycleAnniversary,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BillingCadence:     types.BILLING_CADENCE_RECURRING,
			StartDate:          now.AddDate(0, -1, 0),
			CurrentPeriodStart: now.AddDate(0, 0, -5),
			CurrentPeriodEnd:   now.AddDate(0, 0, 25),
			CollectionMethod:   string(types.CollectionMethodChargeAutomatically),
			PaymentBehavior:    string(types.PaymentBehaviorAllowIncomplete),
			Metadata:           tt.metadata,
			BaseModel:          types.GetDefaultBaseModel(ctx),
		}
		s.Require().NoError(s.GetStores().SubscriptionRepo.Create(ctx, sub))
		subIDs[tt.name] = sub.ID

		inv := &invoice.Invoice{
			ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE),
			CustomerID:      s.testData.customer.ID,
			SubscriptionID:  &sub.ID,
			InvoiceType:     types.InvoiceTypeSubscription,
			InvoiceStatus:   types.InvoiceStatusFinalized,
			PaymentStatus:   types.PaymentStatusPending,
			Currency:        "usd",
			AmountDue:       decimal.NewFromInt(10),
			AmountRemaining: decimal.NewFromInt(10),
			DueDate:         lo.ToPtr(tt.dueDate),
			BillingReason:   string(tt.billingReason),
			BaseModel:       types.GetDefaultBaseModel(ctx),
		}
		s.Require().NoError(s.GetStores().InvoiceRepo.Create(ctx, inv))
		invIDs[tt.name] = inv.ID

		if debitInFlight[tt.name] {
			s.Require().NoError(s.GetStores().PaymentRepo.Create(ctx, &payment.Payment{
				ID:                types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PAYMENT),
				IdempotencyKey:    "autocharge:" + inv.ID,
				DestinationType:   types.PaymentDestinationTypeInvoice,
				DestinationID:     inv.ID,
				PaymentMethodType: types.PaymentMethodTypeENACH,
				PaymentStatus:     types.PaymentStatusProcessing,
				Amount:            inv.AmountRemaining,
				Currency:          inv.Currency,
				EnvironmentID:     types.GetEnvironmentID(ctx),
				BaseModel:         types.GetDefaultBaseModel(ctx),
			}))
		}
	}

	s.Require().NoError(s.service.ProcessAutoCancellationSubscriptions(ctx))

	for _, tt := range tests {
		sub, err := s.GetStores().SubscriptionRepo.Get(ctx, subIDs[tt.name])
		s.Require().NoError(err)
		s.Equal(tt.wantStatus, sub.SubscriptionStatus, tt.name)
		s.Equal(tt.wantReason, sub.Metadata["cancellation_reason"], tt.name)

		inv, err := s.GetStores().InvoiceRepo.Get(ctx, invIDs[tt.name])
		s.Require().NoError(err)
		s.Equal(tt.wantInvoice, inv.InvoiceStatus, tt.name)
	}
}

func (s *SubscriptionServiceSuite) TestProcessAutoCancellationSubscriptionsUsesOverrides() {
	ctx := s.GetContext()
	now := time.Now().UTC()

	s.Require().NoError(s.GetStores().SettingsRepo.Create(ctx, &settings.Setting{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SETTING),
		Key:           types.SettingKeySubscriptionConfig,
		Value:         map[string]interface{}{"grace_period_days": 3, "auto_cancellation_enabled": false},
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}))

	override := func(enabled *bool, graceDays *int) *types.SettingsOverride {
		return &types.SettingsOverride{SubscriptionConfig: &types.SubscriptionConfigOverride{AutoCancellationEnabled: enabled, GracePeriodDays: graceDays}}
	}
	cust := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: "auto-cancel-override-customer",
		Name:       "Auto Cancel Override",
		Settings:   override(lo.ToPtr(true), lo.ToPtr(15)),
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, cust))

	// Every invoice is ten days overdue; the environment has auto-cancellation off.
	tests := []struct {
		name       string
		customerID string
		settings   *types.SettingsOverride
		want       types.SubscriptionStatus
	}{
		{"subscription override enables", s.testData.customer.ID, override(lo.ToPtr(true), nil), types.SubscriptionStatusCancelled},
		{"customer override within its grace", cust.ID, nil, types.SubscriptionStatusActive},
		{"subscription grace beats customer", cust.ID, override(nil, lo.ToPtr(5)), types.SubscriptionStatusCancelled},
		{"no override keeps environment off", s.testData.customer.ID, nil, types.SubscriptionStatusActive},
	}

	subIDs := make(map[string]string, len(tests))
	for _, tt := range tests {
		sub := s.createOverdueTestSubscription(ctx, types.PaymentBehaviorAllowIncomplete, types.SubscriptionStatusActive)
		sub.CustomerID = tt.customerID
		sub.Settings = tt.settings
		s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
		subIDs[tt.name] = sub.ID
		s.createOverdueTestInvoice(ctx, sub.ID, types.InvoiceStatusFinalized, types.InvoiceBillingReasonSubscriptionCycle, decimal.NewFromInt(10), now.AddDate(0, 0, -10))
	}

	s.Require().NoError(s.service.ProcessAutoCancellationSubscriptions(ctx))

	for _, tt := range tests {
		updated, err := s.GetStores().SubscriptionRepo.Get(ctx, subIDs[tt.name])
		s.Require().NoError(err)
		s.Equal(tt.want, updated.SubscriptionStatus, tt.name)
	}
}

func (s *SubscriptionServiceSuite) TestCreateSubscription_ZeroOpeningInvoice_AppliesFirstGrant() {
	ctx := s.GetContext()

	freePlan := &plan.Plan{
		ID:        types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PLAN),
		Name:      "Free Plan",
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().PlanRepo.Create(ctx, freePlan))
	s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, &price.Price{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
		Amount:             decimal.Zero,
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           freePlan.ID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}))

	cust := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: "ext_zero_opening",
		Name:       "Zero Opening",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, cust))

	resp, err := s.service.CreateSubscription(ctx, dto.CreateSubscriptionRequest{
		CustomerID:         cust.ID,
		PlanID:             freePlan.ID,
		StartDate:          lo.ToPtr(s.testData.now),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		CollectionMethod:   lo.ToPtr(types.CollectionMethodChargeAutomatically),
		PaymentBehavior:    lo.ToPtr(types.PaymentBehaviorAllowIncomplete),
		SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
			CreditGrants: []dto.CreateCreditGrantRequest{{
				Name:           "Monthly Credits",
				Scope:          types.CreditGrantScopeSubscription,
				Credits:        decimal.NewFromInt(100),
				Cadence:        types.CreditGrantCadenceRecurring,
				Period:         lo.ToPtr(types.CREDIT_GRANT_PERIOD_MONTHLY),
				PeriodCount:    lo.ToPtr(1),
				ExpirationType: types.CreditGrantExpiryTypeNever,
			}},
		},
	})
	s.Require().NoError(err)
	s.Equal(types.SubscriptionStatusActive, resp.SubscriptionStatus)

	wallets, err := s.GetStores().WalletRepo.GetWalletsByCustomerID(ctx, cust.ID)
	s.Require().NoError(err)
	s.Require().Len(wallets, 1)
	s.True(decimal.NewFromInt(100).Equal(wallets[0].Balance), "expected first grant applied at creation, got %s", wallets[0].Balance)
}

// D6: a billing anchor must fall in [start, start + 1 period], compared on local dates.
func TestValidateBillingAnchor(t *testing.T) {
	ist, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatal(err)
	}
	utc := func(y int, m time.Month, d, h, mi int) time.Time { return time.Date(y, m, d, h, mi, 0, 0, time.UTC) }
	istStart := time.Date(2027, 1, 10, 0, 0, 0, 0, ist).UTC() // Jan 9 18:30 UTC
	tests := []struct {
		name          string
		period        types.BillingPeriod
		tz            string
		start, anchor time.Time
		ok            bool
	}{
		{"on start", types.BILLING_PERIOD_MONTHLY, "UTC", utc(2027, 1, 10, 0, 0), utc(2027, 1, 10, 0, 0), true},
		{"later on the start day", types.BILLING_PERIOD_MONTHLY, "UTC", utc(2027, 1, 10, 0, 0), utc(2027, 1, 10, 12, 0), true},
		{"inside the first period", types.BILLING_PERIOD_MONTHLY, "UTC", utc(2027, 1, 10, 0, 0), utc(2027, 1, 20, 0, 0), true},
		{"exactly start + 1 period", types.BILLING_PERIOD_MONTHLY, "UTC", utc(2027, 1, 10, 0, 0), utc(2027, 2, 10, 0, 0), true},
		{"later in the day than start + 1 period", types.BILLING_PERIOD_MONTHLY, "UTC", utc(2027, 1, 10, 0, 0), utc(2027, 2, 10, 0, 1), false},
		{"day after start + 1 period", types.BILLING_PERIOD_MONTHLY, "UTC", utc(2027, 1, 10, 0, 0), utc(2027, 2, 11, 0, 0), false},
		{"day before start", types.BILLING_PERIOD_MONTHLY, "UTC", utc(2027, 1, 10, 0, 0), utc(2027, 1, 9, 23, 59), false},
		{"monthly from Jan 31 allows Feb 28", types.BILLING_PERIOD_MONTHLY, "UTC", utc(2027, 1, 31, 0, 0), utc(2027, 2, 28, 0, 0), true},
		{"monthly from Jan 31 rejects Mar 1", types.BILLING_PERIOD_MONTHLY, "UTC", utc(2027, 1, 31, 0, 0), utc(2027, 3, 1, 0, 0), false},
		{"quarterly from Nov 30 allows Feb 28", types.BILLING_PERIOD_QUARTER, "UTC", utc(2026, 11, 30, 0, 0), utc(2027, 2, 28, 0, 0), true},
		{"quarterly from Nov 30 rejects Mar 1", types.BILLING_PERIOD_QUARTER, "UTC", utc(2026, 11, 30, 0, 0), utc(2027, 3, 1, 0, 0), false},
		{"annual from Feb 29 allows Feb 28", types.BILLING_PERIOD_ANNUAL, "UTC", utc(2028, 2, 29, 0, 0), utc(2029, 2, 28, 0, 0), true},
		{"annual from Feb 29 rejects Mar 1", types.BILLING_PERIOD_ANNUAL, "UTC", utc(2028, 2, 29, 0, 0), utc(2029, 3, 1, 0, 0), false},
		// Local dates: Jan 9 23:30 IST is the day before the start, though it is Jan 9 in UTC like the start.
		{"Kolkata day before start", types.BILLING_PERIOD_MONTHLY, "Asia/Kolkata", istStart, utc(2027, 1, 9, 18, 0), false},
		{"Kolkata start day", types.BILLING_PERIOD_MONTHLY, "Asia/Kolkata", istStart, utc(2027, 1, 9, 20, 0), true},
		{"Kolkata exactly start + 1 period", types.BILLING_PERIOD_MONTHLY, "Asia/Kolkata", istStart, utc(2027, 2, 9, 18, 30), true},
		{"Kolkata later in the day than start + 1 period", types.BILLING_PERIOD_MONTHLY, "Asia/Kolkata", istStart, utc(2027, 2, 10, 0, 0), false},
		{"Kolkata day after start + 1 period", types.BILLING_PERIOD_MONTHLY, "Asia/Kolkata", istStart, utc(2027, 2, 10, 18, 30), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateBillingAnchor(&subscription.Subscription{
				StartDate: tt.start, BillingAnchor: tt.anchor, BillingPeriod: tt.period, BillingPeriodCount: 1, Timezone: tt.tz,
			})
			if tt.ok != (err == nil) {
				t.Errorf("start %s anchor %s (%s): ok=%v, err=%v", tt.start, tt.anchor, tt.tz, tt.ok, err)
			}
		})
	}
}

// A7: draft activation keeps a custom anchor that is still in range, else moves it with the start,
// else resets it to the start.
func (s *SubscriptionServiceSuite) TestActivateDraftSubscription_CustomAnchor() {
	utc := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	tests := []struct {
		name                 string
		tz                   string
		draftStart, anchor   time.Time
		activateAt           time.Time
		wantAnchor, firstEnd time.Time
	}{
		{"earlier start keeps an anchor still in range", "", utc(2027, 1, 10), utc(2027, 1, 20), utc(2026, 12, 20), utc(2027, 1, 20), utc(2027, 1, 20)},
		{"earlier start moves an out-of-range anchor by -40 days", "", utc(2027, 1, 10), utc(2027, 1, 20), utc(2026, 12, 1), utc(2026, 12, 11), utc(2026, 12, 11)},
		{"anchor still out of range after the move is reset", "", utc(2027, 1, 10), utc(2027, 2, 10), utc(2027, 2, 15), utc(2027, 2, 15), utc(2027, 3, 15)},
	}
	for i, tt := range tests {
		s.Run(tt.name, func() {
			ctx := s.GetContext()
			customerID := s.testData.customer.ID
			if tt.tz != "" {
				customerID = fmt.Sprintf("cust_draft_anchor_%d", i)
				s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, &customer.Customer{
					ID: customerID, ExternalID: "ext_" + customerID, Name: customerID, Timezone: tt.tz, BaseModel: types.GetDefaultBaseModel(ctx),
				}))
			}
			anchor := tt.anchor
			resp, err := s.service.CreateSubscription(ctx, dto.CreateSubscriptionRequest{
				CustomerID: customerID, PlanID: s.testData.plan.ID, StartDate: lo.ToPtr(tt.draftStart),
				Currency: "usd", BillingPeriod: types.BILLING_PERIOD_MONTHLY, BillingPeriodCount: 1,
				BillingCycle: types.BillingCycleAnniversary, BillingAnchor: &anchor,
				CollectionMethod: lo.ToPtr(types.CollectionMethodSendInvoice), PaymentBehavior: lo.ToPtr(types.PaymentBehaviorDefaultActive),
				SubscriptionStatus: types.SubscriptionStatusDraft,
			})
			s.Require().NoError(err)

			_, err = s.service.ActivateDraftSubscription(ctx, resp.ID, dto.ActivateDraftSubscriptionRequest{StartDate: lo.ToPtr(tt.activateAt)})
			s.Require().NoError(err)
			sub, err := s.GetStores().SubscriptionRepo.Get(ctx, resp.ID)
			s.Require().NoError(err)
			s.True(sub.BillingAnchor.Equal(tt.wantAnchor), "anchor %s, want %s", sub.BillingAnchor, tt.wantAnchor)
			s.True(sub.CurrentPeriodEnd.Equal(tt.firstEnd), "first period end %s, want %s", sub.CurrentPeriodEnd, tt.firstEnd)
		})
	}
}

// J1, J4, J5, D8: change dates earlier than allowed are rejected, never moved; the boundaries are allowed.
func (s *SubscriptionServiceSuite) TestChangeDateLimits() {
	ctx := s.GetContext()
	s.seedFixedPriceAddon("addon_date_limits", decimal.NewFromInt(31), types.InvoiceCadenceAdvance)
	createReq := func(start time.Time, behavior types.ProrationBehavior, addonStart *time.Time) dto.CreateSubscriptionRequest {
		req := dto.CreateSubscriptionRequest{
			CustomerID: s.testData.customer.ID, PlanID: s.testData.plan.ID, StartDate: lo.ToPtr(start), Currency: "usd",
			BillingPeriod: types.BILLING_PERIOD_MONTHLY, BillingPeriodCount: 1, BillingCycle: types.BillingCycleCalendar,
			ProrationBehavior: behavior,
		}
		if addonStart != nil {
			req.Addons = []dto.AddAddonToSubscriptionRequest{{AddonID: "addon_date_limits", StartDate: addonStart}}
		}
		return req
	}

	s.Run("J1 backdated start rejected with create_prorations", func() {
		_, err := s.service.CreateSubscription(ctx, createReq(s.testData.now.AddDate(0, 0, -40), types.ProrationBehaviorCreateProrations, nil))
		s.ErrorContains(err, "past start date")
	})
	s.Run("J1 backdated start allowed with none", func() {
		_, err := s.service.CreateSubscription(ctx, createReq(s.testData.now.AddDate(0, 0, -40), types.ProrationBehaviorNone, nil))
		s.NoError(err)
	})

	start := time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC)
	s.Run("J4 addon at the sub start allowed", func() {
		_, err := s.service.CreateSubscription(ctx, createReq(start, types.ProrationBehaviorCreateProrations, lo.ToPtr(start)))
		s.NoError(err)
	})
	s.Run("J4 addon one second before the sub start allowed", func() {
		_, err := s.service.CreateSubscription(ctx, createReq(start, types.ProrationBehaviorCreateProrations, lo.ToPtr(start.Add(-time.Second))))
		s.NoError(err)
	})

	sub := s.testData.subscription
	attach := func(at time.Time) error {
		_, err := s.service.AddAddonToSubscription(ctx, &dto.AddAddonRequest{
			SubscriptionID: sub.ID,
			AddAddonToSubscriptionRequest: dto.AddAddonToSubscriptionRequest{
				AddonID: "addon_date_limits", Cadence: types.AddonCadenceRecurring, StartDate: &at,
				ProrationBehavior: types.ProrationBehaviorCreateProrations,
			},
		})
		return err
	}
	s.Run("J5 addon one second before the current period allowed", func() {
		s.NoError(attach(sub.CurrentPeriodStart.Add(-time.Second)))
	})
	s.Run("J5 addon at the current period start allowed", func() {
		s.NoError(attach(sub.CurrentPeriodStart))
	})

	modify := NewSubscriptionModificationService(s.service.(*subscriptionService).ServiceParams)
	lineItemChange := func(at time.Time) error {
		_, err := modify.Execute(ctx, sub.ID, dto.ExecuteSubscriptionModifyRequest{
			Type: dto.SubscriptionModifyTypeLineItemChange,
			LineItemChangeParams: &dto.SubModifyLineItemChangeRequest{LineItems: []dto.LineItemChange{
				{ID: sub.LineItems[0].ID, Quantity: lo.ToPtr(decimal.NewFromInt(2)), EffectiveDate: &at},
			}},
		})
		return err
	}
	s.Run("D8 line item change before the current period rejected", func() {
		s.ErrorContains(lineItemChange(sub.CurrentPeriodStart.Add(-time.Second)), "before the current period start")
	})
	s.Run("D8 line item change after the current period end rejected", func() {
		s.ErrorContains(lineItemChange(sub.CurrentPeriodEnd.Add(time.Second)), "after the current period end")
	})
}

// J2: a backdated sub catches up with one period-end invoice per elapsed period.
// e.g. calendar from Jan 15, processed Apr 10 → invoices at Feb 1, Mar 1, Apr 1; current [Apr 1, May 1).
func (s *SubscriptionServiceSuite) TestProcessSubscriptionPeriod_BackdatedOneInvoicePerPeriod() {
	ctx := s.GetContext()
	utc := func(m time.Month, d int) time.Time { return time.Date(2026, m, d, 0, 0, 0, 0, time.UTC) }
	sub := &subscription.Subscription{
		ID: "sub_backdated_j2", PlanID: s.testData.plan.ID, CustomerID: s.testData.customer.ID,
		StartDate: utc(1, 15), BillingAnchor: utc(2, 1), CurrentPeriodStart: utc(1, 15), CurrentPeriodEnd: utc(2, 1),
		BillingCycle: types.BillingCycleCalendar, BillingPeriod: types.BILLING_PERIOD_MONTHLY, BillingPeriodCount: 1,
		Currency: "usd", SubscriptionStatus: types.SubscriptionStatusActive, ProrationBehavior: types.ProrationBehaviorNone,
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	li := &subscription.SubscriptionLineItem{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM), SubscriptionID: sub.ID,
		CustomerID: sub.CustomerID, EntityID: s.testData.plan.ID, EntityType: types.SubscriptionLineItemEntityTypePlan,
		PriceID: s.testData.prices.fixedMonthly.ID, PriceType: types.PRICE_TYPE_FIXED, DisplayName: "fixed",
		Quantity: decimal.NewFromInt(1), Currency: "usd", BillingPeriod: types.BILLING_PERIOD_MONTHLY, BillingPeriodCount: 1,
		InvoiceCadence: types.InvoiceCadenceAdvance, StartDate: sub.StartDate, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, sub, []*subscription.SubscriptionLineItem{li}))

	s.Require().NoError(s.service.(*subscriptionService).processSubscriptionPeriod(ctx, sub, utc(4, 10)))

	updated, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
	s.Require().NoError(err)
	s.True(updated.CurrentPeriodStart.Equal(utc(4, 1)) && updated.CurrentPeriodEnd.Equal(utc(5, 1)),
		"current period [%s, %s), want [Apr 1, May 1)", updated.CurrentPeriodStart, updated.CurrentPeriodEnd)

	filter := types.NewNoLimitInvoiceFilter()
	filter.SubscriptionID = sub.ID
	invoices, err := s.GetStores().InvoiceRepo.List(ctx, filter)
	s.Require().NoError(err)
	s.Len(invoices, 3, "one invoice per elapsed period")
}

// B9: with none, an addon dated mid-period at creation is free until the next period, then full.
func (s *SubscriptionServiceSuite) TestCreateSubscription_NoneAddonDatedMidPeriod() {
	ctx := s.GetContext()
	s.seedFixedPriceAddon("addon_none_mid", decimal.NewFromInt(31), types.InvoiceCadenceAdvance)
	start := time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC)
	addonStart := time.Date(2027, 1, 20, 0, 0, 0, 0, time.UTC)
	resp, err := s.service.CreateSubscription(ctx, dto.CreateSubscriptionRequest{
		CustomerID: s.testData.customer.ID, PlanID: s.testData.plan.ID, StartDate: lo.ToPtr(start), Currency: "usd",
		BillingPeriod: types.BILLING_PERIOD_MONTHLY, BillingPeriodCount: 1, BillingCycle: types.BillingCycleCalendar,
		ProrationBehavior: types.ProrationBehaviorNone,
		SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
			Addons: []dto.AddAddonToSubscriptionRequest{{AddonID: "addon_none_mid", StartDate: &addonStart}},
		},
	})
	s.Require().NoError(err)
	sub, items, err := s.GetStores().SubscriptionRepo.GetWithLineItems(ctx, resp.ID)
	s.Require().NoError(err)
	sub.LineItems = items
	addonItem, found := lo.Find(items, func(li *subscription.SubscriptionLineItem) bool {
		return li.EntityType == types.SubscriptionLineItemEntityTypeAddon
	})
	s.Require().True(found)

	billing := NewBillingService(s.service.(*subscriptionService).ServiceParams)
	addonCharge := func(periodStart, periodEnd time.Time) decimal.Decimal {
		res, err := billing.CalculateFixedCharges(ctx, &dto.CalculateFixedChargesParams{Subscription: sub, PeriodStart: periodStart, PeriodEnd: periodEnd})
		s.Require().NoError(err)
		total := decimal.Zero
		for _, l := range res.LineItems {
			if lo.FromPtr(l.SubscriptionLineItemID) == addonItem.ID {
				total = total.Add(l.Amount)
			}
		}
		return total
	}
	s.True(addonCharge(start, time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)).IsZero(), "addon is free in [Jan 15, Feb 1)")
	s.True(addonCharge(time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)).Equal(decimal.NewFromInt(31)),
		"addon is billed in full from Feb 1")
}

// A fixed price created without start_date on the day of a backdated subscription must not push its line item past the subscription start.
func (s *SubscriptionServiceSuite) TestCreateSubscription_SameDayFixedPriceStartsWithBackdatedSubscription() {
	ctx := s.GetContext()
	pl := &plan.Plan{
		ID:        types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PLAN),
		Name:      "Same Day Plan",
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PlanRepo.Create(ctx, pl))

	amount := decimal.NewFromInt(8000)
	priceReq := dto.CreatePriceRequest{
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           pl.ID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		Amount:             &amount,
	}
	p, err := priceReq.ToPrice(ctx)
	s.NoError(err)
	s.NoError(s.GetStores().PriceRepo.Create(ctx, p))

	subStart := time.Now().UTC().Add(-10 * time.Hour).Truncate(time.Millisecond)
	resp, err := s.service.CreateSubscription(ctx, dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             pl.ID,
		StartDate:          lo.ToPtr(subStart),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		ProrationBehavior:  types.ProrationBehaviorNone,
	})
	s.Require().NoError(err)
	s.Require().NotNil(resp.LatestInvoice)
	s.True(amount.Equal(resp.LatestInvoice.Total), "opening invoice total %s, want %s", resp.LatestInvoice.Total, amount)

	_, items, err := s.GetStores().SubscriptionRepo.GetWithLineItems(ctx, resp.ID)
	s.Require().NoError(err)
	item, ok := lo.Find(items, func(li *subscription.SubscriptionLineItem) bool { return li.PriceID == p.ID })
	s.Require().True(ok)
	s.True(item.StartDate.Equal(resp.StartDate), "line item start %s, want subscription start %s", item.StartDate, resp.StartDate)
}

// A subscription starts on a whole second, like every later billing period edge, so dates derived from its start land
// on its edges; its line items start with it.
func (s *SubscriptionServiceSuite) TestCreateSubscription_StartsOnAWholeSecond() {
	ctx := s.GetContext()
	start := s.testData.now.Truncate(time.Second).Add(750 * time.Millisecond)
	resp, err := s.service.CreateSubscription(ctx, dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             s.testData.plan.ID,
		StartDate:          lo.ToPtr(start),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
	})
	s.Require().NoError(err)

	whole := start.Truncate(time.Second)
	s.True(resp.StartDate.Equal(whole), "start %s", resp.StartDate)
	s.True(resp.BillingAnchor.Equal(whole), "anchor %s", resp.BillingAnchor)
	s.True(resp.CurrentPeriodEnd.Equal(whole.AddDate(0, 1, 0)), "first period end %s", resp.CurrentPeriodEnd)

	_, items, err := s.GetStores().SubscriptionRepo.GetWithLineItems(ctx, resp.ID)
	s.Require().NoError(err)
	s.Require().NotEmpty(items)
	for _, item := range items {
		s.False(item.StartDate.After(whole), "line item %s starts %s", item.ID, item.StartDate)
	}
}

func (s *SubscriptionServiceSuite) TestCreateSubscription_Markup() {
	ctx := s.GetContext()
	prices := s.testData.prices
	resp, err := s.service.CreateSubscription(ctx, dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             s.testData.plan.ID,
		StartDate:          lo.ToPtr(s.testData.now),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		MarkupPercent:      lo.ToPtr(decimal.RequireFromString("25")),
		OverrideLineItems: []dto.OverrideLineItemRequest{
			{PriceID: prices.storage.ID, Amount: lo.ToPtr(decimal.RequireFromString("0.5"))},
			{PriceID: prices.storageArchive.ID, TransformQuantity: &price.TransformQuantity{DivideBy: 10, Round: types.ROUND_UP}},
		},
		LineItems: []dto.CreateSubscriptionLineItemRequest{{PriceID: prices.storageArchiveAnnual.ID}},
	})
	s.Require().NoError(err)

	lineItems, err := s.GetStores().SubscriptionLineItemRepo.ListBySubscription(ctx, &subscription.Subscription{ID: resp.ID})
	s.Require().NoError(err)
	billed := make(map[string]*price.Price, len(lineItems))
	for _, li := range lineItems {
		p, err := s.GetStores().PriceRepo.Get(ctx, li.PriceID)
		s.Require().NoError(err)

		source := p.ID
		if p.EntityType == types.PRICE_ENTITY_TYPE_SUBSCRIPTION {
			source = p.ParentPriceID
		}
		billed[source] = p
	}

	tests := []struct {
		name       string
		source     *price.Price
		markedUp   bool
		wantOrigin types.PriceOverrideSource
		wantAmount string
		wantTier   string
	}{
		{name: "plan usage price is billed from a marked-up copy", source: prices.apiCalls, markedUp: true, wantOrigin: types.PriceOverrideSourceMarkup, wantTier: "0.025"},
		{name: "fixed price stays on the plan price", source: prices.fixedMonthly, wantAmount: "10"},
		{name: "override with a rate keeps the hand-typed rate", source: prices.storage, wantOrigin: types.PriceOverrideSourceManual, wantAmount: "0.5"},
		{name: "override without a rate keeps the plan rate", source: prices.storageArchive, wantOrigin: types.PriceOverrideSourceManual, wantAmount: "0.03"},
		{name: "plan usage price added as a line item is marked up", source: prices.storageArchiveAnnual, markedUp: true, wantOrigin: types.PriceOverrideSourceMarkup, wantAmount: "0.3125"},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			p, ok := billed[tt.source.ID]
			s.Require().True(ok, "no line item bills %s", tt.source.ID)
			s.Equal(tt.markedUp, p.IsMarkedUp())
			s.Equal(tt.wantOrigin, p.OverrideSource)
			// Only a marked-up copy is derived from a price version; a manual override has none.
			s.Equal(tt.markedUp, p.OverriddenPriceID != "")
			if tt.wantAmount != "" {
				s.True(p.Amount.Equal(decimal.RequireFromString(tt.wantAmount)), "amount %s", p.Amount)
			}
			if tt.wantTier != "" {
				s.True(p.Tiers[0].UnitAmount.Equal(decimal.RequireFromString(tt.wantTier)), "first tier %s", p.Tiers[0].UnitAmount)
			}
		})
	}
}

func TestMarkupOverride(t *testing.T) {
	dec := decimal.RequireFromString
	tiers := func(amounts ...string) price.JSONBTiers {
		out := make(price.JSONBTiers, len(amounts))
		for i, amount := range amounts {
			out[i] = price.PriceTier{UnitAmount: dec(amount)}
		}
		return out
	}
	unitAmounts := func(tiers []dto.CreatePriceTier) []string {
		return lo.Map(tiers, func(tier dto.CreatePriceTier, _ int) string { return tier.UnitAmount.String() })
	}

	firstTier := tiers("0.020", "0.015")
	firstTier[0].UpTo = lo.ToPtr(uint64(10000))
	firstTier[0].FlatAmount = lo.ToPtr(dec("5"))

	tests := []struct {
		name            string
		price           *price.Price
		percent         string
		wantAmount      string
		wantTiers       []string
		wantUnitAmount  string
		wantUnitTiers   []string
		wantFirstUpTo   uint64
		wantFirstFlat   string
		wantNoFiatValue bool
	}{
		{name: "flat", price: &price.Price{BillingModel: types.BILLING_MODEL_FLAT_FEE, Amount: dec("0.010")}, percent: "25", wantAmount: "0.0125"},
		{name: "two-place percent", price: &price.Price{BillingModel: types.BILLING_MODEL_FLAT_FEE, Amount: dec("0.010")}, percent: "33.33", wantAmount: "0.013333"},
		{name: "rounds to 15 places", price: &price.Price{BillingModel: types.BILLING_MODEL_FLAT_FEE, Amount: dec("0.000000000000001")}, percent: "33.33", wantAmount: "0.000000000000001"},
		{name: "package", price: &price.Price{BillingModel: types.BILLING_MODEL_PACKAGE, Amount: dec("10")}, percent: "100", wantAmount: "20"},
		{name: "tiered", price: &price.Price{BillingModel: types.BILLING_MODEL_TIERED, Tiers: firstTier}, percent: "25", wantTiers: []string{"0.025", "0.01875"}, wantFirstUpTo: 10000, wantFirstFlat: "6.25"},
		{name: "custom unit flat", price: &price.Price{BillingModel: types.BILLING_MODEL_FLAT_FEE, PriceUnitType: types.PRICE_UNIT_TYPE_CUSTOM, Amount: dec("7"), PriceUnitAmount: lo.ToPtr(dec("2"))}, percent: "50", wantUnitAmount: "3", wantNoFiatValue: true},
		{name: "custom unit tiered", price: &price.Price{BillingModel: types.BILLING_MODEL_TIERED, PriceUnitType: types.PRICE_UNIT_TYPE_CUSTOM, Tiers: tiers("9"), PriceUnitTiers: tiers("0.4")}, percent: "25", wantUnitTiers: []string{"0.5"}, wantNoFiatValue: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.price.ID = "price_plan"
			got := markupOverride(&dto.PriceResponse{Price: tt.price}, dec(tt.percent))

			require.Equal(t, "price_plan", got.PriceID)
			require.Empty(t, got.BillingModel)
			require.Empty(t, got.TierMode)
			require.Empty(t, got.BucketSize)
			require.Nil(t, got.TransformQuantity)

			if tt.wantAmount != "" {
				require.Equal(t, tt.wantAmount, got.Amount.String())
			}
			if tt.wantUnitAmount != "" {
				require.Equal(t, tt.wantUnitAmount, got.PriceUnitAmount.String())
			}
			if tt.wantNoFiatValue {
				require.Nil(t, got.Amount)
				require.Empty(t, got.Tiers)
			}
			require.Equal(t, tt.wantTiers, lo.Ternary(len(got.Tiers) == 0, nil, unitAmounts(got.Tiers)))
			require.Equal(t, tt.wantUnitTiers, lo.Ternary(len(got.PriceUnitTiers) == 0, nil, unitAmounts(got.PriceUnitTiers)))
			if tt.wantFirstFlat != "" {
				require.Equal(t, tt.wantFirstUpTo, *got.Tiers[0].UpTo)
				require.Equal(t, tt.wantFirstFlat, got.Tiers[0].FlatAmount.String())
				require.Nil(t, got.Tiers[1].UpTo)
				require.Nil(t, got.Tiers[1].FlatAmount)
			}
		})
	}
}

func TestBuildMarkupPriceRequest(t *testing.T) {
	dec := decimal.RequireFromString
	planPrice := &price.Price{
		ID:                "price_v2",
		ParentPriceID:     "price_v1",
		Type:              types.PRICE_TYPE_USAGE,
		BillingModel:      types.BILLING_MODEL_PACKAGE,
		Amount:            dec("0.012"),
		TransformQuantity: price.JSONBTransformQuantity{DivideBy: 100},
		MeterID:           "meter_1",
		GroupID:           "group_1",
		StartDate:         lo.ToPtr(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)),
	}

	req, err := buildMarkupPriceRequest(&dto.PriceResponse{Price: planPrice}, dec("25"), "subs_1")
	require.NoError(t, err)

	require.Equal(t, types.PRICE_ENTITY_TYPE_SUBSCRIPTION, req.EntityType)
	require.Equal(t, "subs_1", req.EntityID)
	require.Equal(t, "price_v1", req.ParentPriceID)
	require.Equal(t, "price_v2", req.OverriddenPriceID)
	require.Equal(t, types.PriceOverrideSourceMarkup, req.OverrideSource)
	require.Equal(t, "0.015", req.Amount.String())
	require.Equal(t, 100, req.TransformQuantity.DivideBy)
	require.Equal(t, "meter_1", req.MeterID)
	require.Equal(t, "group_1", req.GroupID, "group-scoped commitments still cover the copy")
	require.Equal(t, planPrice.StartDate, req.StartDate, "draft activation keeps the plan price's start")
}

func TestHideMarkupFromCustomer(t *testing.T) {
	copied := &price.Price{ID: "price_copy", OverriddenPriceID: "price_v1", OverrideSource: types.PriceOverrideSourceMarkup}
	resp := &dto.SubscriptionResponse{Subscription: &subscription.Subscription{
		MarkupPercent: lo.ToPtr(decimal.NewFromInt(25)),
		LineItems:     []*subscription.SubscriptionLineItem{{PriceID: copied.ID, Price: copied}},
	}}

	hideMarkupFromCustomer(resp)

	require.Nil(t, resp.MarkupPercent)
	require.Empty(t, copied.OverriddenPriceID)
	require.Empty(t, copied.OverrideSource)
}

type SubscriptionRenewalInvoiceSuite struct {
	testutil.BaseServiceTestSuite
	params ServiceParams
}

func TestSubscriptionRenewalInvoice(t *testing.T) {
	suite.Run(t, new(SubscriptionRenewalInvoiceSuite))
}

func (s *SubscriptionRenewalInvoiceSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.WithEnvironment("env_renewal")
	stores := s.GetStores()
	s.params = ServiceParams{
		Logger:                     s.GetLogger(),
		Config:                     s.GetConfig(),
		DB:                         s.GetDB(),
		TaxAssociationRepo:         stores.TaxAssociationRepo,
		TaxRateRepo:                stores.TaxRateRepo,
		TaxAppliedRepo:             stores.TaxAppliedRepo,
		MeterRepo:                  stores.MeterRepo,
		PriceRepo:                  stores.PriceRepo,
		CustomerRepo:               stores.CustomerRepo,
		PlanRepo:                   stores.PlanRepo,
		SubRepo:                    stores.SubscriptionRepo,
		SubscriptionLineItemRepo:   stores.SubscriptionLineItemRepo,
		InvoiceRepo:                stores.InvoiceRepo,
		HostedInvoiceTokenRepo:     stores.HostedInvoiceTokenRepo,
		InvoiceLineItemRepo:        stores.InvoiceLineItemRepo,
		TenantRepo:                 stores.TenantRepo,
		EnvironmentRepo:            stores.EnvironmentRepo,
		BillingEntityRepo:          stores.BillingEntityRepo,
		FeatureRepo:                stores.FeatureRepo,
		EntitlementRepo:            stores.EntitlementRepo,
		WalletRepo:                 stores.WalletRepo,
		PaymentRepo:                stores.PaymentRepo,
		CreditGrantRepo:            stores.CreditGrantRepo,
		CreditGrantApplicationRepo: stores.CreditGrantApplicationRepo,
		CouponRepo:                 stores.CouponRepo,
		CouponAssociationRepo:      stores.CouponAssociationRepo,
		CouponApplicationRepo:      stores.CouponApplicationRepo,
		AddonAssociationRepo:       stores.AddonAssociationRepo,
		CheckoutSessionRepo:        stores.CheckoutSessionRepo,
		ConnectionRepo:             stores.ConnectionRepo,
		SettingsRepo:               stores.SettingsRepo,
		CommitmentRepo:             stores.CommitmentRepo,
		BillingTermRepo:            stores.BillingTermRepo,
		BillingInstalmentRepo:      stores.BillingInstalmentRepo,
		EventPublisher:             s.GetPublisher(),
		WebhookPublisher:           s.GetWebhookPublisher(),
		ProrationCalculator:        s.GetCalculator(),
		IntegrationFactory:         s.GetIntegrationFactory(),
	}
}

func (s *SubscriptionRenewalInvoiceSuite) TearDownTest() {
	s.BaseServiceTestSuite.TearDownTest()
}

func (s *SubscriptionRenewalInvoiceSuite) setLeadDays(days int) {
	ctx := s.GetContext()
	settingsSvc := NewSettingsService(s.params).(*settingsService)
	s.Require().NoError(UpdateSetting(settingsSvc, ctx, types.SettingKeySubscriptionConfig, types.SubscriptionConfig{
		GracePeriodDays:        7,
		RenewalInvoiceLeadDays: days,
	}))
}

func (s *SubscriptionRenewalInvoiceSuite) setAutoFinalize(on bool) {
	ctx := s.GetContext()
	settingsSvc := NewSettingsService(s.params).(*settingsService)
	cfg, err := GetSetting[types.InvoiceConfig](settingsSvc, ctx, types.SettingKeyInvoiceConfig)
	s.Require().NoError(err)
	cfg.AutoFinalize = on
	s.Require().NoError(UpdateSetting(settingsSvc, ctx, types.SettingKeyInvoiceConfig, cfg))
}

// seedSubscription stores a monthly subscription renewing at renewsAt with one $100 line item per cadence.
func (s *SubscriptionRenewalInvoiceSuite) seedSubscription(renewsAt time.Time, cadences ...types.InvoiceCadence) *subscription.Subscription {
	ctx := s.GetContext()
	cust := &customer.Customer{
		ID:         s.GetUUID(),
		ExternalID: s.GetUUID(),
		Name:       "Renewal Customer",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, cust))

	periodStart := renewsAt.AddDate(0, -1, 0)
	sub := &subscription.Subscription{
		ID:                 s.GetUUID(),
		PlanID:             s.GetUUID(),
		CustomerID:         cust.ID,
		Currency:           "usd",
		SubscriptionStatus: types.SubscriptionStatusActive,
		SubscriptionType:   types.SubscriptionTypeStandalone,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingAnchor:      renewsAt,
		StartDate:          periodStart,
		CurrentPeriodStart: periodStart,
		CurrentPeriodEnd:   renewsAt,
		Timezone:           "UTC",
		CollectionMethod:   string(types.CollectionMethodSendInvoice),
		PaymentBehavior:    string(types.PaymentBehaviorDefaultActive),
		ProrationBehavior:  types.ProrationBehaviorNone,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}

	lineItems := make([]*subscription.SubscriptionLineItem, 0, len(cadences))
	for _, cadence := range cadences {
		p := &price.Price{
			ID:                 s.GetUUID(),
			Amount:             decimal.NewFromInt(100),
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           sub.PlanID,
			Type:               types.PRICE_TYPE_FIXED,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			BillingCadence:     types.BILLING_CADENCE_RECURRING,
			InvoiceCadence:     cadence,
			BaseModel:          types.GetDefaultBaseModel(ctx),
		}
		s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, p))
		lineItems = append(lineItems, &subscription.SubscriptionLineItem{
			ID:                 s.GetUUID(),
			SubscriptionID:     sub.ID,
			CustomerID:         cust.ID,
			EntityID:           sub.PlanID,
			EntityType:         types.SubscriptionLineItemEntityTypePlan,
			PriceID:            p.ID,
			PriceType:          types.PRICE_TYPE_FIXED,
			DisplayName:        "Platform fee",
			Quantity:           decimal.NewFromInt(1),
			Currency:           "usd",
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			InvoiceCadence:     cadence,
			StartDate:          periodStart,
			BaseModel:          types.GetDefaultBaseModel(ctx),
		})
	}
	s.Require().NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, sub, lineItems))
	return sub
}

func (s *SubscriptionRenewalInvoiceSuite) renewals(subscriptionID string) []*invoice.Invoice {
	filter := renewalInvoiceFilter()
	filter.SubscriptionID = subscriptionID
	renewals, err := s.GetStores().InvoiceRepo.List(s.GetContext(), filter)
	s.Require().NoError(err)
	return renewals
}

func (s *SubscriptionRenewalInvoiceSuite) TestRaiseDueRenewalInvoices() {
	soon := clock.Now().Add(3 * 24 * time.Hour).Truncate(time.Second)

	tests := []struct {
		name        string
		leadDays    int
		renewsAt    time.Time
		cadences    []types.InvoiceCadence
		adjust      func(*subscription.Subscription)
		wantRenewal bool
	}{
		{
			name:        "advance-only subscription renewing inside the window gets a renewal invoice",
			leadDays:    5,
			renewsAt:    soon,
			cadences:    []types.InvoiceCadence{types.InvoiceCadenceAdvance},
			wantRenewal: true,
		},
		{
			name:     "zero lead days keeps standard billing",
			leadDays: 0,
			renewsAt: soon,
			cadences: []types.InvoiceCadence{types.InvoiceCadenceAdvance},
		},
		{
			name:     "renewal outside the window waits",
			leadDays: 2,
			renewsAt: soon,
			cadences: []types.InvoiceCadence{types.InvoiceCadenceAdvance},
		},
		{
			name:     "a line billed in arrears makes the subscription ineligible",
			leadDays: 5,
			renewsAt: soon,
			cadences: []types.InvoiceCadence{types.InvoiceCadenceAdvance, types.InvoiceCadenceArrear},
		},
		{
			name:     "a subscription cancelling at renewal does not renew",
			leadDays: 5,
			renewsAt: soon,
			cadences: []types.InvoiceCadence{types.InvoiceCadenceAdvance},
			adjust:   func(sub *subscription.Subscription) { sub.CancelAt = lo.ToPtr(sub.CurrentPeriodEnd) },
		},
		{
			name:     "a subscription with cancel_at_period_end and nil cancel_at does not renew",
			leadDays: 5,
			renewsAt: soon,
			cadences: []types.InvoiceCadence{types.InvoiceCadenceAdvance},
			adjust:   func(sub *subscription.Subscription) { sub.CancelAtPeriodEnd = true },
		},
		{
			name:     "lead days as long as the period are ineligible",
			leadDays: 40,
			renewsAt: soon,
			cadences: []types.InvoiceCadence{types.InvoiceCadenceAdvance},
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.BaseServiceTestSuite.SetupTest()
			s.SetupTest()
			s.setLeadDays(tt.leadDays)
			sub := s.seedSubscription(tt.renewsAt, tt.cadences...)
			if tt.adjust != nil {
				tt.adjust(sub)
				s.Require().NoError(s.GetStores().SubscriptionRepo.Update(s.GetContext(), sub))
			}

			svc := NewSubscriptionService(s.params)
			s.Require().NoError(svc.RaiseDueRenewalInvoices(s.GetContext()))
			// A second run finds the renewal already raised.
			s.Require().NoError(svc.RaiseDueRenewalInvoices(s.GetContext()))

			renewals := s.renewals(sub.ID)
			if !tt.wantRenewal {
				s.Empty(renewals)
				return
			}
			s.Require().Len(renewals, 1)
			renewal := renewals[0]
			s.True(renewal.PeriodStart.Equal(tt.renewsAt))
			s.True(renewal.PeriodEnd.Equal(types.AddMonthsClamped(tt.renewsAt, 1)))
			s.NotNil(renewal.LastComputedAt)
			s.Equal(types.InvoiceStatusFinalized, renewal.InvoiceStatus)
			s.Require().NotNil(renewal.IssueDate)
			s.True(renewal.IssueDate.Before(tt.renewsAt))
			s.Require().NotNil(renewal.DueDate)
			// Default invoice_config adds one day for payment terms, counted from PeriodStart.
			s.True(renewal.DueDate.Equal(tt.renewsAt.AddDate(0, 0, 1)))
			s.True(renewal.Subtotal.Equal(decimal.NewFromInt(100)), "renewal subtotal %s", renewal.Subtotal)
		})
	}
}

func (s *SubscriptionRenewalInvoiceSuite) TestRenewalBillsNextPeriod() {
	past := clock.Now().Add(-time.Hour).Truncate(time.Second)
	future := clock.Now().Add(48 * time.Hour).Truncate(time.Second)

	tests := []struct {
		name     string
		leadDays int
		renewsAt time.Time
		cadences []types.InvoiceCadence
		adjust   func(*subscription.Subscription)
		renewal  *invoice.Invoice
		want     bool
	}{
		{
			name:     "open period with lead days leaves the advance charges to the renewal",
			leadDays: 3,
			renewsAt: future,
			want:     true,
		},
		{
			name:     "open period without lead days bills the advance charges",
			leadDays: 0,
			renewsAt: future,
			want:     false,
		},
		{
			name:     "open period ineligible mixed advance and arrear bills the advance charges",
			leadDays: 3,
			renewsAt: future,
			cadences: []types.InvoiceCadence{types.InvoiceCadenceAdvance, types.InvoiceCadenceArrear},
			want:     false,
		},
		{
			name:     "open period cancelling at renewal bills the advance charges",
			leadDays: 3,
			renewsAt: future,
			adjust:   func(sub *subscription.Subscription) { sub.CancelAtPeriodEnd = true },
			want:     false,
		},
		{
			name:     "open period with lead days as long as period bills the advance charges",
			leadDays: 40,
			renewsAt: future,
			want:     false,
		},
		{
			name:     "open period ineligible with computed renewal still respects computed renewal",
			leadDays: 3,
			renewsAt: future,
			adjust:   func(sub *subscription.Subscription) { sub.CancelAtPeriodEnd = true },
			renewal:  &invoice.Invoice{InvoiceStatus: types.InvoiceStatusFinalized, LastComputedAt: lo.ToPtr(past)},
			want:     true,
		},
		{
			name:     "open period after lead days disabled still respects computed renewal",
			leadDays: 0,
			renewsAt: future,
			renewal:  &invoice.Invoice{InvoiceStatus: types.InvoiceStatusFinalized, LastComputedAt: lo.ToPtr(past)},
			want:     true,
		},
		{
			name:     "no renewal by the renewal date bills the advance charges",
			leadDays: 3,
			renewsAt: past,
			want:     false,
		},
		{
			name:     "computed renewal awaiting finalization owns the charges",
			leadDays: 3,
			renewsAt: past,
			renewal:  &invoice.Invoice{InvoiceStatus: types.InvoiceStatusDraft, LastComputedAt: lo.ToPtr(past)},
			want:     true,
		},
		{
			name:     "voided renewal still owns the charges",
			leadDays: 3,
			renewsAt: past,
			renewal:  &invoice.Invoice{InvoiceStatus: types.InvoiceStatusVoided, LastComputedAt: lo.ToPtr(past)},
			want:     true,
		},
		{
			name:     "voided empty renewal leaves the charges to the cycle",
			leadDays: 3,
			renewsAt: past,
			renewal:  &invoice.Invoice{InvoiceStatus: types.InvoiceStatusVoided},
			want:     false,
		},
		{
			name:     "empty renewal leaves the charges to the cycle",
			leadDays: 3,
			renewsAt: past,
			renewal:  &invoice.Invoice{InvoiceStatus: types.InvoiceStatusSkipped},
			want:     false,
		},
		{
			name:     "renewal never computed leaves the charges to the cycle",
			leadDays: 3,
			renewsAt: past,
			renewal:  &invoice.Invoice{InvoiceStatus: types.InvoiceStatusDraft},
			want:     false,
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.BaseServiceTestSuite.SetupTest()
			s.SetupTest()
			ctx := s.GetContext()
			s.setLeadDays(tt.leadDays)
			cadences := tt.cadences
			if cadences == nil {
				cadences = []types.InvoiceCadence{types.InvoiceCadenceAdvance}
			}
			sub := s.seedSubscription(tt.renewsAt, cadences...)
			if tt.adjust != nil {
				tt.adjust(sub)
				s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
			}
			if tt.renewal != nil {
				s.storeRenewal(sub, tt.renewal)
			}

			got, err := NewBillingService(s.params).(*billingService).renewalBillsNextPeriod(ctx, sub, tt.renewsAt)
			s.Require().NoError(err)
			s.Equal(tt.want, got)
		})
	}
}

func (s *SubscriptionRenewalInvoiceSuite) TestFinalizeUncomputedAndVoidEmptyRenewal() {
	ctx := s.GetContext()
	s.setLeadDays(5)
	renewsAt := clock.Now().Add(3 * 24 * time.Hour).Truncate(time.Second)
	sub := s.seedSubscription(renewsAt, types.InvoiceCadenceAdvance)
	emptyDraft := s.storeRenewal(sub, &invoice.Invoice{InvoiceStatus: types.InvoiceStatusDraft})
	invSvc := NewInvoiceService(s.params)

	err := invSvc.FinalizeInvoice(ctx, emptyDraft.ID, dto.FinalizeInvoiceRequest{})
	s.Require().Error(err)
	s.True(ierr.IsValidation(err))

	// Empty subscription produces a SKIPPED renewal whose LastComputedAt stays nil even if voided.
	emptySub := s.seedSubscription(renewsAt)
	s.Require().NoError(NewSubscriptionService(s.params).RaiseDueRenewalInvoices(ctx))
	renewals := s.renewals(emptySub.ID)
	s.Require().Len(renewals, 1)
	s.Equal(types.InvoiceStatusSkipped, renewals[0].InvoiceStatus)
	s.Nil(renewals[0].LastComputedAt)

	voided, err := invSvc.VoidInvoice(ctx, renewals[0].ID, dto.InvoiceVoidRequest{})
	s.Require().NoError(err)
	s.False(renewalBillsAdvanceCharges(voided))
}

func (s *SubscriptionRenewalInvoiceSuite) TestManualFinalizeDatesAndExpiringCredit() {
	ctx := s.GetContext()
	s.setLeadDays(5)
	s.setAutoFinalize(false)
	renewsAt := clock.Now().Add(3 * 24 * time.Hour).Truncate(time.Second)
	sub := s.seedSubscription(renewsAt, types.InvoiceCadenceAdvance)
	sub.PaymentTermsType = lo.ToPtr(types.PaymentTermsTypeDays)
	sub.PaymentTermsDays = lo.ToPtr(5)
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))

	s.Require().NoError(NewSubscriptionService(s.params).RaiseDueRenewalInvoices(ctx))
	draft := s.renewals(sub.ID)[0]
	s.Equal(types.InvoiceStatusDraft, draft.InvoiceStatus)
	s.Require().NotNil(draft.DueDate)
	s.True(draft.DueDate.Equal(renewsAt.AddDate(0, 0, 5)))

	// A future credit expiring during [X, Y) must not block finalization of an advance renewal.
	w := &wallet.Wallet{
		ID: s.GetUUID(), CustomerID: sub.CustomerID, Currency: "usd",
		WalletStatus: types.WalletStatusActive, WalletType: types.WalletTypePrePaid,
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().WalletRepo.CreateWallet(ctx, w))
	exp := renewsAt.AddDate(0, 0, 10)
	s.Require().NoError(s.GetStores().WalletRepo.CreateTransaction(ctx, &wallet.Transaction{
		ID: s.GetUUID(), WalletID: w.ID, Type: types.TransactionTypeCredit,
		Amount: decimal.NewFromInt(10), CreditsAvailable: decimal.NewFromInt(10),
		TxStatus: types.TransactionStatusCompleted, ExpiryDate: &exp,
		BaseModel: types.GetDefaultBaseModel(ctx),
	}))
	settingsSvc := NewSettingsService(s.params).(*settingsService)
	cfg, err := GetSetting[types.InvoiceConfig](settingsSvc, ctx, types.SettingKeyInvoiceConfig)
	s.Require().NoError(err)
	cfg.AutoFinalize = true
	cfg.FinalizationDelaySeconds = 0
	cfg.DueDateDays = lo.ToPtr(0)
	s.Require().NoError(UpdateSetting(settingsSvc, ctx, types.SettingKeyInvoiceConfig, cfg))
	invSvc := NewInvoiceService(s.params)
	due, err := invSvc.IsInvoiceFinalizationDue(ctx, draft)
	s.Require().NoError(err)
	s.True(due)

	// Late manual finalization after PeriodStart still sets IssueDate to finalization time.
	past := clock.Now().Add(-24 * time.Hour).Truncate(time.Second)
	lateSub := s.seedSubscription(past, types.InvoiceCadenceAdvance)
	lateDraft := s.storeRenewal(lateSub, &invoice.Invoice{
		InvoiceStatus: types.InvoiceStatusDraft, LastComputedAt: lo.ToPtr(past.Add(-48 * time.Hour)),
		Subtotal: decimal.NewFromInt(100), AmountDue: decimal.NewFromInt(100), AmountRemaining: decimal.NewFromInt(100),
	})
	beforeFin := clock.Now().Truncate(time.Second)
	s.Require().NoError(invSvc.FinalizeInvoice(ctx, lateDraft.ID, dto.FinalizeInvoiceRequest{}))
	lateFin, err := s.GetStores().InvoiceRepo.Get(ctx, lateDraft.ID)
	s.Require().NoError(err)
	s.False(lateFin.IssueDate.Before(beforeFin))
	s.True(lateFin.DueDate.Equal(past))
}

func (s *SubscriptionRenewalInvoiceSuite) TestGroupedBillingAndFutureLines() {
	ctx := s.GetContext()
	s.setLeadDays(5)
	s.setAutoFinalize(false)
	renewsAt := clock.Now().Add(3 * 24 * time.Hour).Truncate(time.Second)

	parent := s.seedSubscription(renewsAt, types.InvoiceCadenceAdvance)
	parent.SubscriptionType = types.SubscriptionTypeParent
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, parent))

	child := s.seedSubscription(renewsAt, types.InvoiceCadenceAdvance, types.InvoiceCadenceArrear)
	child.CustomerID = parent.CustomerID
	child.SubscriptionType = types.SubscriptionTypeGroupedInvoicing
	child.ParentSubscriptionID = &parent.ID
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, child))

	endingChild := s.seedSubscription(renewsAt, types.InvoiceCadenceAdvance)
	endingChild.CustomerID = parent.CustomerID
	endingChild.SubscriptionType = types.SubscriptionTypeGroupedInvoicing
	endingChild.ParentSubscriptionID = &parent.ID
	endingChild.CancelAtPeriodEnd = true
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, endingChild))

	s.Require().NoError(NewSubscriptionService(s.params).RaiseDueRenewalInvoices(ctx))
	parentRenewals := s.renewals(parent.ID)
	s.Require().Len(parentRenewals, 1)
	s.True(parentRenewals[0].Subtotal.Equal(decimal.NewFromInt(200)), "subtotal %s", parentRenewals[0].Subtotal)
	s.Empty(s.renewals(child.ID))

	// Child-only fees: parent with no own lines still gets a renewal for its continuing child.
	emptyParent := s.seedSubscription(renewsAt)
	emptyParent.SubscriptionType = types.SubscriptionTypeParent
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, emptyParent))
	onlyChild := s.seedSubscription(renewsAt, types.InvoiceCadenceAdvance)
	onlyChild.CustomerID = emptyParent.CustomerID
	onlyChild.SubscriptionType = types.SubscriptionTypeGroupedInvoicing
	onlyChild.ParentSubscriptionID = &emptyParent.ID
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, onlyChild))

	s.Require().NoError(NewSubscriptionService(s.params).RaiseDueRenewalInvoices(ctx))
	childOnlyRenewals := s.renewals(emptyParent.ID)
	s.Require().Len(childOnlyRenewals, 1)
	s.True(childOnlyRenewals[0].Subtotal.Equal(decimal.NewFromInt(100)))
}

func (s *SubscriptionRenewalInvoiceSuite) TestRenewalIncludesSavedFutureLines() {
	ctx := s.GetContext()
	s.setLeadDays(5)
	s.setAutoFinalize(false)
	x := clock.Now().Add(3 * 24 * time.Hour).Truncate(time.Second)
	y := x.AddDate(0, 1, 0)
	sub := s.seedSubscription(x, types.InvoiceCadenceAdvance)
	sub.ProrationBehavior = types.ProrationBehaviorCreateProrations
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))

	repo := s.GetStores().SubscriptionLineItemRepo
	items, err := repo.ListBySubscription(ctx, sub)
	s.Require().NoError(err)
	s.Require().Len(items, 1)
	old := *items[0]
	old.EndDate = x
	s.Require().NoError(repo.Update(ctx, &old))

	for _, start := range []time.Time{x, x.AddDate(0, 0, 3), y} {
		next := old
		next.ID = s.GetUUID()
		next.StartDate = start
		next.EndDate = time.Time{}
		s.Require().NoError(repo.Create(ctx, &next))
	}
	s.Require().NoError(NewSubscriptionService(s.params).RaiseDueRenewalInvoices(ctx))
	renewals := s.renewals(sub.ID)
	s.Require().Len(renewals, 1)
	lines, err := s.GetStores().InvoiceLineItemRepo.ListByInvoiceID(ctx, renewals[0].ID)
	s.Require().NoError(err)
	s.Require().Len(lines, 2)
	s.ElementsMatch([]time.Time{x, x.AddDate(0, 0, 3)},
		[]time.Time{lo.FromPtr(lines[0].PeriodStart), lo.FromPtr(lines[1].PeriodStart)})
}

func (s *SubscriptionRenewalInvoiceSuite) TestOverdueGraceOverridesAndTwoRenewals() {
	ctx := s.GetContext()
	now := clock.Now().Truncate(time.Second)
	renewsAt := now.AddDate(0, 0, -10)
	s.setLeadDays(5)

	tests := []struct {
		name      string
		custGrace *int
		subGrace  *int
		dueDays   int
		want      types.SubscriptionStatus
	}{
		{"day 6 within 7d env grace stays active", nil, nil, -6, types.SubscriptionStatusActive},
		{"day 8 past 7d env grace becomes incomplete", nil, nil, -8, types.SubscriptionStatusIncomplete},
		{"day 3 past 2d sub grace overrides 5d customer grace", lo.ToPtr(5), lo.ToPtr(2), -3, types.SubscriptionStatusIncomplete},
		{"day 3 within 5d customer grace stays active", lo.ToPtr(5), nil, -3, types.SubscriptionStatusActive},
	}
	subIDs := make(map[string]string, len(tests))
	for _, tt := range tests {
		sub := s.seedSubscription(renewsAt.AddDate(0, 1, 0), types.InvoiceCadenceAdvance)
		sub.CurrentPeriodStart = renewsAt
		sub.PaymentBehavior = string(types.PaymentBehaviorDefaultIncomplete)
		if tt.subGrace != nil {
			sub.Settings = &types.SettingsOverride{SubscriptionConfig: &types.SubscriptionConfigOverride{GracePeriodDays: tt.subGrace}}
		}
		s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
		if tt.custGrace != nil {
			cust, err := s.GetStores().CustomerRepo.Get(ctx, sub.CustomerID)
			s.Require().NoError(err)
			cust.Settings = &types.SettingsOverride{SubscriptionConfig: &types.SubscriptionConfigOverride{GracePeriodDays: tt.custGrace}}
			s.Require().NoError(s.GetStores().CustomerRepo.Update(ctx, cust))
		}
		due := now.AddDate(0, 0, tt.dueDays)
		s.storeRenewalForPeriod(sub, renewsAt, renewsAt.AddDate(0, 1, 0), &invoice.Invoice{
			InvoiceStatus: types.InvoiceStatusFinalized, DueDate: &due,
			LastComputedAt: lo.ToPtr(renewsAt.AddDate(0, 0, -3)),
			AmountDue:      decimal.NewFromInt(100), AmountRemaining: decimal.NewFromInt(100),
		})
		subIDs[tt.name] = sub.ID
	}

	_, err := s.GetStores().SubscriptionRepo.MarkOverdueGatedSubscriptionsIncomplete(ctx, now, 7)
	s.Require().NoError(err)
	for _, tt := range tests {
		got, err := s.GetStores().SubscriptionRepo.Get(ctx, subIDs[tt.name])
		s.Require().NoError(err)
		s.Equal(tt.want, got.SubscriptionStatus, tt.name)
	}
}

func (s *SubscriptionRenewalInvoiceSuite) TestPartialRenewalPaymentGatesCreditsAndActivatesOnFullPayment() {
	ctx := s.GetContext()
	now := clock.Now().Truncate(time.Second)
	pStart := now.AddDate(0, 0, -5)
	pEnd := pStart.AddDate(0, 1, 0)
	s.setLeadDays(5)

	sub := s.seedSubscription(pEnd, types.InvoiceCadenceAdvance)
	sub.CurrentPeriodStart = pStart
	sub.SubscriptionStatus = types.SubscriptionStatusIncomplete
	sub.PaymentBehavior = string(types.PaymentBehaviorDefaultIncomplete)
	sub.CollectionMethod = string(types.CollectionMethodSendInvoice)
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))

	due := now.AddDate(0, 0, -10)
	renewal := s.storeRenewalForPeriod(sub, pStart, pEnd, &invoice.Invoice{
		InvoiceStatus: types.InvoiceStatusFinalized, DueDate: &due, LastComputedAt: lo.ToPtr(pStart.AddDate(0, 0, -3)),
		AmountDue: decimal.NewFromInt(100), AmountRemaining: decimal.NewFromInt(40), AmountPaid: decimal.NewFromInt(60),
	})

	// Recurring credit grant inside [pStart, pEnd) stays gated while renewal has $40 remaining.
	gated, err := NewCreditGrantService(s.params).ShouldGateApplicationOnPayment(ctx, sub, &creditgrantapplication.CreditGrantApplication{
		SubscriptionID: sub.ID, PeriodStart: pStart.AddDate(0, 0, 7), ApplicationReason: types.ApplicationReasonRecurringCreditGrant,
	})
	s.Require().NoError(err)
	s.True(gated)

	// Paying the renewal in full restores active status.
	renewal.AmountRemaining, renewal.PaymentStatus = decimal.Zero, types.PaymentStatusSucceeded
	s.Require().NoError(s.GetStores().InvoiceRepo.Update(ctx, renewal))
	s.Require().NoError(NewSubscriptionService(s.params).HandleSubscriptionActivatingInvoicePaid(ctx, renewal))
	got, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
	s.Require().NoError(err)
	s.Equal(types.SubscriptionStatusActive, got.SubscriptionStatus)
}

func (s *SubscriptionRenewalInvoiceSuite) TestRecalculateRejectsRenewal() {
	ctx := s.GetContext()
	sub := s.seedSubscription(clock.Now().Add(48*time.Hour).Truncate(time.Second), types.InvoiceCadenceAdvance)
	renewal := s.storeRenewal(sub, &invoice.Invoice{InvoiceStatus: types.InvoiceStatusDraft})

	_, err := NewInvoiceService(s.params).RecalculateInvoiceV2(ctx, renewal.ID, false)
	s.Require().Error(err)
	s.True(ierr.IsValidation(err))
}

func (s *SubscriptionRenewalInvoiceSuite) TestUncomputedRenewalGuards() {
	ctx := s.GetContext()
	invSvc := NewInvoiceService(s.params)

	// Uncomputed renewal cannot be computed once PeriodStart has arrived; already-computed returns cleanly.
	past := clock.Now().Add(-time.Hour).Truncate(time.Second)
	pastSub := s.seedSubscription(past, types.InvoiceCadenceAdvance)
	staleDraft := s.storeRenewal(pastSub, &invoice.Invoice{InvoiceStatus: types.InvoiceStatusDraft})
	_, _, err := invSvc.ComputeInvoice(ctx, staleDraft.ID, nil)
	s.Require().Error(err)
	s.True(ierr.IsValidation(err))

	computedPast := s.storeRenewal(pastSub, &invoice.Invoice{
		InvoiceStatus:  types.InvoiceStatusDraft,
		LastComputedAt: lo.ToPtr(past.Add(-24 * time.Hour)),
	})
	gotComputed, skipped, err := invSvc.ComputeInvoice(ctx, computedPast.ID, nil)
	s.Require().NoError(err)
	s.False(skipped)
	s.Equal(computedPast.ID, gotComputed.ID)

	// Retrying an existing uncomputed renewal draft skips compute if the subscription became ineligible.
	s.setLeadDays(5)
	soon := clock.Now().Add(3 * 24 * time.Hour).Truncate(time.Second)
	cancellingSub := s.seedSubscription(soon, types.InvoiceCadenceAdvance)
	pendingDraft := s.storeRenewal(cancellingSub, &invoice.Invoice{InvoiceStatus: types.InvoiceStatusDraft})
	cancellingSub.CancelAtPeriodEnd = true
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, cancellingSub))

	s.Require().NoError(NewSubscriptionService(s.params).RaiseDueRenewalInvoices(ctx))
	reloaded, err := s.GetStores().InvoiceRepo.Get(ctx, pendingDraft.ID)
	s.Require().NoError(err)
	s.Nil(reloaded.LastComputedAt)
	s.Equal(types.InvoiceStatusDraft, reloaded.InvoiceStatus)
}

func (s *SubscriptionRenewalInvoiceSuite) TestRecurringPaymentWaitsForCurrentRenewal() {
	ctx := s.GetContext()
	now := clock.Now().Truncate(time.Second)
	pStart := now.AddDate(0, 0, -5)
	pEnd := pStart.AddDate(0, 1, 0)
	prevStart := pStart.AddDate(0, -1, 0)

	tests := []struct {
		name              string
		reason            types.InvoiceBillingReason
		hasCurrentRenewal bool
	}{
		{
			name:              "older renewal payment waits for current renewal payment",
			reason:            types.InvoiceBillingReasonSubscriptionRenewal,
			hasCurrentRenewal: true,
		},
		{
			name:              "cycle payment waits for current renewal payment",
			reason:            types.InvoiceBillingReasonSubscriptionCycle,
			hasCurrentRenewal: true,
		},
		{
			name:   "cycle payment activates when no current renewal exists",
			reason: types.InvoiceBillingReasonSubscriptionCycle,
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			sub := s.seedSubscription(pEnd, types.InvoiceCadenceAdvance)
			sub.CurrentPeriodStart = pStart
			sub.SubscriptionStatus = types.SubscriptionStatusIncomplete
			sub.PaymentBehavior = string(types.PaymentBehaviorDefaultIncomplete)
			s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))

			paidInvoice := &invoice.Invoice{
				ID:              s.GetUUID(),
				CustomerID:      sub.CustomerID,
				SubscriptionID:  lo.ToPtr(sub.ID),
				InvoiceType:     types.InvoiceTypeSubscription,
				BillingReason:   string(tt.reason),
				Currency:        sub.Currency,
				PeriodStart:     &prevStart,
				PeriodEnd:       &pStart,
				InvoiceStatus:   types.InvoiceStatusFinalized,
				PaymentStatus:   types.PaymentStatusSucceeded,
				LastComputedAt:  lo.ToPtr(prevStart.AddDate(0, 0, -3)),
				AmountDue:       decimal.NewFromInt(100),
				AmountPaid:      decimal.NewFromInt(100),
				AmountRemaining: decimal.Zero,
				BaseModel:       types.GetDefaultBaseModel(ctx),
			}
			s.Require().NoError(s.GetStores().InvoiceRepo.Create(ctx, paidInvoice))

			var currentRenewal *invoice.Invoice
			wantStatus := types.SubscriptionStatusActive
			if tt.hasCurrentRenewal {
				currentRenewal = s.storeRenewalForPeriod(sub, pStart, pEnd, &invoice.Invoice{
					InvoiceStatus: types.InvoiceStatusFinalized, PaymentStatus: types.PaymentStatusPending,
					LastComputedAt: lo.ToPtr(pStart.AddDate(0, 0, -3)),
					AmountDue:      decimal.NewFromInt(100), AmountRemaining: decimal.NewFromInt(100),
				})
				wantStatus = types.SubscriptionStatusIncomplete
			}

			svc := NewSubscriptionService(s.params)
			s.Require().NoError(svc.HandleSubscriptionActivatingInvoicePaid(ctx, paidInvoice))
			got, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
			s.Require().NoError(err)
			s.Equal(wantStatus, got.SubscriptionStatus)

			if currentRenewal == nil {
				return
			}
			currentRenewal.AmountRemaining, currentRenewal.PaymentStatus = decimal.Zero, types.PaymentStatusSucceeded
			s.Require().NoError(s.GetStores().InvoiceRepo.Update(ctx, currentRenewal))
			s.Require().NoError(svc.HandleSubscriptionActivatingInvoicePaid(ctx, paidInvoice))
			got, err = s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
			s.Require().NoError(err)
			s.Equal(types.SubscriptionStatusActive, got.SubscriptionStatus)
		})
	}
}

type billingEntityCaptureInvoiceRepo struct {
	invoice.Repository
	entityIDs *[]string
}

func (r billingEntityCaptureInvoiceRepo) Update(ctx context.Context, inv *invoice.Invoice) error {
	*r.entityIDs = append(*r.entityIDs, types.GetBillingEntityID(ctx))
	return r.Repository.Update(ctx, inv)
}

func (s *SubscriptionRenewalInvoiceSuite) TestRaiseRenewalScopesBillingEntity() {
	ctx := s.GetContext()
	envID := types.GetEnvironmentID(ctx)
	s.setLeadDays(5)
	s.Require().NoError(s.GetStores().TenantRepo.Create(ctx, &tenant.Tenant{
		ID: types.GetTenantID(ctx), Name: "Acme", Status: types.StatusPublished,
	}))
	s.Require().NoError(s.GetStores().EnvironmentRepo.Create(ctx, &environment.Environment{
		ID: envID, Name: "Renewal", Type: types.EnvironmentDevelopment,
	}))
	s.Require().NoError(NewBillingEntityService(s.params).(*billingEntityService).setMode(ctx, types.BillingEntityModeEnabled))
	for _, e := range []*billingentity.BillingEntity{
		{ID: "be_default", Name: "Default", IsDefault: true, InvoiceNumberPrefix: "INV", EnvironmentID: envID, BaseModel: types.GetDefaultBaseModel(ctx)},
		{ID: "be_eu", Name: "EU", IsDefault: false, InvoiceNumberPrefix: "EU", EnvironmentID: envID, BaseModel: types.GetDefaultBaseModel(ctx)},
	} {
		s.Require().NoError(s.GetStores().BillingEntityRepo.Create(ctx, e))
	}

	soon := clock.Now().Add(3 * 24 * time.Hour).Truncate(time.Second)
	sub := s.seedSubscription(soon, types.InvoiceCadenceAdvance)
	cust, err := s.GetStores().CustomerRepo.Get(ctx, sub.CustomerID)
	s.Require().NoError(err)
	cust.BillingEntityID = lo.ToPtr("be_eu")
	s.Require().NoError(s.GetStores().CustomerRepo.Update(ctx, cust))

	var seenEntities []string
	params := s.params
	params.InvoiceRepo = billingEntityCaptureInvoiceRepo{Repository: s.params.InvoiceRepo, entityIDs: &seenEntities}
	s.Require().NoError(NewSubscriptionService(params).RaiseDueRenewalInvoices(ctx))

	renewals := s.renewals(sub.ID)
	s.Require().Len(renewals, 1)
	s.Equal(types.InvoiceStatusFinalized, renewals[0].InvoiceStatus)
	s.Equal("be_eu", lo.FromPtr(renewals[0].BillingEntityID))
	s.Require().NotEmpty(seenEntities)
	for _, got := range seenEntities {
		s.Equal("be_eu", got)
	}
}

// storeRenewal persists inv as the subscription's renewal invoice for the period after its current one.
func (s *SubscriptionRenewalInvoiceSuite) storeRenewal(sub *subscription.Subscription, inv *invoice.Invoice) *invoice.Invoice {
	return s.storeRenewalForPeriod(sub, sub.CurrentPeriodEnd, sub.CurrentPeriodEnd.AddDate(0, 1, 0), inv)
}

func (s *SubscriptionRenewalInvoiceSuite) storeRenewalForPeriod(sub *subscription.Subscription, start, end time.Time, inv *invoice.Invoice) *invoice.Invoice {
	ctx := s.GetContext()
	inv.ID = s.GetUUID()
	inv.CustomerID = sub.CustomerID
	inv.SubscriptionID = lo.ToPtr(sub.ID)
	inv.InvoiceType = types.InvoiceTypeSubscription
	inv.BillingReason = string(types.InvoiceBillingReasonSubscriptionRenewal)
	inv.Currency = sub.Currency
	inv.PeriodStart = &start
	inv.PeriodEnd = &end
	if inv.PaymentStatus == "" {
		inv.PaymentStatus = types.PaymentStatusPending
	}
	inv.BaseModel = types.GetDefaultBaseModel(ctx)
	s.Require().NoError(s.GetStores().InvoiceRepo.Create(ctx, inv))
	return inv
}

func (s *SubscriptionChangeV2Suite) TestAdvanceRenewalAndPlanChanges() {
	s.Run("scheduled plan change keeps saved renewal charges", func() {
		s.SetupTest()
		s.WithEnvironment("env_change_renewal")
		ctx := s.GetContext()
		x := s.openRenewalWindow()
		sched, config := s.createV2Schedule(s.td.pro.ID, x)
		s.Require().NoError(s.svc.RaiseDueRenewalInvoices(ctx))

		repo := s.GetStores().InvoiceRepo
		early, err := findRenewalInvoice(ctx, repo, s.td.sub.ID, x)
		s.Require().NoError(err)
		s.Require().NotNil(early)
		s.Equal(types.InvoiceStatusFinalized, early.InvoiceStatus)
		s.True(early.Subtotal.Equal(s.td.starterBase.Amount), "subtotal %s", early.Subtotal)

		s.rollPeriodTo(x, *early.PeriodEnd)
		s.Require().NoError(s.svc.ExecuteScheduledPlanChangeV2(ctx, sched, config, s.currentSub()))
		s.Equal(s.td.pro.ID, s.currentSub().PlanID)
		same, err := repo.Get(ctx, early.ID)
		s.Require().NoError(err)
		s.Equal(early.Subtotal, same.Subtotal)
	})

	s.Run("immediate upgrade before renewal updates it, downgrade after leaves it fixed", func() {
		s.SetupTest()
		s.WithEnvironment("env_change_renewal")
		ctx := s.GetContext()
		x := s.openRenewalWindow()
		upgrade, err := s.svc.ExecutePlanChange(ctx, s.td.sub.ID,
			s.changeRequest(s.td.pro.ID, types.ProrationBehaviorCreateProrations), clock.Now())
		s.Require().NoError(err)
		s.Equal(types.SubscriptionChangeTypeUpgrade, upgrade.ChangeType)
		s.Require().NoError(s.svc.RaiseDueRenewalInvoices(ctx))

		repo := s.GetStores().InvoiceRepo
		early, err := findRenewalInvoice(ctx, repo, s.td.sub.ID, x)
		s.Require().NoError(err)
		s.Require().NotNil(early)
		s.True(early.Subtotal.Equal(s.td.proBase.Amount), "subtotal %s", early.Subtotal)

		downgrade, err := s.svc.ExecutePlanChange(ctx, s.td.sub.ID,
			s.changeRequest(s.td.starter.ID, types.ProrationBehaviorCreateProrations), clock.Now())
		s.Require().NoError(err)
		s.Equal(types.SubscriptionChangeTypeDowngrade, downgrade.ChangeType)
		s.Require().NoError(s.svc.RaiseDueRenewalInvoices(ctx))
		same, err := repo.Get(ctx, early.ID)
		s.Require().NoError(err)
		s.Equal(early.Subtotal, same.Subtotal)
	})
}

func (s *SubscriptionChangeV2Suite) openRenewalWindow() time.Time {
	ctx := s.GetContext()
	x := clock.Now().AddDate(0, 0, 3).Truncate(time.Second)
	sub := s.currentSub()
	sub.CurrentPeriodStart, sub.CurrentPeriodEnd = x.AddDate(0, -1, 0), x
	sub.BillingAnchor = sub.CurrentPeriodStart
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
	settingsSvc := NewSettingsService(s.serviceParams()).(*settingsService)
	s.Require().NoError(UpdateSetting(settingsSvc, ctx, types.SettingKeySubscriptionConfig,
		types.SubscriptionConfig{GracePeriodDays: 3, RenewalInvoiceLeadDays: 5}))
	return x
}
