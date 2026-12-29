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

type Params struct {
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

	FeatureFlags  interfaces.FeatureFlags
	ReminderEmail interfaces.ReminderEmailService
}
