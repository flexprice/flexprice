package settings

import (
	"context"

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
	ListByEnvironment(ctx context.Context) ([]*Setting, error)

	// Config operations
	ListAllTenantEnvSettingsByKey(ctx context.Context, key types.SettingKey) ([]*types.TenantEnvConfig, error)
}

// GetRevenueRecognitionConfig reads past the cache: a rebuild started by a settings change runs on another process,
// whose cached copy can be two minutes old.
func GetRevenueRecognitionConfig(ctx context.Context, repo Repository) (types.RevenueRecognitionConfig, error) {
	var cfg types.RevenueRecognitionConfig
	if repo == nil {
		return cfg, nil
	}
	setting, err := repo.GetByKeyUncached(ctx, types.GetEnvironmentID(ctx), types.SettingKeyRevenueRecognitionConfig)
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
