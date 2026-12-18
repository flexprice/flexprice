package service

import (
	"context"
	"slices"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// Shared locks let signups proceed together. Publication must see a concurrent
// first enrollment before it can backdate a fee or introduce incompatible terms.
func planPricingLock(ctx context.Context, planID string) postgres.LockRequest {
	return postgres.LockRequest{Key: "plan_pricing:" + types.GetTenantID(ctx) + ":" + types.GetEnvironmentID(ctx) + ":" + planID}
}

func (s *priceService) lockPlanPricing(ctx context.Context, planID string) (bool, error) {
	if err := s.DB.LockWithWait(ctx, planPricingLock(ctx, planID)); err != nil {
		return false, err
	}
	f := types.NewDefaultQueryFilter()
	f.Limit = lo.ToPtr(1)
	f.Sort = lo.ToPtr("id")
	f.Status = lo.ToPtr(types.StatusPublished)
	// Drafts must still activate, and historical invoice references must survive cancellation.
	subs, err := s.SubRepo.List(ctx, &types.SubscriptionFilter{
		QueryFilter:        f,
		PlanID:             planID,
		PricingMode:        types.SubscriptionPricingLatest,
		SubscriptionStatus: types.AllSubscriptionStatuses(),
	})
	return len(subs) > 0, err
}

func (s *subscriptionService) resolveLatestLines(ctx context.Context, sub *subscription.Subscription) (*subscription.Subscription, error) {
	items, err := s.SubscriptionLineItemRepo.ListBySubscription(ctx, sub)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, ierr.NewError("no eligible plan prices").
			WithHint("Add a matching plan price before choosing latest pricing.").
			Mark(ierr.ErrValidation)
	}
	return subscription.NewSubscriptionBuilder(sub).WithLineItems(items).Build(), nil
}

// Before the service starts, a publication can replace even the first price.
// A prepaid invoice would then refer to a rate outside the service interval.
func validateLatestOpening(start time.Time, lines []*subscription.SubscriptionLineItem) error {
	if !start.After(clock.Now()) {
		return nil
	}
	for _, line := range lines {
		if line.InvoiceCadence == types.InvoiceCadenceAdvance && line.IsActive(start) {
			return ierr.NewError("cannot prepay a future start with latest pricing").
				WithHint("Activate a draft when service starts, or use manual pricing to invoice in advance today.").
				Mark(ierr.ErrValidation)
		}
	}
	return nil
}

func validateCatalogInstant(t *time.Time) error {
	if t != nil && t.Before(clock.Now()) {
		return ierr.NewError("cannot backdate a live plan rate").WithHint("Omit the effective date to publish now or schedule a future price.").Mark(ierr.ErrValidation)
	}
	return nil
}

// preparePlanPublication locks distinct plans in the same order for single and bulk writes.
func (s *priceService) preparePlanPublication(ctx context.Context, items []dto.CreatePriceRequest, prices []*price.Price) error {
	plans := map[string]bool{}
	for _, item := range items {
		if item.EntityType == types.PRICE_ENTITY_TYPE_PLAN {
			plans[item.EntityID] = false
		}
	}
	ids := lo.Keys(plans)
	slices.Sort(ids)
	for _, id := range ids {
		latest, err := s.lockPlanPricing(ctx, id)
		if err != nil {
			return err
		}
		plans[id] = latest
	}
	for i := range items {
		item := &items[i]
		if item.EntityType != types.PRICE_ENTITY_TYPE_PLAN || !plans[item.EntityID] {
			continue
		}
		if err := subscription.ValidateLatestPlanPrice(prices[i]); err != nil {
			return err
		}
		// Replacement starts are set by UpdatePrice at the exact end of the old price.
		if item.ParentPriceID == "" {
			if err := validateCatalogInstant(item.StartDate); err != nil {
				return err
			}
			if item.StartDate == nil {
				item.StartDate = lo.ToPtr(clock.Now())
				prices[i].StartDate = item.StartDate
			}
		}
		if item.EndDate != nil && item.StartDate != nil && !item.EndDate.After(*item.StartDate) {
			return ierr.NewError("empty plan price interval").WithHint("End a price after it starts.").Mark(ierr.ErrValidation)
		}
	}
	return nil
}

// Re-read through the transaction after acquiring the plan lock. A cached rate
// may still look open after a concurrent edit has committed its replacement.
func (s *priceService) checkPlanTermination(ctx context.Context, planID, priceID string, effective *time.Time) (bool, error) {
	latest, err := s.lockPlanPricing(ctx, planID)
	if err != nil || !latest {
		return false, err
	}
	if err := validateCatalogInstant(effective); err != nil {
		return false, err
	}
	f := types.NewNoLimitPriceFilter().WithPriceIDs([]string{priceID}).WithAllowExpiredPrices(true)
	fresh, err := s.PriceRepo.List(ctx, f)
	if err != nil {
		return false, err
	}
	if len(fresh) != 1 || fresh[0].EndDate != nil {
		return false, ierr.NewError("price was already terminated").Mark(ierr.ErrValidation)
	}
	return true, nil
}
