package collections

import (
	"github.com/flexprice/flexprice/internal/config"
	collectionsdomain "github.com/flexprice/flexprice/internal/domain/collections"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/tenant"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/postgres"
)

// Params is what the collections services run on.
type Params struct {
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
