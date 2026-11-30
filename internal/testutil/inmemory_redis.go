package testutil

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/cache"
	"github.com/shopspring/decimal"
)

// InMemoryRedis is a test fake of a Redis-like cache backend. It implements
// cache.Cache for injection via ServiceParams in unit tests where a real
// Redis is unavailable. Each NewInMemoryRedis() returns a fresh instance —
// state is NOT shared across instances, so tests stay isolated.
//
// Modeled after inmemory_kafka.go — keep the fake here in testutil rather
// than in the cache package so production cache code stays free of test-only
// constructors.
type InMemoryRedis struct {
	mu     sync.RWMutex
	values map[string]inMemoryRedisEntry

	// Hashes, sorted-set maxima and sets written by the bulk methods. TTLs are not modelled.
	hashes map[string]map[string]decimal.Decimal
	maxima map[string]map[string]float64
	sets   map[string]map[string]struct{}
}

type inMemoryRedisEntry struct {
	value      interface{}
	expiration time.Time // zero ⇒ no expiration
}

// NewInMemoryRedis returns a fresh isolated in-memory cache for tests.
func NewInMemoryRedis() cache.RedisCache {
	return &InMemoryRedis{values: make(map[string]inMemoryRedisEntry)}
}

func (r *InMemoryRedis) IsEnabled() bool {
	return true
}

func (r *InMemoryRedis) IsRedisCache() bool {
	return true
}

// Get returns the cached value if present and not expired.
func (r *InMemoryRedis) Get(_ context.Context, key string) (interface{}, bool) {
	return r.get(key)
}

// ForceCacheGet mirrors Get for the bypass-config-checks variant.
func (r *InMemoryRedis) ForceCacheGet(_ context.Context, key string) (interface{}, bool) {
	return r.get(key)
}

// ForceCacheGetWithTTL returns the cached value plus its remaining TTL.
// A returned ttl of 0 means "found but no expiration set" (matches the
// RedisCache semantics where an unbounded entry has no TTL).
func (r *InMemoryRedis) ForceCacheGetWithTTL(_ context.Context, key string) (interface{}, time.Duration, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.values[key]
	if !ok {
		return nil, 0, false
	}
	if !e.expiration.IsZero() && time.Now().After(e.expiration) {
		return nil, 0, false
	}
	var ttl time.Duration
	if !e.expiration.IsZero() {
		ttl = time.Until(e.expiration)
		if ttl < 0 {
			ttl = 0
		}
	}
	return e.value, ttl, true
}

// Set stores a value with the given expiration.
func (r *InMemoryRedis) Set(_ context.Context, key string, value interface{}, expiration time.Duration) {
	r.set(key, value, expiration)
}

// ForceCacheSet mirrors Set for the bypass-config-checks variant.
func (r *InMemoryRedis) ForceCacheSet(_ context.Context, key string, value interface{}, expiration time.Duration) {
	r.set(key, value, expiration)
}

// Delete removes a key.
func (r *InMemoryRedis) Delete(_ context.Context, key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.values, key)
}

// DeleteByPrefix removes every key with the given prefix.
func (r *InMemoryRedis) DeleteByPrefix(_ context.Context, prefix string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k := range r.values {
		if strings.HasPrefix(k, prefix) {
			delete(r.values, k)
		}
	}
}

// Flush empties the cache.
func (r *InMemoryRedis) Flush(_ context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.values = make(map[string]inMemoryRedisEntry)
}

func (r *InMemoryRedis) get(key string) (interface{}, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.values[key]
	if !ok {
		return nil, false
	}
	if !e.expiration.IsZero() && time.Now().After(e.expiration) {
		return nil, false
	}
	return e.value, true
}

func (r *InMemoryRedis) set(key string, value interface{}, expiration time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var exp time.Time
	if expiration > 0 {
		exp = time.Now().Add(expiration)
	}
	r.values[key] = inMemoryRedisEntry{value: value, expiration: exp}
}

func (r *InMemoryRedis) TrySetNX(ctx context.Context, key string, value interface{}, expiration time.Duration) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.values[key]; ok {
		if !r.values[key].expiration.IsZero() && time.Now().After(r.values[key].expiration) {
			delete(r.values, key)
		} else {
			return false, nil
		}
	}
	var exp time.Time
	if expiration > 0 {
		exp = time.Now().Add(expiration)
	}
	r.values[key] = inMemoryRedisEntry{value: value, expiration: exp}
	return true, nil
}

func (r *InMemoryRedis) TrySetNXWithTTL(ctx context.Context, key string, value interface{}, expiration time.Duration) (bool, time.Duration, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.values[key]; ok {
		if !r.values[key].expiration.IsZero() && time.Now().After(r.values[key].expiration) {
			delete(r.values, key)
		} else {
			return false, time.Until(r.values[key].expiration), nil
		}
	}
	var exp time.Time
	if expiration > 0 {
		exp = time.Now().Add(expiration)
	}
	r.values[key] = inMemoryRedisEntry{value: value, expiration: exp}
	return true, expiration, nil
}

func (r *InMemoryRedis) ForceCacheDelete(ctx context.Context, key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.values, key)
}

// GetBulk mirrors the Redis MGET contract over the in-memory map.
func (r *InMemoryRedis) GetBulk(ctx context.Context, keys []string) (map[string]interface{}, []string) {
	found := make(map[string]interface{}, len(keys))
	missing := make([]string, 0)
	for _, k := range keys {
		if v, ok := r.Get(ctx, k); ok {
			found[k] = v
			continue
		}
		missing = append(missing, k)
	}
	return found, missing
}

func (r *InMemoryRedis) IncrementBulk(_ context.Context, items []cache.HashIncrement) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, item := range items {
		value, err := decimal.NewFromString(item.Value)
		if err != nil {
			return err
		}
		if r.hashes == nil {
			r.hashes = make(map[string]map[string]decimal.Decimal)
		}
		if r.hashes[item.Key] == nil {
			r.hashes[item.Key] = make(map[string]decimal.Decimal)
		}
		r.hashes[item.Key][item.Field] = r.hashes[item.Key][item.Field].Add(value)
	}
	return nil
}

func (r *InMemoryRedis) SetMaxBulk(_ context.Context, items []cache.MaxScore) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, item := range items {
		if r.maxima == nil {
			r.maxima = make(map[string]map[string]float64)
		}
		if r.maxima[item.Key] == nil {
			r.maxima[item.Key] = make(map[string]float64)
		}
		if current, ok := r.maxima[item.Key][item.Member]; !ok || item.Score > current {
			r.maxima[item.Key][item.Member] = item.Score
		}
	}
	return nil
}

func (r *InMemoryRedis) AddToSetBulk(_ context.Context, items []cache.SetMember) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, item := range items {
		if r.sets == nil {
			r.sets = make(map[string]map[string]struct{})
		}
		if r.sets[item.Key] == nil {
			r.sets[item.Key] = make(map[string]struct{})
		}
		r.sets[item.Key][item.Member] = struct{}{}
	}
	return nil
}

func (r *InMemoryRedis) GetHashBulk(_ context.Context, keys []string) ([]map[string]string, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	hashes := make([]map[string]string, len(keys))
	for i, key := range keys {
		hashes[i] = make(map[string]string, len(r.hashes[key]))
		for field, value := range r.hashes[key] {
			hashes[i][field] = value.String()
		}
	}
	return hashes, nil
}

func (r *InMemoryRedis) GetSortedSetBulk(_ context.Context, keys []string) ([]map[string]float64, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	sets := make([]map[string]float64, len(keys))
	for i, key := range keys {
		sets[i] = make(map[string]float64, len(r.maxima[key]))
		for member, score := range r.maxima[key] {
			sets[i][member] = score
		}
	}
	return sets, nil
}

func (r *InMemoryRedis) SetMembers(_ context.Context, key string) ([]string, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	members := make([]string, 0, len(r.sets[key]))
	for member := range r.sets[key] {
		members = append(members, member)
	}
	return members, nil
}

// HashField returns a field written by IncrementBulk, for assertions.
func (r *InMemoryRedis) HashField(key, field string) decimal.Decimal {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.hashes[key][field]
}

// MaxScore returns a score written by SetMaxBulk, for assertions.
func (r *InMemoryRedis) MaxScore(key, member string) (float64, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	score, ok := r.maxima[key][member]
	return score, ok
}

// SetHas reports whether AddToSetBulk added member to the set at key, for assertions.
func (r *InMemoryRedis) SetHas(key, member string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.sets[key][member]
	return ok
}
