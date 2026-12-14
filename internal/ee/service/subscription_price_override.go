package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/types"
)

func loadPriceOverrideRange(ctx context.Context, sp ServiceParams) (*types.PriceOverrideRangeConfig, error) {
	settingsSvc := NewSettingsService(sp).(*settingsService)
	subConfig, err := GetSetting[types.SubscriptionConfig](settingsSvc, ctx, types.SettingKeySubscriptionConfig)
	if err != nil {
		return nil, err
	}
	return subConfig.PriceOverrideRange, nil
}

func validateOverrideAmountRange(rangeCfg *types.PriceOverrideRangeConfig, override dto.OverrideLineItemRequest) error {
	if !rangeCfg.IsActive() {
		return nil
	}
	if override.Amount != nil {
		if err := rangeCfg.ValidateAmount(*override.Amount); err != nil {
			return err
		}
	}
	if override.PriceUnitAmount != nil {
		if err := rangeCfg.ValidateAmount(*override.PriceUnitAmount); err != nil {
			return err
		}
	}
	if err := validateTierOverrideAmountRange(rangeCfg, override.Tiers); err != nil {
		return err
	}
	return validateTierOverrideAmountRange(rangeCfg, override.PriceUnitTiers)
}

func validateTierOverrideAmountRange(rangeCfg *types.PriceOverrideRangeConfig, tiers []dto.CreatePriceTier) error {
	for _, tier := range tiers {
		if err := rangeCfg.ValidateAmount(tier.UnitAmount); err != nil {
			return err
		}
		if tier.FlatAmount != nil {
			if err := rangeCfg.ValidateAmount(*tier.FlatAmount); err != nil {
				return err
			}
		}
	}
	return nil
}
