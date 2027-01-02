package service

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/usageanalytics"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// Billing is already committed. Retrying this message on an analytics error
// could count the same insert twice in the incremental materialized view.
func (s *meterUsageTrackingService) recordExpandedUsage(ctx context.Context, records []*events.MeterUsage) {
	if len(records) == 0 || s.RollupConfigs == nil || validateRollupScope(ctx) != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	// TODO(FLE-3113): Reconcile missing expanded rows from meter_usage and rebuild affected
	// daily rollups for missed, duplicate, or reprocessed events.
	cfg, err := s.RollupConfigs.LookupForIngestion(ctx)
	if err != nil {
		s.Logger.Error(ctx, "expanded usage configuration lookup failed", "error", err, "record_count", len(records))
		return
	}
	if cfg == nil || cfg.Status != types.StatusPublished {
		return
	}

	// Use the same millisecond precision as the canonical ClickHouse column.
	if cfg.LiveIngestionFrom != nil {
		live := make([]*events.MeterUsage, 0, len(records))
		for _, m := range records {
			if m.IngestedAt.UnixMilli() >= cfg.LiveIngestionFrom.UnixMilli() {
				live = append(live, m)
			}
		}
		records = live
		if len(records) == 0 {
			return
		}
	}

	zones := expandedUsageTimezones(ctx, s.ServiceParams, records)
	rows := make([]usageanalytics.ExpandedUsage, 0, len(records))
	for _, m := range records {
		zone := zones[m.ExternalCustomerID]
		if zone == "" {
			s.Logger.Error(ctx, "skipping expanded usage row", "event_id", m.ID, "error", errors.New("customer timezone unavailable"))
			continue
		}
		row, err := expandUsage(m, cfg, zone)
		if err != nil {
			s.Logger.Error(ctx, "expanded usage invalid properties", "event_id", m.ID, "error", err)
			continue
		}
		// A replacement is already represented in the additive view.
		// Keep its latest version in expanded usage for the next rebuild.
		if m.ForceReprocess {
			row.IsBackfill = true
		}
		rows = append(rows, row)
	}

	if len(rows) == 0 {
		return
	}
	if err := s.MeterUsageExpandedRepo.BulkInsert(ctx, rows); err != nil {
		s.Logger.Error(ctx, "expanded usage insert failed", "error", err, "record_count", len(rows), "first_event_id", rows[0].Record.ID)
	}
}

func expandedUsageTimezones(ctx context.Context, s ServiceParams, records []*events.MeterUsage) map[string]string {
	zones := make(map[string]string)
	var missing []string
	for _, m := range records {
		id := m.ExternalCustomerID
		if _, found := zones[id]; found || id == "" {
			continue
		}
		zones[id] = ""
		if v, hit := s.InMemoryCache.Get(ctx, cache.GenerateKey(ctx, "analytics_customer_timezone", id)); hit {
			zones[id], _ = v.(string)
		} else {
			missing = append(missing, id)
		}
	}

	if len(missing) > 0 {
		filter := types.NewNoLimitCustomerFilter()
		filter.ExternalIDs = missing
		// Historical usage can belong to customers archived since ingestion.
		filter.Filters = []*types.FilterCondition{{
			Field:    lo.ToPtr("status"),
			Operator: lo.ToPtr(types.IN),
			DataType: lo.ToPtr(types.DataTypeArray),
			Value:    &types.Value{Array: []string{string(types.StatusPublished), string(types.StatusArchived)}},
		}}
		customers, err := s.CustomerRepo.ListAll(ctx, filter)
		if err != nil {
			s.Logger.Error(ctx, "expanded usage customer lookup failed", "error", err, "customer_count", len(missing))
		}

		// External IDs can be reused after archival. Prefer the published customer,
		// falling back to the most recently created archived customer.
		byExternalID := make(map[string]*customer.Customer, len(customers))
		for _, c := range customers {
			prev := byExternalID[c.ExternalID]
			if prev == nil || c.Status == types.StatusPublished ||
				(prev.Status == types.StatusArchived && c.CreatedAt.After(prev.CreatedAt)) {
				byExternalID[c.ExternalID] = c
			}
		}

		for _, c := range byExternalID {
			zone := c.Timezone
			if zone == "" {
				zone = "UTC"
			}
			if err := types.ValidateTimezone(zone); err != nil {
				continue
			}
			zones[c.ExternalID] = zone
			if c.Status == types.StatusPublished {
				s.InMemoryCache.Set(ctx, cache.GenerateKey(ctx, "analytics_customer_timezone", c.ExternalID), zone, time.Minute)
			}
		}
	}
	return zones
}

func expandUsage(m *events.MeterUsage, cfg *usageanalytics.RollupConfig, zone string) (usageanalytics.ExpandedUsage, error) {
	slots, err := flattenUsage(m, cfg)
	if err != nil {
		return usageanalytics.ExpandedUsage{}, err
	}

	loc := types.LoadTimezone(zone)
	local := m.Timestamp.In(loc)
	day := usageanalytics.DateStart(local.Year(), local.Month(), local.Day(), loc)
	return usageanalytics.ExpandedUsage{
		Record:        m,
		LocalDayStart: day.UTC(),
		Slots:         slots,
	}, nil
}

func flattenUsage(m *events.MeterUsage, cfg *usageanalytics.RollupConfig) ([8]string, error) {
	var slots [8]string
	for _, mapping := range cfg.PropertyMappings {
		v, present := m.Properties[mapping.EventProperty]
		if !present {
			continue
		}
		number := rollupColumnNumber(mapping.Column)
		if number == 0 {
			continue
		}
		value, ok := v.(string)
		if !ok {
			raw, err := json.Marshal(v)
			if err != nil {
				return slots, err
			}
			value = string(raw)
		}
		slots[number-1] = value
	}
	return slots, nil
}
