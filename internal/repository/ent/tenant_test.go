package ent

import (
	"context"
	"testing"

	"github.com/flexprice/flexprice/internal/cache"
	domainTenant "github.com/flexprice/flexprice/internal/domain/tenant"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTenantCache_InvalidatesAcrossEnvironments(t *testing.T) {
	repo := &tenantRepository{
		inMemoryCache: cache.NewInMemoryCache(),
		redisCache:    cache.NewRedisCache(),
	}

	ctxEnv := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_1"), "env_prod")
	ctxNoEnv := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_1"), "")

	repo.SetCache(ctxEnv, &domainTenant.Tenant{
		ID:             "tenant_1",
		Name:           "Acme",
		InternalStatus: types.TenantInternalStatusActive,
	})

	cached := repo.GetCache(ctxNoEnv, "tenant_1")
	require.NotNil(t, cached)
	assert.Equal(t, types.TenantInternalStatusActive, cached.InternalStatus)

	repo.DeleteCache(ctxNoEnv, "tenant_1")
	assert.Nil(t, repo.GetCache(ctxEnv, "tenant_1"))
}
