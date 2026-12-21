package service

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/usageanalytics"
	"github.com/flexprice/flexprice/internal/types"
)

// Billing is already committed. Retrying this message on an analytics error
// could count the same insert twice in the incremental materialized view.
func (s *meterUsageTrackingService) recordExpandedUsage(ctx context.Context, records []*events.MeterUsage) {
	if len(records) == 0 || s.rollupConfigs == nil || validateRollupScope(ctx) != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cfg := s.expandedUsageConfig(ctx, len(records))
	if cfg == nil || !cfg.Enabled || cfg.Status != types.StatusPublished {
		return
	}

	zones := s.expandedUsageTimezones(ctx, records)
	rows := make([]usageanalytics.ExpandedUsage, 0, len(records))
	for _, m := range records {
		// Forced replacement of a canonical row needs a rebuild, never another additive insert.
		zone := zones[m.ExternalCustomerID]
		if m.ForceReprocess || zone == "" {
			reason := errors.New("customer timezone unavailable")
			if m.ForceReprocess {
				reason = errors.New("forced reprocessing requires a rollup rebuild")
			}
			s.Logger.Error(ctx, "expanded usage requires repair", "event_id", m.ID, "error", reason)
			continue
		}
		row := usageanalytics.ExpandedUsage{Record: m, Timezone: zone, LocalDayStart: types.FloorToStartOfDay(m.Timestamp, zone).UTC()}
		slots, err := flattenUsage(m, cfg)
		if err != nil {
			s.Logger.Error(ctx, "expanded usage invalid properties", "event_id", m.ID, "error", err)
			continue
		}
		row.Slots = slots
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		return
	}
	if err := s.expandedUsage.BulkInsert(ctx, rows); err != nil {
		s.Logger.Error(ctx, "expanded usage insert requires repair", "error", err, "record_count", len(rows), "first_event_id", rows[0].Record.ID)
	}
}

func (s *meterUsageTrackingService) expandedUsageConfig(ctx context.Context, count int) *usageanalytics.RollupConfig {
	key := rollupConfigKey(ctx)
	// Cache even absent configurations locally so disabled environments avoid a database read per message.
	cached, ok := s.InMemoryCache.ForceCacheGet(ctx, key)
	cfg, _ := cached.(*usageanalytics.RollupConfig)
	if !ok {
		var err error
		cfg, err = s.rollupConfigs.Lookup(ctx)
		if err != nil {
			s.Logger.Error(ctx, "expanded usage configuration lookup failed", "error", err, "record_count", count)
			return nil
		}
		if cfg != nil {
			if err := validateRollupSlots(cfg.PropertySlots); err != nil {
				s.Logger.Error(ctx, "invalid stored rollup configuration", "error", err)
				return nil
			}
		}
		s.InMemoryCache.ForceCacheSet(ctx, key, cfg, rollupConfigTTL)
	}
	return cfg
}

func (s *meterUsageTrackingService) expandedUsageTimezones(ctx context.Context, records []*events.MeterUsage) map[string]string {
	zones := make(map[string]string)
	var missing []string
	for _, m := range records {
		id := m.ExternalCustomerID
		if _, found := zones[id]; found || m.ForceReprocess || id == "" {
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
		customers, err := s.CustomerRepo.ListAll(ctx, filter)
		if err != nil {
			s.Logger.Error(ctx, "expanded usage customer lookup failed", "error", err, "customer_count", len(missing))
		}
		for _, c := range customers {
			zone := c.Timezone
			if zone == "" {
				zone = "UTC"
			}
			if err := types.ValidateTimezone(zone); err != nil {
				continue
			}
			zones[c.ExternalID] = zone
			s.InMemoryCache.Set(ctx, cache.GenerateKey(ctx, "analytics_customer_timezone", c.ExternalID), zone, time.Minute)
		}
	}
	return zones
}

func flattenUsage(m *events.MeterUsage, cfg *usageanalytics.RollupConfig) ([8]string, error) {
	var slots [8]string
	for slot, name := range cfg.PropertySlots {
		v, present := m.Properties[name]
		if !present || m.Timestamp.Before(cfg.SlotActivatedAt[slot]) {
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
		slots[slot[1]-'1'] = value
	}
	return slots, nil
}
