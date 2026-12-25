package service

import (
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
)

func TestCreateSubscriptionWithPriceOverrides(t *testing.T) {
	// This test demonstrates the price override functionality
	// Note: This is a unit test template - actual implementation would need proper test setup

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
