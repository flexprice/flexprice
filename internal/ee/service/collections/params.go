package collections

import (
	"github.com/flexprice/flexprice/internal/config"
	collectionsdomain "github.com/flexprice/flexprice/internal/domain/collections"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/tenant"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/security"
)

type ServiceParams struct {
	Logger            *logger.Logger
	Config            *config.Configuration
	DB                postgres.IClient
	EncryptionService security.EncryptionService
	Mailboxes         service.MailboxService

	CollectionsRepo     collectionsdomain.CollectionsRepository
	InvoiceReminderRepo collectionsdomain.InvoiceReminderRepository
	ConnectionRepo      connection.Repository
	CustomerRepo        customer.Repository
	EmailLogRepo        emaillog.Repository
	EmailThreadRepo     emailthread.Repository
	InvoiceRepo         invoice.Repository
	TenantRepo          tenant.Repository

	FeatureFlags    interfaces.FeatureFlags
	ReminderEmail   interfaces.ReminderEmailService
	BillingEntities interfaces.BillingEntityScope
}

// NewServiceParams is what the collections services run on, built from the engine's service.ServiceParams.
func NewServiceParams(p service.ServiceParams, settings service.SettingsService, emails service.EmailNotificationService) ServiceParams {
	return ServiceParams{
		Logger:              p.Logger,
		Config:              p.Config,
		DB:                  p.DB,
		EncryptionService:   p.EncryptionService,
		Mailboxes:           service.NewMailboxService(p),
		CollectionsRepo:     p.CollectionsRepo,
		InvoiceReminderRepo: p.InvoiceReminderRepo,
		ConnectionRepo:      p.ConnectionRepo,
		CustomerRepo:        p.CustomerRepo,
		EmailLogRepo:        p.EmailLogRepo,
		EmailThreadRepo:     p.EmailThreadRepo,
		InvoiceRepo:         p.InvoiceRepo,
		TenantRepo:          p.TenantRepo,
		FeatureFlags:        settings,
		ReminderEmail:       emails,
		BillingEntities:     service.NewBillingEntityService(p),
	}
}
