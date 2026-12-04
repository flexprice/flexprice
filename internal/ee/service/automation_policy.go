package service

import (
	"context"
	"github.com/flexprice/flexprice/internal/types"
)

func automationPolicyContext(ctx context.Context, params ServiceParams) (context.Context, error) {
	cfg, err := GetSetting[types.PlaybooksConfig](NewSettingsService(params).(*settingsService), ctx, types.SettingKeyPlaybooksConfig)
	if err != nil {
		return ctx, err
	}
	if err := cfg.Validate(); err != nil {
		return ctx, err
	}
	return types.WithPlaybooksConfig(ctx, cfg), nil
}
