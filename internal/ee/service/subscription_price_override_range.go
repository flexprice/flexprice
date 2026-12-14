package service

import (
	"context"
	"slices"

	"github.com/flexprice/flexprice/internal/api/dto"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

func initialSubscriptionOverrides(req dto.CreateSubscriptionRequest) []dto.OverrideLineItemRequest {
	if len(req.Phases) == 0 || len(req.Phases[0].OverrideLineItems) == 0 {
		return req.OverrideLineItems
	}
	if len(req.OverrideLineItems) == 0 {
		return req.Phases[0].OverrideLineItems
	}

	// Existing clients can send the same override in both places. Preserve top-level precedence.
	topLevelPriceIDs := make(map[string]struct{}, len(req.OverrideLineItems))
	for _, override := range req.OverrideLineItems {
		topLevelPriceIDs[override.PriceID] = struct{}{}
	}
	overrides := slices.Clone(req.OverrideLineItems)
	for _, override := range req.Phases[0].OverrideLineItems {
		if _, exists := topLevelPriceIDs[override.PriceID]; !exists {
			overrides = append(overrides, override)
		}
	}
	return overrides
}

func validateLaterPhaseChargeOverrides(bounds *types.PriceOverrideRange, subscriptionID string, phases []dto.SubscriptionPhaseCreateRequest, pricesByID map[string]*dto.PriceResponse) error {
	if bounds == nil || len(phases) < 2 {
		return nil
	}
	for _, phase := range phases[1:] {
		for _, override := range phase.OverrideLineItems {
			original := pricesByID[override.PriceID]
			if original == nil {
				continue // The phase's existing validation reports missing plan prices.
			}
			overridePrice, err := buildOverridePriceRequest(original, override, subscriptionID)
			if err != nil {
				return err
			}
			if err := validatePriceOverrideRange(bounds, original, override, overridePrice); err != nil {
				return err
			}
		}
	}
	return nil
}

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

func validatePriceOverrideRange(bounds *types.PriceOverrideRange, original *dto.PriceResponse, override dto.OverrideLineItemRequest, overridePrice *dto.CreatePriceRequest) error {
	if bounds == nil {
		return nil
	}
	if overridePrice.BillingModel == original.BillingModel &&
		override.Amount == nil && override.PriceUnitAmount == nil &&
		len(override.Tiers) == 0 && len(override.PriceUnitTiers) == 0 {
		return nil
	}

	amount, tiers := overridePrice.Amount, overridePrice.Tiers
	if overridePrice.PriceUnitConfig != nil {
		amount, tiers = overridePrice.PriceUnitConfig.Amount, overridePrice.PriceUnitConfig.PriceUnitTiers
	}
	if err := validateChargeOverrideAmount(bounds, override.PriceID, "amount", amount); err != nil {
		return err
	}
	for _, tier := range tiers {
		if err := validateChargeOverrideAmount(bounds, override.PriceID, "unit_amount", &tier.UnitAmount); err != nil {
			return err
		}
		// A zero flat amount is equivalent to omitting the optional tier fee.
		if tier.FlatAmount != nil && !tier.FlatAmount.IsZero() {
			if err := validateChargeOverrideAmount(bounds, override.PriceID, "flat_amount", tier.FlatAmount); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateChargeOverrideAmount(bounds *types.PriceOverrideRange, priceID, field string, amount *decimal.Decimal) error {
	if amount == nil || (!amount.LessThan(*bounds.MinAmount) && !amount.GreaterThan(*bounds.MaxAmount)) {
		return nil
	}
	return ierr.NewError("amount is outside the price override range").
		WithHintf("Enter a charge override between %s and %s, inclusive", bounds.MinAmount, bounds.MaxAmount).
		WithReportableDetails(map[string]interface{}{
			"price_id":   priceID,
			"field":      field,
			"amount":     amount.String(),
			"min_amount": bounds.MinAmount.String(),
			"max_amount": bounds.MaxAmount.String(),
		}).
		Mark(ierr.ErrValidation)
}
