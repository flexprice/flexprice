package middleware

import (
	"context"
	"sync"
	"time"

	domainEnvironment "github.com/flexprice/flexprice/internal/domain/environment"
	"github.com/flexprice/flexprice/internal/types"
)

const environmentTypeCacheTTL = 5 * time.Minute

// environmentTypeCache keeps environment types for telemetry labels so
// API-key requests do not read the environment row on every call, regardless
// of whether the repository cache is enabled.
type environmentTypeCache struct {
	ttl     time.Duration
	entries sync.Map
}

type environmentTypeEntry struct {
	environmentType types.EnvironmentType
	expiresAt       time.Time
}

func newEnvironmentTypeCache(ttl time.Duration) *environmentTypeCache {
	return &environmentTypeCache{ttl: ttl}
}

// lookup returns "" when the type cannot be loaded; it only labels telemetry,
// so a failure must not fail the request.
func (c *environmentTypeCache) lookup(ctx context.Context, environmentRepo domainEnvironment.Repository, tenantID, environmentID string) types.EnvironmentType {
	if c == nil || environmentRepo == nil {
		return ""
	}

	key := tenantID + ":" + environmentID
	if v, ok := c.entries.Load(key); ok {
		if entry, ok := v.(environmentTypeEntry); ok && time.Now().Before(entry.expiresAt) {
			return entry.environmentType
		}
	}

	env, err := environmentRepo.Get(ctx, environmentID)
	if err != nil || env == nil {
		return ""
	}
	c.entries.Store(key, environmentTypeEntry{environmentType: env.Type, expiresAt: time.Now().Add(c.ttl)})
	return env.Type
}
