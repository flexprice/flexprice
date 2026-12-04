package cache

import (
	"context"
	"fmt"
	"strings"
	"time"

	rediscache "github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/usagerollup"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

const usageRollupHourLayout = "2006010215"

type hourlyUsageRepository struct {
	cache       rediscache.RedisCache
	usageRollup config.UsageRollupConfig
}

// activeSetTTL outlives the checkpoint run that reads an hour's active set, which fires 1h + LateWindow
// + CutoffGrace after the hour starts; the TTL may date from the hour's first write.
func activeSetTTL(c config.UsageRollupConfig) time.Duration {
	return 2*c.GetLateWindow() + c.GetCutoffGrace() + time.Hour
}

// NewHourlyUsageRepository returns the Redis-backed usagerollup.Repository. Without Redis it returns nil,
// or an error when usage rollup is enabled, since it cannot run without it.
func NewHourlyUsageRepository(cfg *config.Configuration, redisCache rediscache.RedisCache, log *logger.Logger) (usagerollup.Repository, error) {
	if err := cfg.ValidateUsageRollup(); err != nil {
		return nil, err
	}
	if redisCache == nil {
		if cfg.UsageRollup.IsEnabledForAnyTenant() {
			return nil, fmt.Errorf("usage_rollup is enabled but Redis is not available: fix the redis config or set usage_rollup.enabled=false")
		}
		log.Info(context.Background(), "NewHourlyUsageRepository: Redis is not available, returning nil repository")
		return nil, nil
	}
	return &hourlyUsageRepository{cache: redisCache, usageRollup: cfg.UsageRollup}, nil
}

// usageRollupKeys names the Redis keys for one hour of a customer's usage. GenerateKey adds tenant and
// environment from ctx; the cache adds its key prefix.
type usageRollupKeys struct {
	qty, max, active, field string
}

func newUsageRollupKeys(ctx context.Context, b usagerollup.HourlyUsage) usageRollupKeys {
	hour := b.Hour.UTC().Format(usageRollupHourLayout)
	return usageRollupKeys{
		qty:    rediscache.GenerateKey(ctx, rediscache.PrefixUsageRollupQty, b.ExternalCustomerID, hour),
		max:    rediscache.GenerateKey(ctx, rediscache.PrefixUsageRollupMax, b.ExternalCustomerID, hour),
		active: rediscache.GenerateKey(ctx, rediscache.PrefixUsageRollupActive, hour),
		field:  usageRollupField(b),
	}
}

// usageRollupField carries the aggregation in the field name so readers merge without loading the meter.
func usageRollupField(b usagerollup.HourlyUsage) string {
	if b.Aggregation == types.AggregationCount {
		return "count:" + b.MeterID
	}
	return "sum:" + b.MeterID
}

func (s *hourlyUsageRepository) Increment(ctx context.Context, usage []usagerollup.HourlyUsage) error {
	if len(usage) == 0 {
		return nil
	}
	if types.GetTenantID(ctx) == "" || types.GetEnvironmentID(ctx) == "" {
		return fmt.Errorf("usage rollup increment: tenant and environment are required")
	}

	// TODO(FLE-2405): go-redis retries a pipeline whose reply was lost, which can apply an increment twice.
	// If Redis usage comes out above ClickHouse, give the repository a client with MaxRetries -1.
	hourlyUsageTTL, activeTTL := s.usageRollup.GetHourlyUsageTTL(), activeSetTTL(s.usageRollup)
	var increments []rediscache.HashIncrement
	var maxima []rediscache.MaxScore
	var activeCustomers []rediscache.SetMember
	for _, b := range mergeHourlyUsage(usage) {
		keys := newUsageRollupKeys(ctx, b)
		if b.Aggregation == types.AggregationMax {
			maxima = append(maxima, rediscache.MaxScore{Key: keys.max, Member: b.MeterID, Score: b.Quantity.InexactFloat64(), TTL: hourlyUsageTTL})
		} else {
			increments = append(increments, rediscache.HashIncrement{Key: keys.qty, Field: keys.field, Value: b.Quantity.InexactFloat64(), TTL: hourlyUsageTTL})
		}
		activeCustomers = append(activeCustomers, rediscache.SetMember{Key: keys.active, Member: b.ExternalCustomerID, TTL: activeTTL})
	}

	if err := s.cache.HSetIncrementBulk(ctx, increments); err != nil {
		return fmt.Errorf("usage rollup increment: %w", err)
	}
	if err := s.cache.SetMaxBulk(ctx, maxima); err != nil {
		return fmt.Errorf("usage rollup increment: %w", err)
	}
	if err := s.cache.AddToSetBulk(ctx, lo.Uniq(activeCustomers)); err != nil {
		return fmt.Errorf("usage rollup increment: %w", err)
	}
	return nil
}

func (s *hourlyUsageRepository) ListCustomerHourlyUsage(ctx context.Context, externalCustomerID string, hours []time.Time) ([]usagerollup.HourlyUsage, error) {
	if len(hours) == 0 {
		return nil, nil
	}
	if types.GetTenantID(ctx) == "" || types.GetEnvironmentID(ctx) == "" {
		return nil, fmt.Errorf("usage rollup hourly quantities: tenant and environment are required")
	}

	qtyKeys := make([]string, len(hours))
	maxKeys := make([]string, len(hours))
	for i, hour := range hours {
		keys := newUsageRollupKeys(ctx, usagerollup.HourlyUsage{ExternalCustomerID: externalCustomerID, Hour: hour})
		qtyKeys[i], maxKeys[i] = keys.qty, keys.max
	}
	quantities, err := s.cache.GetHashBulk(ctx, qtyKeys)
	if err != nil {
		return nil, fmt.Errorf("usage rollup hourly quantities: %w", err)
	}
	maxima, err := s.cache.GetSortedSetBulk(ctx, maxKeys)
	if err != nil {
		return nil, fmt.Errorf("usage rollup hourly quantities: %w", err)
	}

	var usage []usagerollup.HourlyUsage
	for i, hour := range hours {
		for field, value := range quantities[i] {
			aggregation, meterID, ok := parseUsageRollupField(field)
			if !ok {
				return nil, fmt.Errorf("usage rollup hourly quantities: unknown field %q in %s", field, hour.Format(usageRollupHourLayout))
			}
			quantity, err := decimal.NewFromString(value)
			if err != nil {
				return nil, fmt.Errorf("usage rollup hourly quantities: field %q: %w", field, err)
			}
			usage = append(usage, usagerollup.HourlyUsage{ExternalCustomerID: externalCustomerID, Hour: hour, MeterID: meterID,
				Aggregation: aggregation, Quantity: quantity})
		}
		for meterID, score := range maxima[i] {
			usage = append(usage, usagerollup.HourlyUsage{ExternalCustomerID: externalCustomerID, Hour: hour, MeterID: meterID,
				Aggregation: types.AggregationMax, Quantity: decimal.NewFromFloat(score)})
		}
	}
	return usage, nil
}

// hourlyUsageKey identifies one Redis field: a customer's meter in one hour.
type hourlyUsageKey struct {
	externalCustomerID string
	hour               time.Time
	meterID            string
	aggregation        types.AggregationType
}

// mergeHourlyUsage folds entries for the same customer, meter and hour into one, so a batch costs one
// Redis write per field instead of one per event. SUM and COUNT add, MAX keeps the higher value.
func mergeHourlyUsage(usage []usagerollup.HourlyUsage) []usagerollup.HourlyUsage {
	merged := make(map[hourlyUsageKey]int, len(usage))
	result := make([]usagerollup.HourlyUsage, 0, len(usage))
	for _, u := range usage {
		key := hourlyUsageKey{externalCustomerID: u.ExternalCustomerID, hour: u.Hour.UTC(), meterID: u.MeterID, aggregation: u.Aggregation}
		i, seen := merged[key]
		switch {
		case !seen:
			merged[key] = len(result)
			result = append(result, u)
		case u.Aggregation == types.AggregationMax:
			if u.Quantity.GreaterThan(result[i].Quantity) {
				result[i].Quantity = u.Quantity
			}
		default:
			result[i].Quantity = result[i].Quantity.Add(u.Quantity)
		}
	}
	return result
}

func (s *hourlyUsageRepository) ListActiveCustomers(ctx context.Context, hour time.Time) ([]string, error) {
	if types.GetTenantID(ctx) == "" || types.GetEnvironmentID(ctx) == "" {
		return nil, fmt.Errorf("usage rollup active customers: tenant and environment are required")
	}
	customers, err := s.cache.SetMembers(ctx, newUsageRollupKeys(ctx, usagerollup.HourlyUsage{Hour: hour}).active)
	if err != nil {
		return nil, fmt.Errorf("usage rollup active customers: %w", err)
	}
	return customers, nil
}

// parseUsageRollupField reverses usageRollupField.
func parseUsageRollupField(field string) (types.AggregationType, string, bool) {
	switch {
	case strings.HasPrefix(field, "count:"):
		return types.AggregationCount, strings.TrimPrefix(field, "count:"), true
	case strings.HasPrefix(field, "sum:"):
		return types.AggregationSum, strings.TrimPrefix(field, "sum:"), true
	default:
		return "", "", false
	}
}
