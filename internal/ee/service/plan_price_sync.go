package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/domain/plan"
	"github.com/flexprice/flexprice/internal/domain/planpricesync"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

func (s *planService) createPlanSyncLines(
	ctx context.Context,
	p *plan.Plan,
	pairs []planpricesync.PlanLineItemCreationDelta,
	pricesByID map[string]*price.Price,
	subsByID map[string]*subscription.Subscription,
) (int, error) {
	commitments := newCommitmentService(s.ServiceParams)
	var guarded []*subscription.SubscriptionLineItem
	created := 0
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := commitments.lockSettingForRead(txCtx); err != nil {
			return err
		}
		commitmentsOn, err := commitments.isEnabled(txCtx)
		if err != nil {
			return err
		}

		var bulk []*subscription.SubscriptionLineItem
		for _, pair := range pairs {
			sub := subsByID[pair.SubscriptionID]
			price := pricesByID[pair.PriceID]
			if sub == nil || price == nil {
				return ierr.NewError("price or subscription not found to create plan line item").
					WithHint("Price or subscription not found to create plan line item").
					WithReportableDetails(map[string]any{
						"price_id":        pair.PriceID,
						"subscription_id": pair.SubscriptionID,
					}).
					Mark(ierr.ErrDatabase)
			}

			line := createPlanLineItem(txCtx, sub, price, p)
			if commitmentsOn && price.Type == types.PRICE_TYPE_USAGE {
				guarded = append(guarded, line)
				continue
			}
			bulk = append(bulk, line)
		}

		if len(bulk) == 0 {
			return nil
		}
		if err := s.SubscriptionLineItemRepo.CreateBulk(txCtx, bulk); err != nil {
			s.Logger.Error(txCtx, "failed to bulk create plan line items", "plan_id", p.ID, "count", len(bulk), "error", err)
			return err
		}
		created = len(bulk)
		return nil
	})
	if err != nil {
		return 0, err
	}

	// Keep the subscription lock and validation in each guarded line's own transaction.
	for _, line := range guarded {
		sub := subsByID[line.SubscriptionID]
		price := pricesByID[line.PriceID]
		inserted, err := createPriceSyncLine(ctx, s.ServiceParams, sub, price, line)
		if err != nil {
			return 0, err
		}
		if inserted {
			created++
		}
	}
	return created, nil
}
