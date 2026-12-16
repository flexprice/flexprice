package service

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

func (s *meterUsageService) preparePeriodCharges(
	ctx context.Context,
	loader *commitmentLoader,
	usage *SubscriptionMeterUsage,
	inherited []events.InheritedUsageWindow,
	selectedCharges map[string]*dto.SubscriptionUsageByMetersResponse,
	queried map[string]bool,
	params *events.MeterUsageDetailedAnalyticsParams,
	billingAnchor *time.Time,
	end time.Time,
) error {
	period := types.Period{Start: loader.periodStart, End: loader.usageEnd}
	inherited = lo.Filter(inherited, func(window events.InheritedUsageWindow, _ int) bool {
		return window.Start.Before(period.End) && window.End.After(period.Start)
	})
	parentPriced := len(inherited) > 0
	if parentPriced {
		var active bool
		var err error
		selectedCharges, active, err = s.parentPeriodCharges(ctx, usage, selectedCharges, params, billingAnchor, period, end)
		if err != nil {
			return err
		}
		if active {
			inherited = nil
		}
	}

	if params.IncludeInheritedUsageForTrueUp || params.ExportCustomers != nil {
		// Split terms and windowed prices can trigger another read inside the loader.
		loader.cachedExternalIDs = usage.ExternalCustomerIDs
		loader.inheritedWindows = inherited
	}

	affecting := loader.LinesAffecting(queried)

	// Parent-only quantities cannot price a minimum shared with inherited children.
	sharedMinimum := len(inherited) > 0
	wholeRange := period.Start.Equal(params.StartTime) && period.End.Equal(end)
	var linesToRead []*subscription.SubscriptionLineItem
	for _, item := range usage.Subscription.LineItems {
		if !affecting[item.ID] || !item.GetPeriodStart(period.Start).Before(item.GetPeriodEnd(period.End)) {
			continue
		}

		reuseSelected := parentPriced || (wholeRange && !keepsRunningAggregate(usage.MeterMap[item.MeterID]))
		if !sharedMinimum && queried[item.ID] && reuseSelected {
			loader.charges[item.ID] = []*dto.SubscriptionUsageByMetersResponse{selectedCharges[item.ID]}
		} else if usage.PriceMap[item.PriceID] != nil && usage.MeterMap[item.MeterID] != nil {
			linesToRead = append(linesToRead, item)
		}
	}

	if sharedMinimum {
		if err := validateInheritedOwnership(usage, linesToRead, inherited, period.Start); err != nil {
			return err
		}
	}

	periodParams := *params
	periodParams.StartTime = period.Start
	billingUsage := *usage
	billingUsage.inheritedWindows = inherited
	readCharges, _, err := s.fetchLineItemCharges(ctx, &billingUsage, linesToRead, &periodParams, billingAnchor, period.End)
	if err != nil {
		return err
	}

	if err := s.applyRunningTotals(ctx, &billingUsage, readCharges, period.End); err != nil {
		return err
	}
	for lineID, charge := range readCharges {
		loader.charges[lineID] = []*dto.SubscriptionUsageByMetersResponse{charge}
	}

	return nil
}

// Meter usage stores only external IDs. The last customer update is the earliest
// point from which we can rely on current ownership, even for a non-ID edit.
func validateInheritedOwnership(usage *SubscriptionMeterUsage, lines []*subscription.SubscriptionLineItem, windows []events.InheritedUsageWindow, start time.Time) error {
	running := lo.ContainsBy(lines, func(item *subscription.SubscriptionLineItem) bool {
		return keepsRunningAggregate(usage.MeterMap[item.MeterID])
	})
	for _, window := range windows {
		from := maxTime(start, window.Start)
		if running {
			from = window.Start
		}
		if window.LatestCustomerUpdate.After(from) {
			return ierr.NewError("uncertain historical ownership of inherited usage").
				WithHint("A child customer changed after the usage period began. Cannot verify historical external ID ownership.").
				Mark(ierr.ErrInvalidOperation)
		}
	}
	return nil
}

// Parent activity and running balances must be measured at the same boundaries as the minimum.
func (s *meterUsageService) parentPeriodCharges(
	ctx context.Context,
	usage *SubscriptionMeterUsage,
	selected map[string]*dto.SubscriptionUsageByMetersResponse,
	params *events.MeterUsageDetailedAnalyticsParams,
	anchor *time.Time,
	period types.Period,
	end time.Time,
) (map[string]*dto.SubscriptionUsageByMetersResponse, bool, error) {
	var active bool
	charges := make(map[string]*dto.SubscriptionUsageByMetersResponse)
	if period.Start.Equal(params.StartTime) && period.End.Equal(end) {
		for id, charge := range selected {
			copyCharge := *charge
			charges[id] = &copyCharge
		}
	} else {
		var lines []*subscription.SubscriptionLineItem
		for _, item := range usage.Subscription.LineItems {
			if selected[item.ID] != nil && item.GetPeriodStart(period.Start).Before(item.GetPeriodEnd(period.End)) {
				lines = append(lines, item)
			}
		}
		periodParams := *params
		periodParams.StartTime = period.Start
		var err error
		charges, active, err = s.fetchLineItemCharges(ctx, usage, lines, &periodParams, anchor, period.End)
		if err != nil {
			return nil, false, err
		}
	}
	if err := s.applyRunningTotals(ctx, usage, charges, period.End); err != nil {
		return nil, false, err
	}
	for _, charge := range charges {
		if !charge.QuantityDecimal().IsZero() {
			active = true
			break
		}
	}
	return charges, active, nil
}

// inheritedTrueUpWindows keeps child usage off the parent's CSV row while pricing its unused minimum.
func (s *meterUsageService) inheritedTrueUpWindows(
	ctx context.Context,
	usage *SubscriptionMeterUsage,
	params *events.MeterUsageDetailedAnalyticsParams,
	end time.Time,
	periods []types.Period,
) ([]events.InheritedUsageWindow, []customer.Ref, error) {
	if !params.IncludeInheritedUsageForTrueUp || usage.Subscription.SubscriptionType != types.SubscriptionTypeParent {
		return nil, nil, nil
	}
	// Only a single matching period can use the export's event counts to skip family discovery.
	if len(periods) == 1 && periods[0].Start.Equal(params.StartTime) && periods[0].End.Equal(end) {
		for _, line := range usage.LineItemUsages {
			if line.EventCount != 0 || !line.Usage.IsZero() {
				return nil, nil, nil
			}
		}
	}

	filter := types.NewNoLimitSubscriptionFilter()
	filter.ParentSubscriptionIDs = []string{usage.Subscription.ID}
	filter.SubscriptionTypes = []types.SubscriptionType{types.SubscriptionTypeInherited}
	filter.SubscriptionStatus = billableSubscriptionStatuses()
	children, err := s.SubRepo.List(ctx, filter)
	if err != nil {
		return nil, nil, err
	}

	terms := make(map[string][]events.TimeRange)
	for _, child := range children {
		until := end
		if child.EndDate != nil {
			until = minTime(until, *child.EndDate)
		}
		if child.CancelledAt != nil {
			until = minTime(until, *child.CancelledAt)
		}
		if !until.After(params.StartTime) || !child.StartDate.Before(until) {
			continue
		}
		terms[child.CustomerID] = append(terms[child.CustomerID], events.TimeRange{Start: child.StartDate, End: until})
	}

	var family []customer.Ref
	refsByID := params.ExportCustomers
	if refsByID == nil {
		family, err = s.inheritedCustomers(ctx, slices.Collect(maps.Keys(terms)))
		if err != nil {
			return nil, nil, err
		}
		refsByID = lo.KeyBy(family, func(ref customer.Ref) string { return ref.ID })
	}

	byTerm := make(map[events.TimeRange]events.InheritedUsageWindow)
	for id, periods := range terms {
		ref := refsByID[id]
		if ref.ExternalID == "" {
			continue
		}
		for _, term := range periods {
			window := byTerm[term]
			window.TimeRange = term
			window.LatestCustomerUpdate = maxTime(window.LatestCustomerUpdate, ref.UpdatedAt)
			window.ExternalCustomerIDs = append(window.ExternalCustomerIDs, ref.ExternalID)
			byTerm[term] = window
		}
	}
	windows := slices.Collect(maps.Values(byTerm))
	return windows, family, nil
}

// Each customer ID binds a PostgreSQL parameter, even when result rows are paged.
func (s *meterUsageService) inheritedCustomers(ctx context.Context, ids []string) ([]customer.Ref, error) {
	const batchSize = 500
	family := make([]customer.Ref, 0, len(ids))
	for batch := range slices.Chunk(ids, batchSize) {
		customers := types.NewNoLimitCustomerFilter()
		customers.CustomerIDs = batch
		customers.Filters = []*types.FilterCondition{}
		refs, err := s.CustomerRepo.ListRefsByFilter(ctx, customers, batchSize)
		if err != nil {
			return nil, err
		}
		for _, ref := range refs {
			if ref.ExternalID != "" {
				family = append(family, ref)
			}
		}
	}
	if len(family) != len(ids) {
		return nil, ierr.NewError("could not resolve all inherited customers").
			WithHint("An inherited subscription has no resolvable customer.").
			Mark(ierr.ErrInvalidOperation)
	}
	return family, nil
}
