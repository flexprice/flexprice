package service

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/usageanalytics"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

func (s *usageAnalyticsService) planRollup(ctx context.Context, q *usageanalytics.Query) (*usageanalytics.RollupRead, error) {
	cfg, err := s.configs.Lookup(ctx)
	if err != nil {
		return nil, err
	}
	if cfg == nil || cfg.Status != types.StatusPublished || !cfg.BackfillComplete || cfg.LiveIngestionFrom == nil {
		return nil, nil
	}
	if err := validateRollupSlots(cfg.PropertySlots); err != nil {
		return nil, err
	}
	read := &usageanalytics.RollupRead{Slots: make(map[string]int), Zones: make(map[string]*time.Location)}
	for slot, key := range cfg.PropertySlots {
		read.Slots[key] = rollupSlotNumber(slot)
	}
	for _, k := range q.Keys() {
		switch k.Kind {
		case usageanalytics.KeySource:
			return nil, ierr.Validationf("source is unavailable for usage rollups")
		case usageanalytics.KeyProperty:
			if read.Slots[k.Property] == 0 {
				return nil, ierr.Validationf("property %q is not configured for usage rollups", k.Property)
			}
		}
	}
	return read, nil
}

// Parent subscriptions can include customers whose local midnights differ.
func (s *usageAnalyticsService) resolveRollupZones(ctx context.Context, read *usageanalytics.RollupRead, cust *customer.Customer, lines []usageanalytics.LineWindow) error {
	read.Zones[cust.ExternalID] = types.LoadTimezone(cust.Timezone)
	filter := types.NewNoLimitCustomerFilter()
	for _, line := range lines {
		for _, id := range line.ExternalCustomerIDs {
			if _, ok := read.Zones[id]; !ok {
				read.Zones[id] = nil
				filter.ExternalIDs = append(filter.ExternalIDs, id)
			}
		}
	}
	if len(filter.ExternalIDs) == 0 {
		return nil
	}
	customers, err := s.CustomerRepo.ListAll(ctx, filter)
	if err != nil {
		return err
	}
	for _, c := range customers {
		read.Zones[c.ExternalID] = types.LoadTimezone(c.Timezone)
	}
	for _, id := range filter.ExternalIDs {
		if read.Zones[id] == nil {
			return ierr.Validationf("cannot resolve customer timezone for usage rollups")
		}
	}
	return nil
}

func (s *usageAnalyticsService) validateRollupMeters(ctx context.Context, requested map[string]bool, in *queryInputs) error {
	// Explicitly requested meters can have no billable lines in this range.
	var missing []string
	for id := range requested {
		if in.meterByID[id] == nil {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		meters, err := s.MeterRepo.ListByIDs(ctx, missing)
		if err != nil {
			return err
		}
		for _, m := range meters {
			in.meterByID[m.ID] = m
		}
	}
	for id, m := range in.meterByID {
		if isRequestedMeter(requested, id) && (!isSupportedMeter(m) || in.excluded[id] == excludedUnsupportedMeter) {
			return ierr.Validationf("meter %s uses an unsupported aggregation for usage rollups", id)
		}
	}
	return nil
}
