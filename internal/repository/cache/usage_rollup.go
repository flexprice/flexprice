package cache

import (
	"context"
	"fmt"
	"time"

	rediscache "github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/usagerollup"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

const usageRollupHourLayout = "2006010215"

type hourlyUsageRepository struct {
	cache       rediscache.RedisCache
	usageRollup config.UsageRollupConfig
}

// NewHourlyUsageRepository returns the Redis-backed usagerollup.Repository. Without Redis it returns nil,
// or an error when usage rollup is enabled, since it cannot run without it.
func NewHourlyUsageRepository(cfg *config.Configuration, redisCache rediscache.RedisCache, log *logger.Logger) (usagerollup.Repository, error) {
	if err := cfg.ValidateUsageRollup(); err != nil {
		return nil, err
	}
	// Without dedup a redelivered batch counts twice until the checkpoint job finalizes its hour.
	if cfg.UsageRollup.IsEnabledForAnyTenant() {
		if cfg.MeterUsageTracking.Enabled && !cfg.MeterUsageTracking.RedisDeduplicationEnabled {
			log.Warn(context.Background(), "usage rollup is on but meter usage tracking has Redis dedup off",
				"set", "meter_usage_tracking.redis_deduplication_enabled=true")
		}
		if cfg.BulkMeterUsageTracking.Enabled && !cfg.BulkMeterUsageTracking.RedisDeduplicationEnabled {
			log.Warn(context.Background(), "usage rollup is on but bulk meter usage tracking has Redis dedup off",
				"set", "bulk_meter_usage_tracking.redis_deduplication_enabled=true")
		}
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
	qty, max, field string
}

func newUsageRollupKeys(ctx context.Context, b usagerollup.HourlyUsage) usageRollupKeys {
	hour := b.Hour.UTC().Format(usageRollupHourLayout)
	return usageRollupKeys{
		qty:   rediscache.GenerateKey(ctx, rediscache.PrefixUsageRollupQty, b.ExternalCustomerID, hour),
		max:   rediscache.GenerateKey(ctx, rediscache.PrefixUsageRollupMax, b.ExternalCustomerID, hour),
		field: b.MeterID,
	}
}

func (s *hourlyUsageRepository) Increment(ctx context.Context, usage []usagerollup.HourlyUsage) error {
	if len(usage) == 0 {
		return nil
	}
	if types.GetTenantID(ctx) == "" || types.GetEnvironmentID(ctx) == "" {
		return fmt.Errorf("usage rollup increment: tenant and environment are required")
	}
	span, ctx := rediscache.StartRedisCacheSpan(ctx, "usage_rollup", "increment", map[string]interface{}{"entries": len(usage)})
	defer rediscache.FinishSpan(span)

	// TODO(FLE-2405): go-redis retries a pipeline whose reply was lost, which can apply an increment twice.
	// If Redis usage comes out above ClickHouse, give the repository a client with MaxRetries -1.
	hourlyUsageTTL := s.usageRollup.GetHourlyUsageTTL()
	var increments []rediscache.HashIncrement
	var maxima []rediscache.MaxScore
	for _, b := range mergeHourlyUsage(usage) {
		keys := newUsageRollupKeys(ctx, b)
		if b.Aggregation == types.AggregationMax {
			maxima = append(maxima, rediscache.MaxScore{Key: keys.max, Member: b.MeterID, Score: b.Quantity.InexactFloat64(), TTL: hourlyUsageTTL})
		} else {
			increments = append(increments, rediscache.HashIncrement{Key: keys.qty, Field: keys.field, Value: b.Quantity.InexactFloat64(), TTL: hourlyUsageTTL})
		}
	}

	if err := s.cache.HSetIncrementBulk(ctx, increments); err != nil {
		rediscache.SetSpanError(span, err)
		return fmt.Errorf("usage rollup increment: %w", err)
	}
	if err := s.cache.SetMaxBulk(ctx, maxima); err != nil {
		rediscache.SetSpanError(span, err)
		return fmt.Errorf("usage rollup max: %w", err)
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
	maxima, err := s.cache.GetMaxBulk(ctx, maxKeys)
	if err != nil {
		return nil, fmt.Errorf("usage rollup hourly quantities: %w", err)
	}

	var usage []usagerollup.HourlyUsage
	for i, hour := range hours {
		for meterID, value := range quantities[i] {
			quantity, err := decimal.NewFromString(value)
			if err != nil {
				return nil, fmt.Errorf("usage rollup hourly quantities: meter %q: %w", meterID, err)
			}
			usage = append(usage, usagerollup.HourlyUsage{ExternalCustomerID: externalCustomerID, Hour: hour, MeterID: meterID,
				Quantity: quantity})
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
