package collections

import "github.com/flexprice/flexprice/internal/ee/service"

// paramsOf is the collections side of engine params, with the engine services collections calls.
func paramsOf(sp service.ServiceParams) Params {
	return Params{
		Config:              sp.Config,
		DB:                  sp.DB,
		CollectionsRepo:     sp.CollectionsRepo,
		InvoiceReminderRepo: sp.InvoiceReminderRepo,
		CustomerRepo:        sp.CustomerRepo,
		EmailLogRepo:        sp.EmailLogRepo,
		TenantRepo:          sp.TenantRepo,
		FeatureFlags:        service.NewSettingsService(sp),
		ReminderEmail:       service.NewEmailNotificationService(sp),
	}
}
