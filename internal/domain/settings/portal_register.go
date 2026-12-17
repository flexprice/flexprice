package settings

import (
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
)

func init() {
	types.RegisterCustomerPortalSetting(
		func() (map[string]interface{}, error) {
			return utils.ToMap(DefaultCustomerPortalConfig())
		},
		func(value map[string]interface{}) error {
			cfg, err := utils.ToStruct[CustomerPortalConfig](value)
			if err != nil {
				return err
			}
			return cfg.Validate()
		},
	)
}
