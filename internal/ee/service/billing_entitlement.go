package service

import (
	"sort"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

// A commitment splits a line item's usage into a normal fragment and an overage
// fragment before entitlements are read. These helpers spread one free allowance
// across those fragments, and both billing engines share them so the free units do
// not depend on whether usage came from raw events or from meter_usage.

// periodAllowance is one line item's remaining free units from an entitlement whose
// allowance resets on the billing period, consumed fragment by fragment.
type periodAllowance struct {
	remaining decimal.Decimal
}

// grantBackedAllowance reports whether an aggregate's UsageLimit came from entitlement
// grants rather than a legacy per-period limit. aggregateMeteredEntitlementsForBilling
// folds a capped grant's quota into UsageLimit and reports an unlimited grant as no
// limit at all, so the limit alone cannot tell the two apart.
func grantBackedAllowance(ent *dto.AggregatedEntitlement) bool {
	if ent == nil {
		return false
	}

	if ent.GrantUnlimited || ent.GrantQuota != nil || ent.GrantMeasure != "" {
		return true
	}

	// Parallel mode leaves the top-level GrantConfig empty and keeps each contributor's
	// own, so the buckets are the only grant signal there.
	for _, bucket := range ent.Buckets {
		if bucket == nil {
			continue
		}

		if bucket.GrantUnlimited || bucket.GrantQuota != nil || bucket.GrantMeasure != "" {
			return true
		}
	}

	return false
}

// newLineItemAllowance returns the free-unit balance one line item's fragments share,
// or nil when the entitlement has no per-billing-period unit allowance to spread: it
// is absent, disabled, unlimited, or resets on a different window.
func newLineItemAllowance(ent *dto.AggregatedEntitlement, sub *subscription.Subscription) *periodAllowance {
	if ent == nil || !ent.IsEnabled || ent.UsageLimit == nil {
		return nil
	}

	// Grants own their quota and spend it themselves; see legacyAllowanceAppliesTo.
	if grantBackedAllowance(ent) {
		return nil
	}

	if ent.UsageResetPeriod != types.EntitlementUsageResetPeriod(sub.BillingPeriod) {
		return nil
	}

	return &periodAllowance{remaining: decimal.NewFromInt(*ent.UsageLimit)}
}

// consume takes this fragment's share of the free allowance and reports what is still
// billable on it.
func (a *periodAllowance) consume(quantity decimal.Decimal) decimal.Decimal {
	freeUnits := decimal.Min(a.remaining, quantity)
	a.remaining = a.remaining.Sub(freeUnits)

	return quantity.Sub(freeUnits)
}

// allowanceCoversOverageFragment reports whether an allowance should follow a line
// item's normal fragment into its overage fragment. Only one that resets on the
// billing period does: the windowed and never-reset readers each re-read the whole
// period independently of the fragment, so reapplying them would double count.
func allowanceCoversOverageFragment(ent *dto.AggregatedEntitlement, sub *subscription.Subscription) bool {
	if ent.UsageLimit == nil {
		// Unlimited: every unit is free, with no usage to read and nothing to double count.
		return true
	}

	return ent.UsageResetPeriod == types.EntitlementUsageResetPeriod(sub.BillingPeriod)
}

// legacyAllowanceAppliesTo reports whether the per-billing-period allowance path should
// adjust this charge. A normal charge always qualifies. An overage charge qualifies only
// when the allowance really is a legacy per-period one, which rules out two cases below.
func legacyAllowanceAppliesTo(
	charge *dto.SubscriptionUsageByMetersResponse,
	ent *dto.AggregatedEntitlement,
	sub *subscription.Subscription,
	isBucketed bool,
	meterHasGrants bool,
) bool {
	if ent == nil || !ent.IsEnabled {
		return false
	}

	if !charge.IsOverage {
		return true
	}

	// A bucketed quantity is a window aggregate, not units to apportion. On a
	// grant-backed meter the quota belongs to the grants, which run on the normal
	// charge only and track their own dated windows; spending it again here would
	// apply it twice, or waive the charge outright for an unlimited grant.
	if isBucketed || meterHasGrants || grantBackedAllowance(ent) {
		return false
	}

	return allowanceCoversOverageFragment(ent, sub)
}

// overageAmountAfterAllowance prices an overage fragment an allowance has shrunk. The
// split priced it at the whole charge's blended unit rate with the overage factor
// applied, so it does not start at tier or package zero; re-pricing it with
// CalculateCost would restart tiering there and bill the wrong amount either way.
func overageAmountAfterAllowance(currentAmount, billableQuantity, rawQuantity decimal.Decimal) decimal.Decimal {
	if billableQuantity.Equal(rawQuantity) || rawQuantity.IsZero() {
		// The allowance reached no units here, so the split's amount stands exactly.
		return currentAmount
	}

	billableShare := billableQuantity.Div(rawQuantity)

	return currentAmount.Mul(billableShare)
}

// orderNormalFragmentFirst puts a line item's non-overage charges before its overage
// charges, so a shared allowance is spent on the units the commitment covered before
// those billed at the overage factor. Neither producer guarantees that order:
// buildMeterUsageResponse sorts with a non-stable sort on a key both fragments share.
func orderNormalFragmentFirst(charges []*dto.SubscriptionUsageByMetersResponse) {
	sort.SliceStable(charges, func(i, j int) bool {
		return !charges[i].IsOverage && charges[j].IsOverage
	})
}
