package testutil

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/addon"
	"github.com/flexprice/flexprice/internal/domain/addonassociation"
	"github.com/flexprice/flexprice/internal/domain/addonpricesync"
	"github.com/flexprice/flexprice/internal/domain/alert"
	"github.com/flexprice/flexprice/internal/domain/alertlogs"
	"github.com/flexprice/flexprice/internal/domain/alias"
	domainAnalytics "github.com/flexprice/flexprice/internal/domain/analytics"
	"github.com/flexprice/flexprice/internal/domain/auth"
	"github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/domain/billingentity"
	"github.com/flexprice/flexprice/internal/domain/billingterm"
	domainCheckout "github.com/flexprice/flexprice/internal/domain/checkout"
	"github.com/flexprice/flexprice/internal/domain/commitment"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/coupon"
	"github.com/flexprice/flexprice/internal/domain/coupon_application"
	"github.com/flexprice/flexprice/internal/domain/coupon_association"
	"github.com/flexprice/flexprice/internal/domain/creditgrant"
	"github.com/flexprice/flexprice/internal/domain/creditgrantapplication"
	"github.com/flexprice/flexprice/internal/domain/creditnote"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/domain/entitlement"
	"github.com/flexprice/flexprice/internal/domain/entitlementgrant"
	"github.com/flexprice/flexprice/internal/domain/entityintegrationmapping"
	"github.com/flexprice/flexprice/internal/domain/environment"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/feature"
	fxrate "github.com/flexprice/flexprice/internal/domain/fxrate"
	"github.com/flexprice/flexprice/internal/domain/group"
	"github.com/flexprice/flexprice/internal/domain/hostedinvoicetoken"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/meterusagecheckpoint"
	"github.com/flexprice/flexprice/internal/domain/payment"
	"github.com/flexprice/flexprice/internal/domain/plan"
	"github.com/flexprice/flexprice/internal/domain/planpricesync"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/priceunit"
	"github.com/flexprice/flexprice/internal/domain/promise"
	"github.com/flexprice/flexprice/internal/domain/proration"
	"github.com/flexprice/flexprice/internal/domain/refund"
	"github.com/flexprice/flexprice/internal/domain/revenuefact"
	"github.com/flexprice/flexprice/internal/domain/secret"
	domainsb "github.com/flexprice/flexprice/internal/domain/selfbilling"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/suggestion"
	"github.com/flexprice/flexprice/internal/domain/task"
	taxrate "github.com/flexprice/flexprice/internal/domain/tax"
	"github.com/flexprice/flexprice/internal/domain/taxapplied"
	"github.com/flexprice/flexprice/internal/domain/taxassociation"
	"github.com/flexprice/flexprice/internal/domain/tenant"
	"github.com/flexprice/flexprice/internal/domain/usagerecord"
	"github.com/flexprice/flexprice/internal/domain/user"
	"github.com/flexprice/flexprice/internal/domain/wallet"
	"github.com/flexprice/flexprice/internal/domain/workflow"
	"github.com/flexprice/flexprice/internal/integration"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/pdf"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/publisher"
	arrfactRepo "github.com/flexprice/flexprice/internal/repository/arrfact"
	productRepo "github.com/flexprice/flexprice/internal/repository/product"
	"github.com/flexprice/flexprice/internal/security"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
	webhookPublisher "github.com/flexprice/flexprice/internal/webhook/publisher"
	"github.com/stretchr/testify/suite"
)

// Stores holds all the repository interfaces for testing
type Stores struct {
	CreditGrantRepo              creditgrant.Repository
	CreditGrantApplicationRepo   creditgrantapplication.Repository
	SubscriptionRepo             subscription.Repository
	SubscriptionLineItemRepo     subscription.LineItemRepository
	SubscriptionPhaseRepo        subscription.SubscriptionPhaseRepository
	SubscriptionScheduleRepo     subscription.SubscriptionScheduleRepository
	EventRepo                    events.Repository
	PlanRepo                     plan.Repository
	PriceRepo                    price.Repository
	PriceUnitRepo                priceunit.Repository
	MeterRepo                    meter.Repository
	CustomerRepo                 customer.Repository
	InvoiceRepo                  invoice.Repository
	InvoiceLineItemRepo          invoice.LineItemRepository
	WalletRepo                   wallet.Repository
	PaymentRepo                  payment.Repository
	RefundRepo                   refund.Repository
	BankTransactionRepo          banktransaction.Repository
	AliasRepo                    alias.Repository
	AuthRepo                     auth.Repository
	UserRepo                     user.Repository
	TenantRepo                   tenant.Repository
	EnvironmentRepo              environment.Repository
	EntitlementRepo              entitlement.Repository
	EntitlementGrantRepo         entitlementgrant.Repository
	FeatureRepo                  feature.Repository
	TaskRepo                     task.Repository
	SecretRepo                   secret.Repository
	CreditNoteRepo               creditnote.Repository
	CreditNoteLineItemRepo       creditnote.CreditNoteLineItemRepository
	TaxRateRepo                  taxrate.Repository
	FXRateRepo                   fxrate.Repository
	HostedInvoiceTokenRepo       hostedinvoicetoken.Repository
	EmailLogRepo                 emaillog.Repository
	EmailThreadRepo              emailthread.Repository
	SuggestionRepo               suggestion.Repository
	PromiseRepo                  promise.Repository
	TaxAppliedRepo               taxapplied.Repository
	TaxAssociationRepo           taxassociation.Repository
	CouponRepo                   coupon.Repository
	CouponAssociationRepo        coupon_association.Repository
	CouponApplicationRepo        coupon_application.Repository
	AddonRepo                    addon.Repository
	AddonAssociationRepo         addonassociation.Repository
	ConnectionRepo               connection.Repository
	EntityIntegrationMappingRepo entityintegrationmapping.Repository
	SettingsRepo                 settings.Repository
	AlertLogsRepo                alertlogs.Repository
	AlertRepo                    alert.Repository
	GroupRepo                    group.Repository
	MeterUsageRepo               events.MeterUsageRepository
	MeterUsageCheckpointRepo     meterusagecheckpoint.Repository
	PlanPriceSyncRepo            planpricesync.Repository
	AddonPriceSyncRepo           addonpricesync.Repository
	CheckoutSessionRepo          domainCheckout.Repository
	UsageRecordRepo              usagerecord.Repository
	AnalyticsViewRepo            domainAnalytics.Repository
	RevenueFactRepo              revenuefact.Repository
	ARRFactRepo                  arrfactRepo.Repository
	ProductRepo                  productRepo.Repository
	SelfBillingClickHouseRepo    domainsb.ClickHouseRepository
	SelfBillingPostgresRepo      domainsb.PostgresRepository
	CommitmentRepo               commitment.Repository
	BillingTermRepo              billingterm.TermRepository
	BillingInstalmentRepo        billingterm.InstalmentRepository
	BillingEntityRepo            billingentity.Repository

	WorkflowDefinitionRepo workflow.Repository
	WorkflowVersionRepo    workflow.VersionRepository
	WorkflowRunRepo        workflow.RunRepository
}

// BaseServiceTestSuite provides common functionality for all service test suites
type BaseServiceTestSuite struct {
	suite.Suite
	ctx                 context.Context
	stores              Stores
	publisher           publisher.EventPublisher
	webhookPublisher    webhookPublisher.WebhookPublisher
	db                  postgres.IClient
	inMemoryCache       cache.InMemoryCache
	redisCache          cache.RedisCache
	locker              cache.Locker
	logger              *logger.Logger
	config              *config.Configuration
	now                 time.Time
	pdfGenerator        pdf.Generator
	prorationCalculator proration.Calculator
	integrationFactory  *integration.Factory
}

// SetupSuite is called once before running the tests in the suite
func (s *BaseServiceTestSuite) SetupSuite() {
	// Initialize validator
	validator.NewValidator()

	// Initialize logger with test config
	cfg := &config.Configuration{
		Logging: config.LoggingConfig{
			Level: types.LogLevelInfo,
		},
		Secrets: config.SecretsConfig{
			EncryptionKey: "test-encryption-key-for-unit-tests-only",
		},
		Onboarding: config.OnboardingConfig{
			DefaultTenantName: "Flexprice",
		},
	}
	var err error
	s.config = cfg
	s.logger, err = logger.NewLogger(cfg)
	if err != nil {
		s.T().Fatalf("failed to create logger: %v", err)
	}
}

func (s *BaseServiceTestSuite) setupDependencies() {
	s.now = time.Now().UTC()
	s.prorationCalculator = proration.NewCalculator(s.logger)
	s.pdfGenerator = NewMockPDFGenerator(s.logger)
	eventStore := s.stores.EventRepo.(*InMemoryEventStore)
	s.publisher = NewInMemoryEventPublisher(eventStore)
	s.webhookPublisher = NewInMemoryWebhookPublisher()

	// Initialize encryption service
	encryptionService, err := security.NewEncryptionService(s.config, s.logger)
	if err != nil {
		s.T().Fatalf("failed to create encryption service: %v", err)
	}

	// Initialize integration factory (nil TemporalService is fine for tests — Paddle resync
	// guards against it and skips gracefully).
	s.integrationFactory = integration.NewFactory(
		s.config,
		s.logger,
		s.stores.ConnectionRepo,
		s.stores.CustomerRepo,
		s.stores.SubscriptionRepo,
		s.stores.PlanRepo,
		s.stores.InvoiceRepo,
		s.stores.PaymentRepo,
		nil, // paymentMethodRepo — not needed in unit tests
		s.stores.PriceRepo,
		s.stores.EntityIntegrationMappingRepo,
		s.stores.MeterRepo,
		s.stores.FeatureRepo,
		encryptionService,
		nil, // TemporalService — not needed in unit tests
		NewInMemoryRedisLocker(nil),
		s.stores.SettingsRepo,
		s.stores.TaxAppliedRepo,
	)
}

// SetupTest is called before each test
func (s *BaseServiceTestSuite) SetupTest() {
	s.setupContext()
	s.setupStores()
	s.setupDependencies()
}

// TearDownTest is called after each test
func (s *BaseServiceTestSuite) TearDownTest() {
	s.clearStores()
}

func (s *BaseServiceTestSuite) setupContext() {
	s.ctx = context.Background()
	s.ctx = context.WithValue(s.ctx, types.CtxTenantID, types.DefaultTenantID)
	s.ctx = context.WithValue(s.ctx, types.CtxUserID, types.DefaultUserID)
	s.ctx = context.WithValue(s.ctx, types.CtxRequestID, types.GenerateUUID())
}

func (s *BaseServiceTestSuite) setupStores() {
	subStore := NewInMemorySubscriptionStore()
	lineItemStore := NewInMemorySubscriptionLineItemStore()
	subStore.SetLineItemStore(lineItemStore)
	invLineItemStore := NewInMemoryInvoiceLineItemStore()
	invoiceStore := NewInMemoryInvoiceStore()
	invoiceStore.SetLineItemStore(invLineItemStore)
	subStore.SetInvoiceStore(invoiceStore)
	customerStore := NewInMemoryCustomerStore()
	subStore.SetCustomerStore(customerStore)
	settingsStore := NewInMemorySettingsStore()
	subStore.SetSettingsStore(settingsStore)
	priceStore := NewInMemoryPriceStore()
	lineItemStore.prices = priceStore
	lineItemStore.subscriptions = subStore
	planPriceSyncStore := NewInMemoryPlanPriceSyncStore(priceStore, subStore, lineItemStore)
	addonAssociationStore := subStore.addonAssociations
	addonPriceSyncStore := NewInMemoryAddonPriceSyncStore(priceStore, subStore, lineItemStore, addonAssociationStore)
	couponStore, emailLogStore := NewInMemoryCouponStore(), NewInMemoryEmailLogStore()
	emailThreadStore := NewInMemoryEmailThreadStore(emailLogStore)
	tenantStore := NewInMemoryTenantStore()
	selfBillingStore := NewInMemorySelfBillingStore(tenantStore)
	paymentStore := NewInMemoryPaymentStore()
	bankTransactionStore := NewInMemoryBankTransactionStore(customerStore, invoiceStore)
	s.stores = Stores{
		SubscriptionRepo:             subStore,
		SubscriptionLineItemRepo:     lineItemStore,
		SubscriptionPhaseRepo:        NewInMemorySubscriptionPhaseStore(),
		SubscriptionScheduleRepo:     NewInMemorySubscriptionScheduleStore(),
		EventRepo:                    NewInMemoryEventStore(),
		PlanRepo:                     NewInMemoryPlanStore(),
		PriceRepo:                    priceStore,
		PriceUnitRepo:                NewInMemoryPriceUnitStore(),
		MeterRepo:                    NewInMemoryMeterStore(),
		CustomerRepo:                 customerStore,
		InvoiceRepo:                  invoiceStore,
		InvoiceLineItemRepo:          invLineItemStore,
		WalletRepo:                   NewInMemoryWalletStore(),
		PaymentRepo:                  paymentStore,
		RefundRepo:                   NewInMemoryRefundStore(),
		BankTransactionRepo:          bankTransactionStore,
		AliasRepo:                    NewInMemoryAliasStore(),
		AuthRepo:                     NewInMemoryAuthRepository(),
		UserRepo:                     NewInMemoryUserStore(),
		TenantRepo:                   tenantStore,
		EnvironmentRepo:              NewInMemoryEnvironmentStore(),
		EntitlementRepo:              subStore.entitlements,
		EntitlementGrantRepo:         NewInMemoryEntitlementGrantStore(),
		FeatureRepo:                  NewInMemoryFeatureStore(),
		TaskRepo:                     NewInMemoryTaskStore(),
		SecretRepo:                   NewInMemorySecretStore(),
		CreditGrantRepo:              NewInMemoryCreditGrantStore(),
		CreditGrantApplicationRepo:   NewInMemoryCreditGrantApplicationStore(),
		CreditNoteRepo:               NewInMemoryCreditNoteStore(),
		CreditNoteLineItemRepo:       NewInMemoryCreditNoteLineItemStore(),
		TaxRateRepo:                  NewInMemoryTaxRateStore(),
		FXRateRepo:                   NewInMemoryFXRateStore(),
		HostedInvoiceTokenRepo:       NewInMemoryHostedInvoiceTokenStore(),
		EmailLogRepo:                 emailLogStore,
		EmailThreadRepo:              emailThreadStore,
		SuggestionRepo:               NewInMemorySuggestionStore(emailLogStore, emailThreadStore),
		PromiseRepo:                  NewInMemoryPromiseStore(),
		TaxAppliedRepo:               NewInMemoryTaxAppliedStore(),
		TaxAssociationRepo:           NewInMemoryTaxAssociationStore(),
		CouponRepo:                   couponStore,
		CouponAssociationRepo:        NewInMemoryCouponAssociationStore(couponStore),
		CouponApplicationRepo:        NewInMemoryCouponApplicationStore(),
		AddonRepo:                    NewInMemoryAddonStore(),
		AddonAssociationRepo:         addonAssociationStore,
		ConnectionRepo:               NewInMemoryConnectionStore(),
		EntityIntegrationMappingRepo: NewInMemoryEntityIntegrationMappingStore(),
		SettingsRepo:                 settingsStore,
		AlertLogsRepo:                NewInMemoryAlertLogsStore(),
		AlertRepo:                    NewInMemoryAlertSettingsStore(),
		GroupRepo:                    NewInMemoryGroupStore(),
		MeterUsageRepo:               NewInMemoryMeterUsageStore(),
		MeterUsageCheckpointRepo:     NewInMemoryMeterUsageCheckpointStore(),
		PlanPriceSyncRepo:            planPriceSyncStore,
		AddonPriceSyncRepo:           addonPriceSyncStore,
		CheckoutSessionRepo:          NewInMemoryCheckoutSessionStore(),
		UsageRecordRepo:              NewInMemoryUsageRecordStore(),
		AnalyticsViewRepo:            NewInMemoryAnalyticsViewStore(),
		RevenueFactRepo:              NewInMemoryRevenueFactStore(),
		ARRFactRepo:                  NewInMemoryARRFactStore(),
		ProductRepo:                  NewInMemoryProductStore(),
		SelfBillingClickHouseRepo:    selfBillingStore,
		SelfBillingPostgresRepo:      selfBillingStore,
		CommitmentRepo:               NewInMemoryCommitmentStore(),
		BillingTermRepo:              NewInMemoryBillingTermStore(),
		BillingInstalmentRepo:        NewInMemoryBillingInstalmentStore(),
		BillingEntityRepo:            NewInMemoryBillingEntityStore(),
		WorkflowDefinitionRepo:       NewInMemoryWorkflowDefinitionStore(),
		WorkflowVersionRepo:          NewInMemoryWorkflowDefinitionVersionStore(),
		WorkflowRunRepo:              NewInMemoryWorkflowRunStore(),
	}

	// Cache stores
	s.inMemoryCache = cache.NewInMemoryCache()
	s.redisCache = NewInMemoryRedis()
	// Fresh locker per test — the in-memory locker keeps its own state map, so
	// rebuilding it here keeps lock state from leaking across tests.
	s.locker = NewInMemoryRedisLocker(s.redisCache.(*InMemoryRedis))

	s.db = NewMockPostgresClient(s.logger)
	s.pdfGenerator = NewMockPDFGenerator(s.logger)
	eventStore := s.stores.EventRepo.(*InMemoryEventStore)
	s.publisher = NewInMemoryEventPublisher(eventStore)
	s.webhookPublisher = NewInMemoryWebhookPublisher()
}

func (s *BaseServiceTestSuite) clearStores() {
	s.stores.SubscriptionRepo.(*InMemorySubscriptionStore).Clear()
	s.stores.EventRepo.(*InMemoryEventStore).Clear()
	s.stores.PlanRepo.(*InMemoryPlanStore).Clear()
	s.stores.PriceRepo.(*InMemoryPriceStore).Clear()
	s.stores.PriceUnitRepo.(*InMemoryPriceUnitStore).Clear()
	s.stores.MeterRepo.(*InMemoryMeterStore).Clear()
	s.stores.CustomerRepo.(*InMemoryCustomerStore).Clear()
	s.stores.InvoiceRepo.(*InMemoryInvoiceStore).Clear()
	s.stores.InvoiceLineItemRepo.(*InMemoryInvoiceLineItemStore).Clear()
	s.stores.WalletRepo.(*InMemoryWalletStore).Clear()
	s.stores.PaymentRepo.(*InMemoryPaymentStore).Clear()
	s.stores.RefundRepo.(*InMemoryRefundStore).Clear()
	s.stores.BankTransactionRepo.(*InMemoryBankTransactionStore).Clear()
	s.stores.AliasRepo.(*InMemoryAliasStore).Clear()
	s.stores.AuthRepo.(*InMemoryAuthRepository).Clear()
	s.stores.UserRepo.(*InMemoryUserStore).Clear()
	s.stores.TenantRepo.(*InMemoryTenantStore).Clear()
	s.stores.EnvironmentRepo.(*InMemoryEnvironmentStore).Clear()
	s.stores.EntitlementRepo.(*InMemoryEntitlementStore).Clear()
	s.stores.EntitlementGrantRepo.(*InMemoryEntitlementGrantStore).Clear()
	s.stores.FeatureRepo.(*InMemoryFeatureStore).Clear()
	s.stores.TaskRepo.(*InMemoryTaskStore).Clear()
	s.stores.SecretRepo.(*InMemorySecretStore).Clear()
	s.stores.CreditGrantRepo.(*InMemoryCreditGrantStore).Clear()
	s.stores.CreditGrantApplicationRepo.(*InMemoryCreditGrantApplicationStore).Clear()
	s.stores.CreditNoteRepo.(*InMemoryCreditNoteStore).Clear()
	s.stores.CreditNoteLineItemRepo.(*InMemoryCreditNoteLineItemStore).Clear()
	s.stores.ConnectionRepo.(*InMemoryConnectionStore).Clear()
	s.stores.EntityIntegrationMappingRepo.(*InMemoryEntityIntegrationMappingStore).Clear()
	s.stores.TaxRateRepo.(*InMemoryTaxRateStore).Clear()
	s.stores.FXRateRepo.(*InMemoryFXRateStore).Clear()
	s.stores.HostedInvoiceTokenRepo.(*InMemoryHostedInvoiceTokenStore).Clear()
	s.stores.EmailLogRepo.(*InMemoryEmailLogStore).Clear()
	s.stores.EmailThreadRepo.(*InMemoryEmailThreadStore).Clear()
	s.stores.SuggestionRepo = NewInMemorySuggestionStore(s.stores.EmailLogRepo.(*InMemoryEmailLogStore), s.stores.EmailThreadRepo.(*InMemoryEmailThreadStore))
	s.stores.PromiseRepo = NewInMemoryPromiseStore()
	s.stores.TaxAppliedRepo.(*InMemoryTaxAppliedStore).Clear()
	s.stores.TaxAssociationRepo.(*InMemoryTaxAssociationStore).Clear()
	s.stores.CouponRepo.(*InMemoryCouponStore).Clear()
	s.stores.CouponAssociationRepo.(*InMemoryCouponAssociationStore).Clear()
	s.stores.CouponApplicationRepo.(*InMemoryCouponApplicationStore).Clear()
	s.stores.AddonRepo.(*InMemoryAddonStore).Clear()
	s.stores.AddonAssociationRepo.(*InMemoryAddonAssociationStore).Clear()
	s.stores.SettingsRepo.(*InMemorySettingsStore).Clear()
	s.stores.SubscriptionLineItemRepo.(*InMemorySubscriptionLineItemStore).Clear()
	s.stores.SubscriptionPhaseRepo.(*InMemorySubscriptionPhaseStore).Clear()
	s.stores.AlertLogsRepo.(*InMemoryAlertLogsStore).Clear()
	s.stores.AlertRepo.(*InMemoryAlertSettingsStore).Clear()
	s.stores.GroupRepo.(*InMemoryGroupStore).Clear()
	s.stores.MeterUsageRepo.(*InMemoryMeterUsageStore).Clear()
	s.stores.MeterUsageCheckpointRepo.(*InMemoryMeterUsageCheckpointStore).Clear()
	s.stores.PlanPriceSyncRepo.(*InMemoryPlanPriceSyncStore).Clear()
	s.stores.AddonPriceSyncRepo.(*InMemoryAddonPriceSyncStore).Clear()
	s.stores.CheckoutSessionRepo.(*InMemoryCheckoutSessionStore).Clear()
	s.stores.UsageRecordRepo.(*InMemoryUsageRecordStore).Clear()
	s.stores.AnalyticsViewRepo.(*InMemoryAnalyticsViewStore).Clear()
	s.stores.RevenueFactRepo.(*InMemoryRevenueFactStore).Clear()
	s.stores.ARRFactRepo.(*InMemoryARRFactStore).Clear()
	s.stores.ProductRepo.(*InMemoryProductStore).Clear()
	s.stores.SelfBillingClickHouseRepo.(*InMemorySelfBillingStore).Clear()
	s.stores.CommitmentRepo.(*InMemoryCommitmentStore).Clear()
	s.stores.BillingTermRepo.(*InMemoryBillingTermStore).Clear()
	s.stores.BillingInstalmentRepo.(*InMemoryBillingInstalmentStore).Clear()
	s.stores.BillingEntityRepo.(*InMemoryBillingEntityStore).Clear()
	s.stores.WorkflowDefinitionRepo.(*InMemoryWorkflowDefinitionStore).Clear()
	s.stores.WorkflowVersionRepo.(*InMemoryWorkflowDefinitionVersionStore).Clear()
	s.stores.WorkflowRunRepo.(*InMemoryWorkflowRunStore).Clear()
}

func (s *BaseServiceTestSuite) ClearStores() {
	s.clearStores()
}

// GetContext returns the test context
func (s *BaseServiceTestSuite) GetContext() context.Context {
	return s.ctx
}

// WithEnvironment scopes the suite context to an environment, for suites whose
// code paths require both tenant and environment ids (call from SetupTest).
func (s *BaseServiceTestSuite) WithEnvironment(environmentID string) {
	s.ctx = context.WithValue(s.ctx, types.CtxEnvironmentID, environmentID)
}

// GetConfig returns the test configuration
func (s *BaseServiceTestSuite) GetConfig() *config.Configuration {
	return s.config
}

// GetStores returns all test repositories
func (s *BaseServiceTestSuite) GetStores() Stores {
	return s.stores
}

// GetPublisher returns the test event publisher
func (s *BaseServiceTestSuite) GetPublisher() publisher.EventPublisher {
	return s.publisher
}

// GetWebhookPublisher returns the test webhook publisher
func (s *BaseServiceTestSuite) GetWebhookPublisher() webhookPublisher.WebhookPublisher {
	return s.webhookPublisher
}

// GetInMemoryCache returns the test in-memory cache
func (s *BaseServiceTestSuite) GetInMemoryCache() cache.InMemoryCache {
	return s.inMemoryCache
}

// GetRedisCache returns the test Redis cache
func (s *BaseServiceTestSuite) GetRedisCache() cache.RedisCache {
	return s.redisCache
}

// GetLocker returns the test distributed locker (in-memory, SetNX + TTL).
func (s *BaseServiceTestSuite) GetLocker() cache.Locker {
	return s.locker
}

// GetPublishedWebhooks returns the webhook events captured by the in-memory
// webhook publisher this suite injects. Empty if the publisher was replaced.
func (s *BaseServiceTestSuite) GetPublishedWebhooks() []*types.WebhookEvent {
	if p, ok := s.webhookPublisher.(*InMemoryWebhookPublisher); ok {
		return p.Events()
	}
	return nil
}

// GetDB returns the test database client
func (s *BaseServiceTestSuite) GetDB() postgres.IClient {
	return s.db
}

// GetPDFGenerator returns the test PDF generator
func (s *BaseServiceTestSuite) GetPDFGenerator() pdf.Generator {
	return s.pdfGenerator
}

// GetLogger returns the test logger
func (s *BaseServiceTestSuite) GetLogger() *logger.Logger {
	return s.logger
}

// GetNow returns the current test time
func (s *BaseServiceTestSuite) GetNow() time.Time {
	return s.now.UTC()
}

// GetUUID returns a new UUID string
func (s *BaseServiceTestSuite) GetUUID() string {
	return types.GenerateUUID()
}

func (s *BaseServiceTestSuite) GetCalculator() proration.Calculator {
	return s.prorationCalculator
}

// GetIntegrationFactory returns the test integration factory
func (s *BaseServiceTestSuite) GetIntegrationFactory() *integration.Factory {
	return s.integrationFactory
}
