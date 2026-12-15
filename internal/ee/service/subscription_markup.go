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

// markUpRatelessOverride gives an override of a usage price that sets no rate the marked-up rates of p, so a
// line overridden only for its bucket size, quantity, tier mode or transform still bills the markup. An
// override that sets a rate is a hand-typed rate and is kept as given.
func markUpRatelessOverride(override dto.OverrideLineItemRequest, p *dto.PriceResponse, percent decimal.Decimal) dto.OverrideLineItemRequest {
	if p.Type != types.PRICE_TYPE_USAGE {
		return override
	}

	setsRate := override.Amount != nil || override.PriceUnitAmount != nil || len(override.Tiers) > 0 || len(override.PriceUnitTiers) > 0
	changesModel := override.BillingModel != "" && override.BillingModel != p.BillingModel
	if setsRate || changesModel {
		return override
	}

	markedUp := markupOverride(p, percent)
	override.Amount = markedUp.Amount
	override.Tiers = markedUp.Tiers
	override.PriceUnitAmount = markedUp.PriceUnitAmount
	override.PriceUnitTiers = markedUp.PriceUnitTiers
	return override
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
