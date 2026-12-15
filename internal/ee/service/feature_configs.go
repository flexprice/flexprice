package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/settings"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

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
