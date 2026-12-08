package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// markupAmountScale is the number of decimal places a price amount is stored with.
const markupAmountScale = 15

// markupOverride returns the override that raises every amount of p by percent.
func markupOverride(p *dto.PriceResponse, percent decimal.Decimal) dto.OverrideLineItemRequest {
	factor := decimal.NewFromInt(1).Add(percent.Div(decimal.NewFromInt(100)))
	override := dto.OverrideLineItemRequest{PriceID: p.ID}
	customUnit := p.PriceUnitType == types.PRICE_UNIT_TYPE_CUSTOM

	if p.BillingModel == types.BILLING_MODEL_TIERED {
		if customUnit {
			override.PriceUnitTiers = markupTiers(p.PriceUnitTiers, factor)
			return override
		}

		override.Tiers = markupTiers(p.Tiers, factor)
		return override
	}

	if customUnit {
		if p.PriceUnitAmount != nil {
			override.PriceUnitAmount = lo.ToPtr(markupAmount(*p.PriceUnitAmount, factor))
		}
		return override
	}

	override.Amount = lo.ToPtr(markupAmount(p.Amount, factor))
	return override
}

func markupAmount(amount, factor decimal.Decimal) decimal.Decimal {
	return amount.Mul(factor).Round(markupAmountScale)
}

func markupTiers(tiers []price.PriceTier, factor decimal.Decimal) []dto.CreatePriceTier {
	scaled := make([]dto.CreatePriceTier, len(tiers))
	for i, tier := range tiers {
		scaled[i] = dto.CreatePriceTier{
			UpTo:              tier.UpTo,
			UnitAmount:        markupAmount(tier.UnitAmount, factor),
			TransformQuantity: tier.TransformQuantity,
		}
		if tier.FlatAmount != nil {
			scaled[i].FlatAmount = lo.ToPtr(markupAmount(*tier.FlatAmount, factor))
		}
	}
	return scaled
}

// buildMarkupPriceRequest builds the subscription's marked-up copy of the plan price p.
func buildMarkupPriceRequest(p *dto.PriceResponse, percent decimal.Decimal, subID string) (*dto.CreatePriceRequest, error) {
	req, err := buildOverridePriceRequest(p, markupOverride(p, percent), subID)
	if err != nil {
		return nil, err
	}

	req.MarkupSourcePriceID = p.ID
	req.GroupID = p.GroupID
	req.StartDate = p.StartDate
	if p.MinQuantity != nil {
		req.MinQuantity = lo.ToPtr(p.MinQuantity.IntPart())
	}
	return req, nil
}

// applyMarkup moves every usage line item that still bills a price in priceMap to a marked-up price of the subscription.
func (s *subscriptionService) applyMarkup(
	ctx context.Context,
	sub *subscription.Subscription,
	lineItems []*subscription.SubscriptionLineItem,
	priceMap map[string]*dto.PriceResponse,
) error {
	priceService := NewPriceService(s.ServiceParams)
	for _, item := range lineItems {
		source, onSource := priceMap[item.PriceID]
		if !onSource || item.PriceType != types.PRICE_TYPE_USAGE {
			continue
		}

		req, err := buildMarkupPriceRequest(source, *sub.MarkupPercent, sub.ID)
		if err != nil {
			return err
		}

		created, err := priceService.CreatePrice(ctx, *req)
		if err != nil {
			return err
		}

		item.PriceID = created.ID
	}
	return nil
}
