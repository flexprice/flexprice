package types

// Portal setting hooks let domain/settings own CustomerPortalConfig without
// types importing domain (defaults + ValidateSettingValue stay in types).

type portalSettingDefaultFunc func() (map[string]interface{}, error)
type portalSettingValidateFunc func(map[string]interface{}) error

var (
	portalSettingDefault  portalSettingDefaultFunc
	portalSettingValidate portalSettingValidateFunc
)

// RegisterCustomerPortalSetting wires the portal config default and validator
// from domain/settings. Call once from that package's init.
func RegisterCustomerPortalSetting(defaultFn portalSettingDefaultFunc, validateFn portalSettingValidateFunc) {
	portalSettingDefault = defaultFn
	portalSettingValidate = validateFn
}
