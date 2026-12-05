package testutil

import (
	"context"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/cache"
	"github.com/google/uuid"
)

func NewInMemoryRedisLocker(redis *InMemoryRedis) cache.Locker {
	return &inMemoryRedisLocker{
		redis:  redis,
		values: make(map[string]inMemoryRedisEntry),
	}
}

type inMemoryRedisLocker struct {
	redis  *InMemoryRedis
	mu     sync.Mutex
	values map[string]inMemoryRedisEntry
}

func (r *inMemoryRedisLocker) AcquireLock(ctx context.Context, key string, expiration time.Duration) (cache.Lock, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	// Check if lock exists and is valid
	if entry, ok := r.values[key]; ok {
		// If expired, delete it
		if !entry.expiration.IsZero() && time.Now().After(entry.expiration) {
			delete(r.values, key)
		} else {
			// Lock is held by someone else
			return &inMemoryRedisLock{
				locker:     r,
				key:        key,
				value:      entry.value.(string),
				expiration: entry.expiration,
				success:    false,
			}, nil
		}
	}

	// Create new lock
	token := uuid.NewString()

	var exp time.Time
	if expiration > 0 {
		exp = time.Now().Add(expiration)
	}

	r.values[key] = inMemoryRedisEntry{
		value:      token,
		expiration: exp,
	}

	return &inMemoryRedisLock{
		locker:     r,
		key:        key,
		value:      token,
		expiration: exp,
		success:    true,
	}, nil
}

func (r *inMemoryRedisLocker) AcquireLocks(ctx context.Context, keys []string, ttl time.Duration) ([]cache.Lock, error) {
	locks := make([]cache.Lock, len(keys))
	var firstErr error
	for i, key := range keys {
		lock, err := r.AcquireLock(ctx, key, ttl)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		locks[i] = lock
	}
	return locks, firstErr
}

type inMemoryRedisLock struct {
	locker     *inMemoryRedisLocker
	key        string
	value      string
	expiration time.Time
	success    bool
	released   bool
	mu         sync.Mutex
}

func (l *inMemoryRedisLock) Key() string {
	return l.key
}

func (l *inMemoryRedisLock) Value() string {
	return l.value
}

func (l *inMemoryRedisLock) AcquiredSuccessfully() bool {
	return l.success
}

func (l *inMemoryRedisLock) Release(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.released {
		return nil
	}

	l.released = true
	if l.success && l.locker != nil {
		l.locker.mu.Lock()
		if e, ok := l.locker.values[l.key]; ok && e.value == l.value {
			delete(l.locker.values, l.key)
		}
		l.locker.mu.Unlock()
	}
	return nil
}

func (r *inMemoryRedisLocker) ReleaseKeys(_ context.Context, keys ...string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	for _, key := range keys {
		delete(r.values, key)
	}
	return nil
}
