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
	subs, err := s.SubRepo.List(ctx, &types.SubscriptionFilter{QueryFilter: f, PlanID: planID, PricingMode: types.SubscriptionPricingLatest})
	return len(subs) > 0, err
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
