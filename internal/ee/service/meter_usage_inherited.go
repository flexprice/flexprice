package service

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/events"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

// inheritedTrueUpWindows keeps child usage off the parent's CSV row while pricing its unused minimum.
func (s *meterUsageService) inheritedTrueUpWindows(
	ctx context.Context,
	usage *SubscriptionMeterUsage,
	charges map[string]*dto.SubscriptionUsageByMetersResponse,
	params *events.MeterUsageDetailedAnalyticsParams,
	end time.Time,
) ([]events.InheritedUsageWindow, error) {
	if !params.IncludeInheritedUsageForTrueUp || usage.Subscription.SubscriptionType != types.SubscriptionTypeParent {
		return nil, nil
	}
	for _, line := range usage.LineItemUsages {
		if line.EventCount != 0 || !line.Usage.IsZero() {
			return nil, nil
		}
	}
	// A never-reset SUM can bill the parent even when there were no events in this window.
	if err := s.applyRunningTotals(ctx, usage, charges, end); err != nil {
		return nil, err
	}
	for _, charge := range charges {
		if !charge.QuantityDecimal().IsZero() {
			return nil, nil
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
