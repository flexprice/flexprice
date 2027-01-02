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
	factor := markupFactor(percent)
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

func markupFactor(percent decimal.Decimal) decimal.Decimal {
	return decimal.NewFromInt(1).Add(percent.Div(decimal.NewFromInt(100)))
}

func markupAmount(amount, factor decimal.Decimal) decimal.Decimal {
	return amount.Mul(factor).Round(markupAmountScale)
}

func markupPriceTiers(tiers price.JSONBTiers, factor decimal.Decimal) price.JSONBTiers {
	if len(tiers) == 0 {
		return tiers
	}

	scaled := make(price.JSONBTiers, len(tiers))
	for i, t := range tiers {
		scaled[i] = t
		scaled[i].UnitAmount = markupAmount(t.UnitAmount, factor)
		if t.FlatAmount != nil {
			scaled[i].FlatAmount = lo.ToPtr(markupAmount(*t.FlatAmount, factor))
		}
	}
	return scaled
}

func markupTiers(tiers []price.PriceTier, factor decimal.Decimal) []dto.CreatePriceTier {
	scaled := make([]dto.CreatePriceTier, len(tiers))
	for i, tier := range markupPriceTiers(tiers, factor) {
		scaled[i] = dto.CreatePriceTier{
			UpTo:              tier.UpTo,
			UnitAmount:        tier.UnitAmount,
			FlatAmount:        tier.FlatAmount,
			TransformQuantity: tier.TransformQuantity,
		}
	}
	return scaled
}

func markupPlanPrices(prices []*dto.PriceResponse, markupPercent *decimal.Decimal) []*dto.PriceResponse {
	if markupPercent == nil {
		return prices
	}

	factor := markupFactor(*markupPercent)
	out := make([]*dto.PriceResponse, len(prices))
	for i, p := range prices {
		if p.Type != types.PRICE_TYPE_USAGE {
			out[i] = p
			continue
		}

		markedUp := *p.Price
		markedUp.Amount = markupAmount(markedUp.Amount, factor)
		markedUp.DisplayAmount = markedUp.GetDisplayAmount()
		markedUp.Tiers = markupPriceTiers(markedUp.Tiers, factor)
		markedUp.PriceUnitTiers = markupPriceTiers(markedUp.PriceUnitTiers, factor)
		if markedUp.PriceUnitAmount != nil {
			markedUp.PriceUnitAmount = lo.ToPtr(markupAmount(*markedUp.PriceUnitAmount, factor))
			symbol := ""
			if p.PricingUnit != nil && p.PricingUnit.PriceUnit != nil {
				symbol = p.PricingUnit.Symbol
			}
			markedUp.DisplayPriceUnitAmount = markedUp.GetDisplayPriceUnitAmount(symbol)
		}

		resp := *p
		resp.Price = &markedUp
		out[i] = &resp
	}
	return out
}

// buildMarkupPriceRequest builds the subscription's marked-up copy of the plan price p.
func buildMarkupPriceRequest(p *dto.PriceResponse, percent decimal.Decimal, subID string) (*dto.CreatePriceRequest, error) {
	req, err := buildOverridePriceRequest(p, markupOverride(p, percent), subID)
	if err != nil {
		return nil, err
	}

	req.OverriddenPriceID = p.ID
	req.OverrideSource = types.PriceOverrideSourceMarkup
	req.GroupID = p.GroupID
	req.StartDate = p.StartDate
	return req, nil
}

// createMarkupPrice creates the subscription's marked-up copy of source and returns its ID.
func createMarkupPrice(ctx context.Context, params ServiceParams, source *dto.PriceResponse, percent decimal.Decimal, subID string) (string, error) {
	req, err := buildMarkupPriceRequest(source, percent, subID)
	if err != nil {
		return "", err
	}

	created, err := NewPriceService(params).CreatePrice(ctx, *req)
	if err != nil {
		return "", err
	}

	return created.ID, nil
}

// applyMarkup moves every usage line item that still bills a price in pricesByID to a marked-up price of the subscription.
func (s *subscriptionService) applyMarkup(
	ctx context.Context,
	sub *subscription.Subscription,
	lineItems []*subscription.SubscriptionLineItem,
	pricesByID map[string]*dto.PriceResponse,
) error {
	for _, item := range lineItems {
		source, onSource := pricesByID[item.PriceID]
		if !onSource || item.PriceType != types.PRICE_TYPE_USAGE {
			continue
		}

		markedUpID, err := createMarkupPrice(ctx, s.ServiceParams, source, *sub.MarkupPercent, sub.ID)
		if err != nil {
			return err
		}

		item.PriceID = markedUpID
	}
	return nil
}
