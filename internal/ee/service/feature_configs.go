package service

import (
	"context"
	"sort"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/settings"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

const environmentPageSize = 50

func (s *settingsService) IsFeatureEnabled(ctx context.Context, flag types.FeatureFlag) (bool, error) {
	if err := flag.Validate(); err != nil {
		return false, err
	}

	setting, err := s.fetchSetting(ctx, flag.SettingKey())
	if ierr.IsNotFound(err) {
		return s.Config.FeatureConfigs.IsEnabled(flag), nil
	}
	if err != nil {
		return false, err
	}

	enabled, found := setting.Value["enabled"].(bool)
	if !found {
		return s.Config.FeatureConfigs.IsEnabled(flag), nil
	}
	return enabled, nil
}

// ListEnabledEnvironments is every (tenant, environment) the flag is on for: the environment's setting wins,
// otherwise the global switch.
func (s *settingsService) ListEnabledEnvironments(ctx context.Context, flag types.FeatureFlag) ([]types.TenantEnvironment, error) {
	configs, err := s.SettingsRepo.ListAllTenantEnvSettingsByKey(ctx, flag.SettingKey())
	if err != nil {
		return nil, err
	}

	var enabled []types.TenantEnvironment
	disabled := make(map[types.TenantEnvironment]bool)
	for _, c := range configs {
		if c == nil || c.EnvironmentID == "" {
			continue
		}
		on, found := c.Config["enabled"].(bool)
		if !found {
			continue
		}
		target := types.TenantEnvironment{TenantID: c.TenantID, EnvironmentID: c.EnvironmentID}
		if on {
			enabled = append(enabled, target)
		} else {
			disabled[target] = true
		}
	}
	if s.Config == nil || !s.Config.FeatureConfigs.IsEnabled(flag) {
		sort.Slice(enabled, func(i, j int) bool {
			return enabled[i].TenantID+enabled[i].EnvironmentID < enabled[j].TenantID+enabled[j].EnvironmentID
		})
		return enabled, nil
	}

	tenantIDs, err := s.TenantRepo.ListIDs(ctx)
	if err != nil {
		return nil, err
	}

	var all []types.TenantEnvironment
	for _, tenantID := range tenantIDs {
		envs, err := s.listTenantEnvironments(ctx, tenantID, disabled)
		if err != nil {
			return nil, err
		}
		all = append(all, envs...)
	}
	return all, nil
}

func (s *settingsService) listTenantEnvironments(ctx context.Context, tenantID string, disabled map[types.TenantEnvironment]bool) ([]types.TenantEnvironment, error) {
	tenantCtx := types.SetTenantID(ctx, tenantID)
	var out []types.TenantEnvironment
	for offset := 0; ; offset += environmentPageSize {
		envs, err := s.EnvironmentRepo.List(tenantCtx, types.Filter{Limit: environmentPageSize, Offset: offset})
		if err != nil {
			return nil, err
		}
		for _, env := range envs {
			if env == nil {
				continue
			}
			target := types.TenantEnvironment{TenantID: tenantID, EnvironmentID: env.ID}
			if disabled[target] {
				continue
			}
			out = append(out, target)
		}
		if len(envs) < environmentPageSize {
			break
		}
	}
	return out, nil
}

func (s *settingsService) getFeatureConfigs(ctx context.Context) (*dto.SettingResponse, error) {
	storedSettings, err := s.SettingsRepo.ListByEnvironment(ctx)
	if err != nil {
		return nil, err
	}

	featureConfigs := make(map[string]interface{})
	for _, flag := range types.AllFeatureFlags() {
		featureConfigs[string(flag)] = types.FeatureConfig{Enabled: s.Config.FeatureConfigs.IsEnabled(flag)}
	}

	for _, setting := range storedSettings {
		flag, isFeatureSetting := types.FeatureFlagForSetting(setting.Key)
		if !isFeatureSetting {
			continue
		}
		enabled, found := setting.Value["enabled"].(bool)
		if !found {
			continue
		}
		featureConfigs[string(flag)] = types.FeatureConfig{Enabled: enabled}
	}

	return dto.NewSettingResponse(&settings.Setting{
		Key:   types.SettingKeyFeatureConfigs,
		Value: featureConfigs,
	}), nil
}
