package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/api/dto"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

func getPriceOverrideRange(ctx context.Context, sp ServiceParams) (*types.PriceOverrideRange, error) {
	config, err := GetSetting[types.SubscriptionConfig](&settingsService{ServiceParams: sp}, ctx, types.SettingKeySubscriptionConfig)
	if err != nil {
		return nil, err
	}
	bounds := config.PriceOverrideRange
	if bounds == nil || !bounds.Enabled {
		return nil, nil
	}
	return bounds, bounds.Validate()
}

// Later phases use the same override flow, but run after the opening invoice commits.
func validatePhasePriceOverrideRanges(
	ctx context.Context,
	sp ServiceParams,
	phases []dto.SubscriptionPhaseCreateRequest,
	pricesByID map[string]*dto.PriceResponse,
) error {
	var overrides []dto.OverrideLineItemRequest
	for _, phase := range phases {
		overrides = append(overrides, phase.OverrideLineItems...)
	}
	if len(overrides) == 0 {
		return nil
	}
	bounds, err := getPriceOverrideRange(ctx, sp)
	if err != nil || bounds == nil {
		return err
	}
	for _, override := range overrides {
		// Phase line items are built later. Validate request fields and the plan price now.
		if err := override.Validate(pricesByID, nil, ""); err != nil {
			return err
		}
		if err := validatePriceOverrideRange(bounds, override); err != nil {
			return err
		}
	}
	return nil
}

func validatePriceOverrideRange(bounds *types.PriceOverrideRange, override dto.OverrideLineItemRequest) error {
	if bounds == nil {
		return nil
	}

	tiers := override.Tiers
	if len(override.PriceUnitTiers) > 0 {
		tiers = override.PriceUnitTiers
	}
	if len(tiers) == 0 {
		amount := override.Amount
		if override.PriceUnitAmount != nil {
			amount = override.PriceUnitAmount
		}
		return validatePriceOverrideAmount(bounds, override.PriceID, "amount", amount)
	}
	for _, tier := range tiers {
		if err := validatePriceOverrideAmount(bounds, override.PriceID, "unit_amount", &tier.UnitAmount); err != nil {
			return err
		}
		// A zero flat amount is equivalent to omitting the optional tier fee.
		if tier.FlatAmount != nil && !tier.FlatAmount.IsZero() {
			if err := validatePriceOverrideAmount(bounds, override.PriceID, "flat_amount", tier.FlatAmount); err != nil {
				return err
			}
		}
	}
	return nil
}

func validatePriceOverrideAmount(bounds *types.PriceOverrideRange, priceID, field string, amount *decimal.Decimal) error {
	if amount == nil || (!amount.LessThan(*bounds.MinAmount) && !amount.GreaterThan(*bounds.MaxAmount)) {
		return nil
	}
	return ierr.NewError("amount is outside the price override range").
		WithHintf("The price override range is %s to %s, inclusive", bounds.MinAmount, bounds.MaxAmount).
		WithReportableDetails(map[string]interface{}{
			"price_id":   priceID,
			"field":      field,
			"amount":     amount.String(),
			"min_amount": bounds.MinAmount.String(),
			"max_amount": bounds.MaxAmount.String(),
		}).
		Mark(ierr.ErrValidation)
}
