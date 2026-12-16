package service

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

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
) ([]events.InheritedUsageWindow, error) {
	if !params.IncludeInheritedUsageForTrueUp || usage.Subscription.SubscriptionType != types.SubscriptionTypeParent {
		return nil, nil
	}
	// Only a single matching period can use the export's event counts to skip family discovery.
	if len(periods) == 1 && periods[0].Start.Equal(params.StartTime) && periods[0].End.Equal(end) {
		for _, line := range usage.LineItemUsages {
			if line.EventCount != 0 || !line.Usage.IsZero() {
				return nil, nil
			}
		}
	}

	filter := types.NewNoLimitSubscriptionFilter()
	filter.ParentSubscriptionIDs = []string{usage.Subscription.ID}
	filter.SubscriptionTypes = []types.SubscriptionType{types.SubscriptionTypeInherited}
	filter.SubscriptionStatus = billableSubscriptionStatuses()
	children, err := s.SubRepo.List(ctx, filter)
	if err != nil {
		return nil, err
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

	externalIDs := params.ExportCustomerIDs
	if externalIDs == nil {
		externalIDs, err = s.inheritedExternalIDs(ctx, slices.Collect(maps.Keys(terms)))
		if err != nil {
			return nil, err
		}
	}

	byTerm := make(map[events.TimeRange][]string)
	for id, periods := range terms {
		externalID := externalIDs[id]
		if externalID == "" {
			continue
		}
		for _, term := range periods {
			byTerm[term] = append(byTerm[term], externalID)
		}
	}
	windows := make([]events.InheritedUsageWindow, 0, len(byTerm))
	for term, ids := range byTerm {
		windows = append(windows, events.InheritedUsageWindow{TimeRange: term, ExternalCustomerIDs: ids})
	}
	return windows, nil
}

// Each customer ID binds a PostgreSQL parameter, even when result rows are paged.
func (s *meterUsageService) inheritedExternalIDs(ctx context.Context, ids []string) (map[string]string, error) {
	const batchSize = 500
	externalIDs := make(map[string]string, len(ids))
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
				externalIDs[ref.ID] = ref.ExternalID
			}
		}
	}
	if len(externalIDs) != len(ids) {
		return nil, ierr.NewError("could not resolve all inherited customers").
			WithHint("An inherited subscription has no resolvable customer.").
			Mark(ierr.ErrInvalidOperation)
	}
	return externalIDs, nil
}
