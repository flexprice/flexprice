package collections

import (
	"github.com/flexprice/flexprice/internal/config"
	collectionsdomain "github.com/flexprice/flexprice/internal/domain/collections"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/tenant"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/postgres"
)

// ServiceParams is what the collections services run on.
type ServiceParams struct {
	Config *config.Configuration
	DB     postgres.IClient

	CollectionsRepo     collectionsdomain.CollectionsRepository
	InvoiceReminderRepo collectionsdomain.InvoiceReminderRepository
	CustomerRepo        customer.Repository
	EmailLogRepo        emaillog.Repository
	TenantRepo          tenant.Repository

	FeatureFlags  interfaces.FeatureFlags
	ReminderEmail interfaces.ReminderEmailService
}

// NewServiceParams is what the collections services run on, built from the engine's service.ServiceParams.
func NewServiceParams(p service.ServiceParams, settings service.SettingsService, emails service.EmailNotificationService) ServiceParams {
	return ServiceParams{
		Config:              p.Config,
		DB:                  p.DB,
		CollectionsRepo:     p.CollectionsRepo,
		InvoiceReminderRepo: p.InvoiceReminderRepo,
		CustomerRepo:        p.CustomerRepo,
		EmailLogRepo:        p.EmailLogRepo,
		TenantRepo:          p.TenantRepo,
		FeatureFlags:        settings,
		ReminderEmail:       emails,
	}
}
