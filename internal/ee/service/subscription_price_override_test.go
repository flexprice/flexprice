package service

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/addon"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreateSubscriptionWithPriceOverrides(t *testing.T) {
	// This test demonstrates the price override functionality
	// Note: This is a unit test template - actual implementation would need proper test setup

	t.Run("should create subscription with price overrides", func(t *testing.T) {
		// Arrange - Mock setup would go here
		// Sample override request
		overrideAmount := decimal.NewFromFloat(15.99)
		overrideQuantity := decimal.NewFromInt(2)

		req := dto.CreateSubscriptionRequest{
			CustomerID:         "test_customer_123",
			PlanID:             "test_plan_456",
			Currency:           "USD",
			StartDate:          lo.ToPtr(time.Now()),
			BillingCadence:     types.BILLING_CADENCE_RECURRING,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BillingCycle:       types.BillingCycleAnniversary,
			SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
				OverrideLineItems: []dto.OverrideLineItemRequest{
					{
						PriceID:  "test_price_789",
						Amount:   &overrideAmount,
						Quantity: &overrideQuantity,
					},
				},
			},
		}

		// Validate the override request structure
		assert.NotEmpty(t, req.OverrideLineItems)
		assert.Equal(t, "test_price_789", req.OverrideLineItems[0].PriceID)
		assert.Equal(t, overrideAmount, *req.OverrideLineItems[0].Amount)
		assert.Equal(t, overrideQuantity, *req.OverrideLineItems[0].Quantity)

		// Create a mock priceMap with the test price ID for validation
		priceMap := map[string]*dto.PriceResponse{
			"test_price_789": {
				Price: &price.Price{
					ID:            "test_price_789",
					Type:          types.PRICE_TYPE_FIXED,
					BillingModel:  types.BILLING_MODEL_FLAT_FEE,
					PriceUnitType: types.PRICE_UNIT_TYPE_FIAT,
				},
			},
		}

		// Validate override line item validation
		err := req.OverrideLineItems[0].Validate(priceMap, nil, "test_plan_456")
		require.NoError(t, err)

		// Test validation logic
		err = req.Validate()
		require.NoError(t, err)
	})

	t.Run("should reject invalid override line items", func(t *testing.T) {
		// Test empty price ID
		override := dto.OverrideLineItemRequest{
			PriceID: "",
			Amount:  &decimal.Decimal{},
		}
		err := override.Validate(nil, nil, "")
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "price_id is required")

		// Test negative amount
		negativeAmount := decimal.NewFromFloat(-10.00)
		override = dto.OverrideLineItemRequest{
			PriceID: "test_price",
			Amount:  &negativeAmount,
		}
		err = override.Validate(nil, nil, "")
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "amount must be non-negative")

		// Test no override fields provided
		override = dto.OverrideLineItemRequest{
			PriceID: "test_price",
		}
		err = override.Validate(nil, nil, "")
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "at least one override field")
	})

	t.Run("should allow override quantity below min_quantity (floor is a default, not a gate)", func(t *testing.T) {
		qty := decimal.NewFromInt(2)
		priceMap := map[string]*dto.PriceResponse{
			"test_price_min_qty": {
				Price: &price.Price{
					ID:            "test_price_min_qty",
					Type:          types.PRICE_TYPE_FIXED,
					BillingModel:  types.BILLING_MODEL_FLAT_FEE,
					PriceUnitType: types.PRICE_UNIT_TYPE_FIAT,
					MinQuantity:   lo.ToPtr(decimal.NewFromInt(5)),
				},
			},
		}
		override := dto.OverrideLineItemRequest{
			PriceID:  "test_price_min_qty",
			Quantity: &qty,
		}
		err := override.Validate(priceMap, nil, "test_plan_456")
		assert.NoError(t, err, "explicit override qty=2 below min_quantity=5 should be allowed; min_quantity is only a default")
	})

	t.Run("should allow zero override quantity (resolves to min_quantity at service layer)", func(t *testing.T) {
		qty := decimal.Zero
		priceMap := map[string]*dto.PriceResponse{
			"test_price_no_floor": {
				Price: &price.Price{
					ID:            "test_price_no_floor",
					Type:          types.PRICE_TYPE_FIXED,
					BillingModel:  types.BILLING_MODEL_FLAT_FEE,
					PriceUnitType: types.PRICE_UNIT_TYPE_FIAT,
				},
			},
		}
		override := dto.OverrideLineItemRequest{
			PriceID:  "test_price_no_floor",
			Quantity: &qty,
		}
		err := override.Validate(priceMap, nil, "test_plan_456")
		assert.NoError(t, err)
	})

	t.Run("should reject duplicate price IDs in overrides", func(t *testing.T) {
		amount1 := decimal.NewFromFloat(10.00)
		amount2 := decimal.NewFromFloat(20.00)

		req := dto.CreateSubscriptionRequest{
			CustomerID:         "test_customer",
			PlanID:             "test_plan",
			Currency:           "USD",
			StartDate:          lo.ToPtr(time.Now()),
			BillingCadence:     types.BILLING_CADENCE_RECURRING,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BillingCycle:       types.BillingCycleAnniversary,
			SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
				OverrideLineItems: []dto.OverrideLineItemRequest{
					{
						PriceID: "duplicate_price",
						Amount:  &amount1,
					},
					{
						PriceID: "duplicate_price", // Duplicate!
						Amount:  &amount2,
					},
				},
			},
		}

		err := req.Validate()
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "duplicate price_id in override line items")
	})
}

func TestPriceScopeFiltering(t *testing.T) {
	t.Run("should filter by price scope", func(t *testing.T) {
		// Test that PriceFilter correctly handles scope filtering
		filter := types.NewPriceFilter()

		// Test plan scope filtering
		filter = filter.WithEntityType(types.PRICE_ENTITY_TYPE_PLAN)
		assert.Equal(t, types.PRICE_ENTITY_TYPE_PLAN, *filter.EntityType)

		// Test subscription scope filtering
		filter = filter.WithEntityType(types.PRICE_ENTITY_TYPE_SUBSCRIPTION)
		assert.Equal(t, types.PRICE_ENTITY_TYPE_SUBSCRIPTION, *filter.EntityType)

		// Test subscription ID filtering
		subscriptionID := "test_subscription_123"
		filter = filter.WithSubscriptionID(subscriptionID)
		assert.Equal(t, subscriptionID, *filter.SubscriptionID)

		// Test parent price ID filtering
		parentPriceID := "test_parent_price_456"
		filter = filter.WithParentPriceID(parentPriceID)
		assert.Equal(t, parentPriceID, *filter.ParentPriceID)

		// Test validation
		err := filter.Validate()
		assert.NoError(t, err)
	})
}

func (s *SubscriptionServiceSuite) setPriceOverrideRange(ctx context.Context, cfg *types.PriceOverrideRangeConfig) {
	settingsSvc := NewSettingsService(s.service.(*subscriptionService).ServiceParams).(*settingsService)
	s.Require().NoError(UpdateSetting(settingsSvc, ctx, types.SettingKeySubscriptionConfig, types.SubscriptionConfig{
		GracePeriodDays:    3,
		PriceOverrideRange: cfg,
	}))
}

func (s *SubscriptionServiceSuite) TestCreateSubscription_PriceOverrideRange() {
	minAmt := decimal.NewFromInt(10)
	maxAmt := decimal.NewFromInt(100)
	fullRange := &types.PriceOverrideRangeConfig{Enabled: true, MinAmount: &minAmt, MaxAmount: &maxAmt}

	cases := []struct {
		name     string
		rangeCfg *types.PriceOverrideRangeConfig
		override func(priceID string) dto.OverrideLineItemRequest
		wantErr  bool
	}{
		{
			name:     "disabled_allows_any_amount",
			rangeCfg: &types.PriceOverrideRangeConfig{Enabled: false, MinAmount: &minAmt, MaxAmount: &maxAmt},
			override: func(id string) dto.OverrideLineItemRequest {
				return dto.OverrideLineItemRequest{PriceID: id, Amount: lo.ToPtr(decimal.NewFromInt(1))}
			},
		},
		{
			name:     "enabled_exact_min_allowed",
			rangeCfg: fullRange,
			override: func(id string) dto.OverrideLineItemRequest {
				return dto.OverrideLineItemRequest{PriceID: id, Amount: lo.ToPtr(decimal.NewFromInt(10))}
			},
		},
		{
			name:     "enabled_inside_range_allowed",
			rangeCfg: fullRange,
			override: func(id string) dto.OverrideLineItemRequest {
				return dto.OverrideLineItemRequest{PriceID: id, Amount: lo.ToPtr(decimal.NewFromInt(50))}
			},
		},
		{
			name:     "enabled_exact_max_allowed",
			rangeCfg: fullRange,
			override: func(id string) dto.OverrideLineItemRequest {
				return dto.OverrideLineItemRequest{PriceID: id, Amount: lo.ToPtr(decimal.NewFromInt(100))}
			},
		},
		{
			name:     "enabled_below_min_rejected",
			rangeCfg: fullRange,
			override: func(id string) dto.OverrideLineItemRequest {
				return dto.OverrideLineItemRequest{PriceID: id, Amount: lo.ToPtr(decimal.RequireFromString("9.99"))}
			},
			wantErr: true,
		},
		{
			name:     "enabled_above_max_rejected",
			rangeCfg: fullRange,
			override: func(id string) dto.OverrideLineItemRequest {
				return dto.OverrideLineItemRequest{PriceID: id, Amount: lo.ToPtr(decimal.RequireFromString("100.01"))}
			},
			wantErr: true,
		},
		{
			name:     "quantity_only_override_not_blocked_by_range",
			rangeCfg: &types.PriceOverrideRangeConfig{Enabled: true, MinAmount: lo.ToPtr(decimal.NewFromInt(500)), MaxAmount: lo.ToPtr(decimal.NewFromInt(1000))},
			override: func(id string) dto.OverrideLineItemRequest {
				return dto.OverrideLineItemRequest{PriceID: id, Quantity: lo.ToPtr(decimal.NewFromInt(3))}
			},
		},
		{
			name:     "tiered_unit_amount_in_range_allowed",
			rangeCfg: fullRange,
			override: func(id string) dto.OverrideLineItemRequest {
				return dto.OverrideLineItemRequest{
					PriceID:      id,
					BillingModel: types.BILLING_MODEL_TIERED,
					TierMode:     types.BILLING_TIER_SLAB,
					Tiers: []dto.CreatePriceTier{
						{UpTo: lo.ToPtr(uint64(10)), UnitAmount: decimal.NewFromInt(20)},
						{UpTo: nil, UnitAmount: decimal.NewFromInt(15)},
					},
				}
			},
		},
		{
			name:     "tiered_unit_amount_out_of_range_rejected",
			rangeCfg: fullRange,
			override: func(id string) dto.OverrideLineItemRequest {
				return dto.OverrideLineItemRequest{
					PriceID:      id,
					BillingModel: types.BILLING_MODEL_TIERED,
					TierMode:     types.BILLING_TIER_SLAB,
					Tiers: []dto.CreatePriceTier{
						{UpTo: lo.ToPtr(uint64(10)), UnitAmount: decimal.NewFromInt(20)},
						{UpTo: nil, UnitAmount: decimal.NewFromInt(5)},
					},
				}
			},
			wantErr: true,
		},
		{
			name:     "tiered_flat_amount_out_of_range_rejected",
			rangeCfg: fullRange,
			override: func(id string) dto.OverrideLineItemRequest {
				return dto.OverrideLineItemRequest{
					PriceID:      id,
					BillingModel: types.BILLING_MODEL_TIERED,
					TierMode:     types.BILLING_TIER_SLAB,
					Tiers: []dto.CreatePriceTier{
						{UpTo: nil, UnitAmount: decimal.NewFromInt(20), FlatAmount: lo.ToPtr(decimal.NewFromInt(150))},
					},
				}
			},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		s.Run(tc.name, func() {
			ctx := s.GetContext()
			s.setPriceOverrideRange(ctx, tc.rangeCfg)

			req := dto.CreateSubscriptionRequest{
				CustomerID:         s.testData.customer.ID,
				PlanID:             s.testData.plan.ID,
				Currency:           "usd",
				StartDate:          &s.testData.now,
				BillingCadence:     types.BILLING_CADENCE_RECURRING,
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
				BillingCycle:       types.BillingCycleAnniversary,
				SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
					OverrideLineItems: []dto.OverrideLineItemRequest{tc.override(s.testData.prices.fixedMonthly.ID)},
				},
			}

			_, err := s.service.CreateSubscription(ctx, req)
			if tc.wantErr {
				s.Require().Error(err)
				s.True(ierr.IsValidation(err))
				return
			}
			s.Require().NoError(err)
		})
	}
}

func (s *SubscriptionServiceSuite) TestUpdateSubscriptionLineItem_PriceOverrideRange() {
	ctx := s.GetContext()

	created, err := s.service.CreateSubscription(ctx, dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             s.testData.plan.ID,
		Currency:           "usd",
		StartDate:          &s.testData.now,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
	})
	s.Require().NoError(err)

	var fixedItem *subscription.SubscriptionLineItem
	for _, it := range created.LineItems {
		if it.PriceID == s.testData.prices.fixedMonthly.ID {
			fixedItem = it
			break
		}
	}
	s.Require().NotNil(fixedItem)

	s.setPriceOverrideRange(ctx, &types.PriceOverrideRangeConfig{
		Enabled:   true,
		MinAmount: lo.ToPtr(decimal.NewFromInt(10)),
		MaxAmount: lo.ToPtr(decimal.NewFromInt(100)),
	})

	_, err = s.service.UpdateSubscriptionLineItem(ctx, fixedItem.ID, dto.UpdateSubscriptionLineItemRequest{
		Amount: lo.ToPtr(decimal.NewFromInt(5)),
	})
	s.Require().Error(err)
	s.True(ierr.IsValidation(err))

	_, err = s.service.UpdateSubscriptionLineItem(ctx, fixedItem.ID, dto.UpdateSubscriptionLineItemRequest{
		Amount: lo.ToPtr(decimal.NewFromInt(50)),
	})
	s.Require().NoError(err)
}

func (s *SubscriptionServiceSuite) TestAddonChange_PriceOverrideRange() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)

	addonID := "addon_override_range_test"
	priceID := "price_addon_override_range_test"
	s.Require().NoError(subService.AddonRepo.Create(ctx, &addon.Addon{
		ID:        addonID,
		LookupKey: addonID,
		Name:      "Range Test Addon",
		BaseModel: types.GetDefaultBaseModel(ctx),
	}))
	s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, &price.Price{
		ID:                 priceID,
		Amount:             decimal.NewFromInt(20),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_ADDON,
		EntityID:           addonID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}))

	s.setPriceOverrideRange(ctx, &types.PriceOverrideRangeConfig{
		Enabled:   true,
		MinAmount: lo.ToPtr(decimal.NewFromInt(10)),
		MaxAmount: lo.ToPtr(decimal.NewFromInt(100)),
	})

	addonSvc := NewAddonChangeService(subService.ServiceParams)
	buildReq := func(amount int64) AddonChangeRequest {
		return AddonChangeRequest{
			Subscription: s.testData.subscription,
			Adds: []AddonAdd{{
				Request: &dto.AddAddonToSubscriptionRequest{
					AddonID:   addonID,
					StartDate: &s.testData.now,
					OverrideLineItems: []dto.OverrideLineItemRequest{{
						PriceID: priceID,
						Amount:  lo.ToPtr(decimal.NewFromInt(amount)),
					}},
				},
			}},
		}
	}

	_, _, err := addonSvc.Preview(ctx, buildReq(5))
	s.Require().Error(err)
	s.True(ierr.IsValidation(err))

	_, _, err = addonSvc.Execute(ctx, buildReq(150))
	s.Require().Error(err)
	s.True(ierr.IsValidation(err))

	_, _, err = addonSvc.Preview(ctx, buildReq(50))
	s.Require().NoError(err)

	_, _, err = addonSvc.Execute(ctx, buildReq(50))
	s.Require().NoError(err)
}

func (s *SubscriptionServiceSuite) TestPriceOverrideRange_EnvironmentIsolation() {
	envACtx := s.GetContext()
	envBCtx := types.SetEnvironmentID(envACtx, "env_other")

	s.setPriceOverrideRange(envACtx, &types.PriceOverrideRangeConfig{
		Enabled:   true,
		MinAmount: lo.ToPtr(decimal.NewFromInt(50)),
		MaxAmount: lo.ToPtr(decimal.NewFromInt(100)),
	})

	rangeA, err := loadPriceOverrideRange(envACtx, s.service.(*subscriptionService).ServiceParams)
	s.Require().NoError(err)
	s.Require().Error(rangeA.ValidateAmount(decimal.NewFromInt(5)))

	rangeB, err := loadPriceOverrideRange(envBCtx, s.service.(*subscriptionService).ServiceParams)
	s.Require().NoError(err)
	s.Require().NoError(rangeB.ValidateAmount(decimal.NewFromInt(5)))
}

func (s *SubscriptionModificationServiceSuite) TestLineItemModification_PriceOverrideRange() {
	ctx := s.GetContext()
	settingsSvc := NewSettingsService(s.service.(*subscriptionModificationService).serviceParams).(*settingsService)
	s.Require().NoError(UpdateSetting(settingsSvc, ctx, types.SettingKeySubscriptionConfig, types.SubscriptionConfig{
		GracePeriodDays: 3,
		PriceOverrideRange: &types.PriceOverrideRangeConfig{
			Enabled:   true,
			MinAmount: lo.ToPtr(decimal.NewFromInt(10)),
			MaxAmount: lo.ToPtr(decimal.NewFromInt(100)),
		},
	}))

	periodStart := s.GetNow()
	effectiveDate := periodStart.AddDate(0, 0, 15)
	cust := s.createCustomer("lic-range")
	sub := s.createActiveSub(cust.ID)
	oldPrice := s.createRepricableFixedPrice(decimal.NewFromInt(20))
	li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, oldPrice.ID)

	outOfRangeReq := s.lineItemChangeRequest(li.ID, nil, lo.ToPtr(decimal.NewFromInt(200)), effectiveDate)
	_, err := s.service.Preview(ctx, sub.ID, outOfRangeReq)
	s.Require().Error(err)
	s.True(ierr.IsValidation(err))

	_, err = s.service.Execute(ctx, sub.ID, outOfRangeReq)
	s.Require().Error(err)
	s.True(ierr.IsValidation(err))

	inRangeReq := s.lineItemChangeRequest(li.ID, nil, lo.ToPtr(decimal.NewFromInt(50)), effectiveDate)
	_, err = s.service.Preview(ctx, sub.ID, inRangeReq)
	s.Require().NoError(err)

	_, err = s.service.Execute(ctx, sub.ID, inRangeReq)
	s.Require().NoError(err)
}

func (s *SubscriptionModificationServiceSuite) TestApplyModifySubscriptionParams_IgnoresTightenedPriceOverrideRange() {
	ctx := s.GetContext()
	settingsSvc := NewSettingsService(s.service.(*subscriptionModificationService).serviceParams).(*settingsService)

	periodStart := s.GetNow()
	effectiveDate := periodStart.AddDate(0, 0, 15)
	cust := s.createCustomer("lic-paid-range")
	sub := s.createActiveSub(cust.ID)
	oldPrice := s.createRepricableFixedPrice(decimal.NewFromInt(20))
	li := s.createFixedLineItemWithPrice(sub.ID, cust.ID, decimal.NewFromInt(1), types.InvoiceCadenceAdvance, oldPrice.ID)

	// Tighten range after checkout was quoted for amount=50.
	s.Require().NoError(UpdateSetting(settingsSvc, ctx, types.SettingKeySubscriptionConfig, types.SubscriptionConfig{
		GracePeriodDays: 3,
		PriceOverrideRange: &types.PriceOverrideRangeConfig{
			Enabled:   true,
			MinAmount: lo.ToPtr(decimal.NewFromInt(60)),
			MaxAmount: lo.ToPtr(decimal.NewFromInt(100)),
		},
	}))

	err := s.service.(*subscriptionModificationService).applyModifySubscriptionParams(ctx, &types.ModifySubscriptionParams{
		SubscriptionID: sub.ID,
		LineItemModifications: []types.ModifySubscriptionLineItem{{
			LineItemID:    li.ID,
			Amount:        lo.ToPtr(decimal.NewFromInt(50)),
			EffectiveDate: &effectiveDate,
		}},
	})
	s.Require().NoError(err)
}
