package collections

import "github.com/flexprice/flexprice/internal/ee/service"

// paramsOf is the collections side of engine params, with the engine services collections calls.
func paramsOf(sp service.ServiceParams) ServiceParams {
	return NewServiceParams(sp, service.NewSettingsService(sp), service.NewEmailNotificationService(sp))
}
