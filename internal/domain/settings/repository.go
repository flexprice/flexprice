package settings

import (
	"context"
	"sort"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
)

// Repository defines the interface for settings persistence operations
type Repository interface {
	// Core operations
	Create(ctx context.Context, setting *Setting) error
	Get(ctx context.Context, id string) (*Setting, error)
	Update(ctx context.Context, setting *Setting) error
	Delete(ctx context.Context, id string) error

	// Operations by key
	GetByKey(ctx context.Context, key types.SettingKey) (*Setting, error)
	// GetByKeyUncached reads one environment's setting from the database, never the cache; inside a transaction it reads that transaction.
	GetByKeyUncached(ctx context.Context, environmentID string, key types.SettingKey) (*Setting, error)
	GetTenantLevelSettingByKey(ctx context.Context, key types.SettingKey) (*Setting, error)
	DeleteByKey(ctx context.Context, key types.SettingKey) error
	DeleteTenantLevelSettingByKey(ctx context.Context, key types.SettingKey) error

	// Config operations
	// ListEnvironmentsWithSetting discovers IDs for a maintenance sweep. All follow-up work must be scoped to each returned environment.
	ListEnvironmentsWithSetting(ctx context.Context, key types.SettingKey) ([]types.TenantEnvironment, error)
	ListAllTenantEnvSettingsByKey(ctx context.Context, key types.SettingKey) ([]*types.TenantEnvConfig, error)
}

func GetRevenueRecognitionConfig(ctx context.Context, repo Repository) (types.RevenueRecognitionConfig, error) {
	var cfg types.RevenueRecognitionConfig
	if repo == nil {
		return cfg, nil
	}
	setting, err := repo.GetByKey(ctx, types.SettingKeyRevenueRecognitionConfig)
	if err != nil {
		if ierr.IsNotFound(err) {
			return cfg, nil
		}
		return cfg, err
	}
	if setting == nil {
		return cfg, nil
	}
	return utils.ToStruct[types.RevenueRecognitionConfig](setting.Value)
}

// RevenueRecognitionEnvironments is every environment with revenue recognition on, ordered by tenant and environment;
// a tenant or environment ID keeps only its own.
func RevenueRecognitionEnvironments(ctx context.Context, repo Repository, tenantID, environmentID string) ([]*types.TenantEnvConfig, error) {
	configs, err := repo.ListAllTenantEnvSettingsByKey(ctx, types.SettingKeyRevenueRecognitionConfig)
	if err != nil {
		return nil, err
	}

	var envs []*types.TenantEnvConfig
	for _, c := range configs {
		if c.TenantID == "" || c.EnvironmentID == "" {
			continue
		}
		if (tenantID != "" && c.TenantID != tenantID) || (environmentID != "" && c.EnvironmentID != environmentID) {
			continue
		}
		cfg, err := utils.ToStruct[types.RevenueRecognitionConfig](c.Config)
		if err == nil && cfg.Enabled {
			envs = append(envs, c)
		}
	}
	sort.Slice(envs, func(i, j int) bool {
		return envs[i].TenantID+envs[i].EnvironmentID < envs[j].TenantID+envs[j].EnvironmentID
	})
	return envs, nil
}
