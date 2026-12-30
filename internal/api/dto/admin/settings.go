package admin

import (
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/settings"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

// UpdateTenantConfigRequest changes a tenant's tenant_config setting, as PUT /v1/settings/tenant_config does for the caller's own tenant.
type UpdateTenantConfigRequest struct {
	TenantID string            `json:"tenant_id"`
	Value    TenantConfigValue `json:"value"`
}

// TenantConfigValue holds the limits to change. A limit left out keeps its current value.
type TenantConfigValue struct {
	Production  *int `json:"production"`
	Development *int `json:"development"`
	MaxUsers    *int `json:"max_users"`
}

type TenantConfigResponse struct {
	TenantID    string `json:"tenant_id"`
	Production  int    `json:"production"`
	Development int    `json:"development"`
	MaxUsers    int    `json:"max_users"`
}

func (r *UpdateTenantConfigRequest) Validate() error {
	if r == nil {
		return ierr.NewError("request is required").
			WithHint("Provide a request body").
			Mark(ierr.ErrValidation)
	}

	r.TenantID = strings.TrimSpace(r.TenantID)

	if r.TenantID == "" {
		return ierr.NewError("tenant_id is required").
			WithHint("Provide the id of the tenant whose settings to change").
			Mark(ierr.ErrValidation)
	}

	v := r.Value
	if v.Production == nil && v.Development == nil && v.MaxUsers == nil {
		return ierr.NewError("value is empty").
			WithHint("Set production, development or max_users in value").
			Mark(ierr.ErrValidation)
	}
	if v.Production != nil && *v.Production < 0 {
		return ierr.NewError("production limit cannot be negative").
			WithHint("production must be 0 or more").
			Mark(ierr.ErrValidation)
	}
	if v.Development != nil && *v.Development < 0 {
		return ierr.NewError("development limit cannot be negative").
			WithHint("development must be 0 or more").
			Mark(ierr.ErrValidation)
	}
	if v.MaxUsers != nil && *v.MaxUsers < 1 {
		return ierr.NewError("max_users must be at least 1").
			WithHint("max_users must be 1 or more").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// ToSettingValue returns only the limits the request sets, keyed as tenant_config stores them.
func (r *UpdateTenantConfigRequest) ToSettingValue() map[string]interface{} {
	value := map[string]interface{}{}
	if r == nil {
		return value
	}
	if r.Value.Production != nil {
		value["production"] = *r.Value.Production
	}
	if r.Value.Development != nil {
		value["development"] = *r.Value.Development
	}
	if r.Value.MaxUsers != nil {
		value["max_users"] = *r.Value.MaxUsers
	}
	return value
}

func NewTenantConfigResponse(tenantID string, cfg settings.TenantConfig) *TenantConfigResponse {
	return &TenantConfigResponse{
		TenantID:    tenantID,
		Production:  cfg.Production,
		Development: cfg.Development,
		MaxUsers:    cfg.MaxUsers,
	}
}

// UpdateSettingRequest is a setting's whole value. EnvironmentID is required for settings kept per environment.
// UpdatedAt is the updated_at last read, empty when nothing was stored.
type UpdateSettingRequest struct {
	EnvironmentID string                 `json:"environment_id"`
	Value         map[string]interface{} `json:"value"`
	UpdatedAt     string                 `json:"updated_at"`
}

func (r *UpdateSettingRequest) Validate() error {
	if r == nil || len(r.Value) == 0 {
		return ierr.NewError("value is required").
			WithHint("Provide the setting's value").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// SettingResponse is one setting: its stored value merged over the default, and whether anything is stored.
type SettingResponse struct {
	Key       types.SettingKey       `json:"key"`
	Value     map[string]interface{} `json:"value"`
	IsDefault bool                   `json:"is_default"`
	UpdatedAt string                 `json:"updated_at,omitempty"`
}

// ListSettingsResponse holds the settings of one tenant or environment.
type ListSettingsResponse struct {
	Items []*SettingResponse `json:"items"`
}

// NewSettingResponse treats a setting without an ID as a default: the settings service returns defaults unsaved.
func NewSettingResponse(setting *dto.SettingResponse) *SettingResponse {
	if setting == nil || setting.Setting == nil {
		return nil
	}
	resp := &SettingResponse{Key: setting.Key, Value: setting.Value, IsDefault: setting.ID == ""}
	if !resp.IsDefault {
		resp.UpdatedAt = setting.UpdatedAt.UTC().Format(time.RFC3339Nano)
	}
	return resp
}

func NewListSettingsResponse(found []*dto.SettingResponse) *ListSettingsResponse {
	items := make([]*SettingResponse, 0, len(found))
	for _, setting := range found {
		items = append(items, NewSettingResponse(setting))
	}
	return &ListSettingsResponse{Items: items}
}
