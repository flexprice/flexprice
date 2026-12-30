package api

import (
	"context"
	"net/url"

	"github.com/gin-gonic/gin"

	"github.com/flexprice/flexprice/docs/swagger"
	v1 "github.com/flexprice/flexprice/internal/api/v1"
	"github.com/flexprice/flexprice/internal/config"
	domainEnvironment "github.com/flexprice/flexprice/internal/domain/environment"
	domainIncomingWebhookEvent "github.com/flexprice/flexprice/internal/domain/incomingwebhookevent"
	domainUser "github.com/flexprice/flexprice/internal/domain/user"
	"github.com/flexprice/flexprice/internal/ee/auth/saml"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/playbook"
	"github.com/flexprice/flexprice/internal/rbac"
	"github.com/flexprice/flexprice/internal/rest/middleware"
	"github.com/flexprice/flexprice/internal/types"
)

type Handlers struct {
	Events                   *v1.EventsHandler
	Meter                    *v1.MeterHandler
	Auth                     *v1.AuthHandler
	User                     *v1.UserHandler
	Environment              *v1.EnvironmentHandler
	Health                   *v1.HealthHandler
	Price                    *v1.PriceHandler
	PriceUnit                *v1.PriceUnitHandler
	Customer                 *v1.CustomerHandler
	Connection               *v1.ConnectionHandler
	Marketplace              *v1.MarketplaceHandler
	UsageRecord              *v1.UsageRecordHandler
	Plan                     *v1.PlanHandler
	Subscription             *v1.SubscriptionHandler
	SubscriptionPause        *v1.SubscriptionPauseHandler
	SubscriptionChange       *v1.SubscriptionChangeHandler
	SubscriptionModification *v1.SubscriptionModificationHandler
	InvoiceModification      *v1.InvoiceModificationHandler
	SubscriptionSchedule     *v1.SubscriptionScheduleHandler
	Wallet                   *v1.WalletHandler
	Tenant                   *v1.TenantHandler
	Invoice                  *v1.InvoiceHandler
	Feature                  *v1.FeatureHandler
	Activity                 *v1.ActivityHandler
	Collections              *v1.CollectionsHandler
	Reminders                *v1.ReminderHandler
	Playbooks                *v1.PlaybookHandler
	Entitlement              *v1.EntitlementHandler
	CreditGrant              *v1.CreditGrantHandler
	Payment                  *v1.PaymentHandler
	BankTransaction          *v1.BankTransactionHandler
	Task                     *v1.TaskHandler
	Secret                   *v1.SecretHandler
	Costsheet                *v1.CostsheetHandler
	RevenueAnalytics         *v1.RevenueAnalyticsHandler
	CreditNote               *v1.CreditNoteHandler
	Refund                   *v1.RefundHandler
	Tax                      *v1.TaxHandler
	FXRate                   *v1.FXRateHandler
	BillingEntity            *v1.BillingEntityHandler
	Coupon                   *v1.CouponHandler
	Commitment               *v1.CommitmentHandler
	Webhook                  *v1.WebhookHandler
	Addon                    *v1.AddonHandler
	Product                  *v1.ProductHandler
	Contract                 *v1.ContractHandler
	PerformanceObligation    *v1.PerformanceObligationHandler
	AccountingPeriod         *v1.AccountingPeriodHandler
	JournalEntry             *v1.JournalEntryHandler
	RevenueReport            *v1.RevenueReportHandler
	RevenueRecognition       *v1.RevenueRecognitionHandler
	Integration              *v1.IntegrationHandler
	Paddle                   *v1.PaddleHandler
	Settings                 *v1.SettingsHandler
	SetupIntent              *v1.SetupIntentHandler
	Group                    *v1.GroupHandler
	WorkflowDefinition       *v1.WorkflowDefinitionHandler
	WorkflowRun              *v1.WorkflowRunHandler
	ScheduledTask            *v1.ScheduledTaskHandler
	AlertLogsHandler         *v1.AlertLogsHandler
	AlertSettingsHandler     *v1.AlertSettingsHandler
	RBAC                     *v1.RBACHandler
	OAuth                    *v1.OAuthHandler
	Dashboard                *v1.DashboardHandler
	Workflow                 *v1.WorkflowHandler
	MeterUsage               *v1.MeterUsageHandler
	CheckoutSession          *v1.CheckoutSessionHandler
	Analytics                *v1.AnalyticsHandler

	// Enterprise handlers
	SAML *saml.Handler

	// Portal handlers
	Onboarding     *v1.OnboardingHandler
	AIPricing      *v1.AIPricingHandler
	CustomerPortal *v1.CustomerPortalHandler
	SelfBilling    *v1.SelfBillingHandler
	HostedInvoice  *v1.HostedInvoiceHandler
	PublicAsset    *v1.PublicAssetHandler

	EmailNotification *v1.EmailNotificationHandler
}

func NewRouter(
	handlers Handlers,
	cfg *config.Configuration,
	logger *logger.Logger,
	secretService service.SecretService,
	envAccessService service.EnvAccessService,
	rbacService *rbac.RBACService,
	tenantService service.TenantService,
	webhookRequestRepo domainIncomingWebhookEvent.Repository,
	environmentRepo domainEnvironment.Repository,
	userRepo domainUser.Repository,
	hostedInvoiceService service.HostedInvoiceService,
) *gin.Engine {
	if cfg.Deployment.Mode != types.ModeLocal {
		gin.SetMode(gin.ReleaseMode)
	}

	// Process-global: also covers the admin engine and any future engine.
	middleware.InstallMicrosecondBinding()

	router := newEngine()
	if err := middleware.ConfigureClientIP(router, cfg.Server.TrustedProxies); err != nil {
		logger.Fatal(context.Background(), "invalid server.trusted_proxies", "error", err)
	}

	// Add recovery middleware (panic recovery)
	router.Use(gin.RecoveryWithWriter(logger.GetGinLogger()))

	// Add our custom middleware in order
	router.Use(
		middleware.RequestIDMiddleware,       // Generate/extract request ID first
		middleware.RequestMetaMiddleware,     // Client IP and user agent for activity entries
		middleware.DBWriterPinMiddleware,     // Per-request read-your-writes pin for DB routing
		middleware.LoggingMiddleware(logger), // Use our standard logger for HTTP logging
		middleware.CORSMiddleware,
		middleware.SecurityHeadersMiddleware, // nosniff / frame-deny / referrer / CSP / permissions
	)
	// Tracing middleware creates the otelgin span per request (SigNoz / OTLP).
	// Each handler is added separately because gin's Use signature is variadic
	// and the slice may be empty.
	for _, h := range middleware.TracingMiddleware(cfg) {
		router.Use(h)
	}
	// OtelRecoveryMiddleware runs inside the otelgin span so it can record a
	// panic as an exception span event before re-panicking to gin's outer
	// recovery (registered above) for the 500 response + log.
	router.Use(middleware.OtelRecoveryMiddleware())
	// SpanEnrichmentMiddleware runs after otelgin (span created) and before handlers.
	// Post-phase executes before otelgin's post-phase (LIFO), so it can set span
	// status / record errors before the span is ended and exported.
	router.Use(middleware.SpanEnrichmentMiddleware())
	router.Use(middleware.PyroscopeMiddleware(cfg)) // Add Pyroscope middleware

	// Initialize permission middleware
	permissionMW := middleware.NewPermissionMiddleware(rbacService, logger)
	write := permissionMW.RequirePermission           // shorthand used on every write route
	read := permissionMW.RequirePermission            // shorthand used on read routes that opt in to an RBAC gate
	superAdminOnly := middleware.SuperAdminOnly()     // shorthand used on routes accessible only to super_admin users
	allowSuspended := middleware.AllowWhenSuspended() // shorthand for write routes a suspended tenant may still call

	// Add middleware to set swagger host dynamically
	router.Use(func(c *gin.Context) {
		if swagger.SwaggerInfo != nil {
			swagger.SwaggerInfo.Host = c.Request.Host
		}
		c.Next()
	})

	// Health check
	router.GET("/health", handlers.Health.Health)
	router.POST("/health", handlers.Health.Health)

	// Public routes
	public := router.Group("/", middleware.GuestAuthenticateMiddleware)

	v1Public := public.Group("/v1")
	v1Public.Use(middleware.ErrorHandler())

	{
		// Auth routes
		v1Public.POST("/auth/signup", handlers.Auth.SignUp)
		v1Public.POST("/auth/login", handlers.Auth.Login)

		// One-time password links for self-hosted invites and resets.
		v1Public.POST("/auth/password/check", handlers.Auth.CheckPasswordLink)
		v1Public.POST("/auth/password", handlers.Auth.SetPassword)

		// Public assets (logos, icons) load on customer-facing pages and emails without a session.
		v1Public.GET("/assets/:tenant_id/:file", handlers.PublicAsset.Get)

		// SAML single sign-on. Public because these run before a session exists:
		// the login redirect starts the flow, and the ACS callback is posted by
		// the identity provider, which carries no credentials.
		//
		// Mounted only when the deployment offers SAML, so the endpoints 404 as
		// though the feature did not exist rather than announcing a disabled one.
		if handlers.SAML != nil && cfg.Auth.SAML.Enabled {
			saml := v1Public.Group("/auth/saml/:tenant")
			{
				saml.GET("/metadata", handlers.SAML.Metadata)
				saml.GET("/login", handlers.SAML.Login)
				saml.POST("/acs", handlers.SAML.ACS)
			}
		}
	}

	private := router.Group("/", middleware.AuthenticateMiddleware(cfg, secretService, environmentRepo, userRepo, logger))
	private.Use(middleware.TenantStatusMiddleware(tenantService, logger))
	private.Use(middleware.EnvAccessMiddleware(envAccessService, logger))
	private.Use(middleware.TenantContextMiddleware)

	v1Private := private.Group("/v1")
	v1Private.Use(middleware.ErrorHandler())
	{
		user := v1Private.Group("/users")
		{
			user.GET("/me", handlers.User.GetUserInfo)
			user.POST("", write(types.EntityUser, types.ActionWrite, superAdminOnly), handlers.User.CreateUser)
			user.PUT("/me", write(types.EntityUser, types.ActionWrite), handlers.User.UpdateUser)
			// Any signed-in user may change their own password, readers included.
			user.PUT("/me/password", handlers.User.ChangePassword)
			user.PUT("/:id", write(types.EntityUser, types.ActionWrite), handlers.User.UpdateServiceAccount)
			user.PUT("/:id/roles", write(types.EntityUser, types.ActionWrite, superAdminOnly), handlers.User.UpdateUserRoles)
			user.DELETE("/:id", write(types.EntityUser, types.ActionWrite), handlers.User.DeleteUser)
			user.POST("/:id/remove", write(types.EntityUser, types.ActionWrite, superAdminOnly), handlers.User.RemoveUser)
			user.POST("/:id/password-link", write(types.EntityUser, types.ActionWrite, superAdminOnly), handlers.User.CreatePasswordLink)
			user.POST("/search", read(types.EntityUser, types.ActionRead), handlers.User.QueryUsers)
			user.POST("/chat/verify", handlers.User.CreateSupportChatToken)
		}

		brandingBodyLimit := middleware.BodyLimitMiddleware(middleware.MaxBrandingUploadBodyBytes)

		environment := v1Private.Group("/environments")
		{
			environment.POST("", write(types.EntityEnvironment, types.ActionWrite), handlers.Environment.CreateEnvironment)
			environment.GET("", read(types.EntityEnvironment, types.ActionRead), handlers.Environment.GetEnvironments)
			environment.GET("/:id", read(types.EntityEnvironment, types.ActionRead), handlers.Environment.GetEnvironment)
			environment.PUT("/:id", write(types.EntityEnvironment, types.ActionWrite), handlers.Environment.UpdateEnvironment)
			environment.POST("/:id/clone", write(types.EntityEnvironment, types.ActionWrite), handlers.Environment.CloneEnvironment)
			environment.GET("/:id/branding", read(types.EntityEnvironment, types.ActionRead), handlers.Environment.GetBranding)
			environment.PUT("/:id/branding/:asset", brandingBodyLimit, write(types.EntityEnvironment, types.ActionWrite), handlers.Environment.UploadBrandingAsset)
			environment.DELETE("/:id/branding/:asset", write(types.EntityEnvironment, types.ActionWrite), handlers.Environment.RemoveBrandingAsset)
		}

		// Events routes
		events := v1Private.Group("/events")
		{
			// Ingestion is the only caller-supplied-payload surface here, so the
			// body cap goes on those three routes rather than the whole group —
			// the query/analytics routes take small filter bodies and reprocess
			// takes none.
			ingestBodyLimit := middleware.BodyLimitMiddleware(middleware.MaxEventIngestionBodyBytes)

			events.POST("", ingestBodyLimit, write(types.EntityEvent, types.ActionWrite, allowSuspended), handlers.Events.IngestEvent)
			events.POST("/bulk", ingestBodyLimit, write(types.EntityEvent, types.ActionWrite, allowSuspended), handlers.Events.BulkIngestEvent)
			events.GET("", read(types.EntityEvent, types.ActionRead), handlers.Events.GetEvents)
			events.GET("/lookup", read(types.EntityEvent, types.ActionRead), handlers.Events.GetEventByID)
			events.GET("/:id", read(types.EntityEvent, types.ActionRead), handlers.Events.GetEventByID) // legacy alias, remove once no caller uses /events/:id
			events.POST("/query", read(types.EntityEvent, types.ActionRead), handlers.Events.QueryEvents)
			events.POST("/usage", read(types.EntityEvent, types.ActionRead), handlers.Events.GetUsage)
			events.POST("/usage/meter", read(types.EntityEvent, types.ActionRead), handlers.Events.GetUsageByMeter)
			events.POST("/analytics", read(types.EntityEvent, types.ActionRead), handlers.Events.GetUsageAnalytics)
			events.GET("/monitoring", read(types.EntityEvent, types.ActionRead), handlers.Events.GetMonitoringData)
			events.POST("/raw/bulk", ingestBodyLimit, write(types.EntityEvent, types.ActionWrite, allowSuspended), handlers.Events.BulkIngestRawEvent)
			events.POST("/raw/reprocess/all", write(types.EntityEvent, types.ActionWrite), handlers.Events.ReprocessRawEvents)
			events.POST("/raw/reprocess/pending", write(types.EntityEvent, types.ActionWrite), handlers.Events.ReprocessUnprocessedRawEvents)
			events.POST("/delete", write(types.EntityEvent, types.ActionWrite, superAdminOnly), handlers.Events.DeleteEvents)
			events.GET("/delete", read(types.EntityEvent, types.ActionRead, superAdminOnly), handlers.Events.ListEventDeletions)
			events.GET("/delete/:request_id", read(types.EntityEvent, types.ActionRead, superAdminOnly), handlers.Events.GetEventDeletion)
			events.POST("/delete/:request_id/retry", write(types.EntityEvent, types.ActionWrite, superAdminOnly), handlers.Events.RetryEventDeletion)
		}

		// Meter usage query endpoints (reads from meter_usage ClickHouse table)
		meterUsage := v1Private.Group("/meter-usage")
		{
			meterUsage.POST("/query", read(types.EntityEvent, types.ActionRead), handlers.MeterUsage.QueryUsage)
			meterUsage.POST("/analytics", read(types.EntityEvent, types.ActionRead), handlers.MeterUsage.GetAnalytics)
			meterUsage.POST("/detailed-analytics", read(types.EntityEvent, types.ActionRead), handlers.MeterUsage.GetDetailedAnalytics)
			meterUsage.POST("/properties", read(types.EntityEvent, types.ActionRead), handlers.MeterUsage.GetPropertyKeys)
			meterUsage.POST("/properties/values", read(types.EntityEvent, types.ActionRead), handlers.MeterUsage.GetPropertyValues)
		}

		v1Private.POST("/usage/analytics", read(types.EntityAnalytics, types.ActionRead), handlers.Analytics.QueryUsage)

		// Analytics query + view endpoints
		analytics := v1Private.Group("/analytics")
		{
			analytics.POST("/query", read(types.EntityAnalytics, types.ActionRead), handlers.Analytics.Query)
			analytics.POST("/revenue", read(types.EntityAnalytics, types.ActionRead), handlers.Analytics.GetRevenueAnalytics)
			analytics.POST("/views", write(types.EntityAnalytics, types.ActionWrite), handlers.Analytics.CreateView)
			analytics.GET("/views", read(types.EntityAnalytics, types.ActionRead), handlers.Analytics.ListViews)
			analytics.GET("/views/:id", read(types.EntityAnalytics, types.ActionRead), handlers.Analytics.GetView)
			analytics.PUT("/views/:id", write(types.EntityAnalytics, types.ActionWrite), handlers.Analytics.UpdateView)
			analytics.DELETE("/views/:id", write(types.EntityAnalytics, types.ActionWrite), handlers.Analytics.DeleteView)
			analytics.POST("/views/:id/query", read(types.EntityAnalytics, types.ActionRead), handlers.Analytics.QueryView)
			analytics.GET("/reports", read(types.EntityAnalytics, types.ActionRead), handlers.Analytics.ListReports)
			analytics.POST("/reports/:key/query", read(types.EntityAnalytics, types.ActionRead), handlers.Analytics.RunReport)
		}

		meters := v1Private.Group("/meters")
		{
			meters.POST("", write(types.EntityMeter, types.ActionWrite), handlers.Meter.CreateMeter)
			meters.GET("", read(types.EntityMeter, types.ActionRead), handlers.Meter.GetAllMeters)
			meters.GET("/:id", read(types.EntityMeter, types.ActionRead), handlers.Meter.GetMeter)
			meters.POST("/:id/disable", write(types.EntityMeter, types.ActionWrite), handlers.Meter.DisableMeter)
			meters.DELETE("/:id", write(types.EntityMeter, types.ActionWrite), handlers.Meter.DeleteMeter)
			meters.PUT("/:id", write(types.EntityMeter, types.ActionWrite), handlers.Meter.UpdateMeter)
		}

		price := v1Private.Group("/prices")
		{
			price.POST("", write(types.EntityPrice, types.ActionWrite), handlers.Price.CreatePrice)
			price.POST("/bulk", write(types.EntityPrice, types.ActionWrite), handlers.Price.CreateBulkPrice)
			price.GET("", read(types.EntityPrice, types.ActionRead), handlers.Price.ListPrices)
			price.GET("/:id", read(types.EntityPrice, types.ActionRead), handlers.Price.GetPrice)
			price.GET("/:id/history", read(types.EntityPrice, types.ActionRead), handlers.Price.GetPriceHistory)
			price.PUT("/:id", write(types.EntityPrice, types.ActionWrite), handlers.Price.UpdatePrice)
			price.DELETE("/:id", write(types.EntityPrice, types.ActionWrite), handlers.Price.DeletePrice)
			price.GET("/lookup/:lookup_key", read(types.EntityPrice, types.ActionRead), handlers.Price.GetByLookupKey)
			price.POST("/search", read(types.EntityPrice, types.ActionRead), handlers.Price.QueryPrices)

			priceUnit := price.Group("/units")
			{
				priceUnit.POST("", write(types.EntityPrice, types.ActionWrite), handlers.PriceUnit.CreatePriceUnit)
				priceUnit.GET("", read(types.EntityPrice, types.ActionRead), handlers.PriceUnit.ListPriceUnits)
				priceUnit.GET("/:id", read(types.EntityPrice, types.ActionRead), handlers.PriceUnit.GetPriceUnit)
				priceUnit.GET("/code/:code", read(types.EntityPrice, types.ActionRead), handlers.PriceUnit.GetPriceUnitByCode)
				priceUnit.PUT("/:id", write(types.EntityPrice, types.ActionWrite), handlers.PriceUnit.UpdatePriceUnit)
				priceUnit.DELETE("/:id", write(types.EntityPrice, types.ActionWrite), handlers.PriceUnit.DeletePriceUnit)
				priceUnit.POST("/search", read(types.EntityPrice, types.ActionRead), handlers.PriceUnit.QueryPriceUnits)
			}
		}

		customer := v1Private.Group("/customers")
		{
			// list customers by filter
			customer.POST("/search", read(types.EntityCustomer, types.ActionRead), handlers.Customer.QueryCustomers)

			customer.POST("", write(types.EntityCustomer, types.ActionWrite), handlers.Customer.CreateCustomer)
			customer.GET("", read(types.EntityCustomer, types.ActionRead), handlers.Customer.ListCustomers)
			customer.PUT("", write(types.EntityCustomer, types.ActionWrite), handlers.Customer.UpdateCustomer)
			customer.GET("/:id", read(types.EntityCustomer, types.ActionRead), handlers.Customer.GetCustomer)
			customer.PUT("/:id", write(types.EntityCustomer, types.ActionWrite), handlers.Customer.UpdateCustomer)
			customer.DELETE("/:id", write(types.EntityCustomer, types.ActionWrite), handlers.Customer.DeleteCustomer)
			customer.POST("/:id/billing-entity", write(types.EntityCustomer, types.ActionWrite), handlers.Customer.ChangeCustomerBillingEntity)
			customer.GET("/lookup/:lookup_key", read(types.EntityCustomer, types.ActionRead), handlers.Customer.GetCustomerByLookupKey)
			customer.GET("/external/:external_id", read(types.EntityCustomer, types.ActionRead), handlers.Customer.GetCustomerByLookupKey)

			// New endpoints for entitlements and usage
			customer.GET("/:id/entitlements", read(types.EntityCustomer, types.ActionRead), handlers.Customer.GetCustomerEntitlements)
			customer.GET("/external/:external_id/entitlements", read(types.EntityCustomer, types.ActionRead), handlers.Customer.GetCustomerEntitlementsByExternalID)
			customer.POST("/:id/deletion-request", write(types.EntityCustomer, types.ActionWrite, superAdminOnly), handlers.Customer.CreateCustomerDeletionRequest)
			customer.GET("/deletion-requests", read(types.EntityCustomer, types.ActionRead, superAdminOnly), handlers.Customer.ListCustomerDeletionRequests)
			customer.GET("/:id/deletion-request", read(types.EntityCustomer, types.ActionRead, superAdminOnly), handlers.Customer.GetCustomerDeletionRequest)
			customer.GET("/external/:external_id/deletion-request", read(types.EntityCustomer, types.ActionRead, superAdminOnly), handlers.Customer.GetCustomerDeletionRequestByExternalID)
			customer.GET("/external/:external_id/subscriptions", read(types.EntitySubscription, types.ActionRead), handlers.Subscription.GetSubscriptionsForCustomer)
			customer.GET("/usage", read(types.EntityCustomer, types.ActionRead), handlers.Customer.GetCustomerUsageSummary)
			customer.GET("/:id/usage", read(types.EntityCustomer, types.ActionRead), handlers.Customer.GetCustomerUsageSummary)
			customer.GET("/:id/grants/upcoming", read(types.EntityCreditGrant, types.ActionRead), handlers.Customer.GetUpcomingCreditGrantApplications)

			// other routes for customer
			customer.GET("/:id/wallets", read(types.EntityWallet, types.ActionRead), handlers.Wallet.GetWalletsByCustomerID)
			customer.GET("/:id/invoices/summary", read(types.EntityInvoice, types.ActionRead), handlers.Invoice.GetCustomerInvoiceSummary)
			customer.GET("/:id/payment-methods", read(types.EntityCustomer, types.ActionRead), handlers.Customer.ListPaymentMethods)
			customer.GET("/:id/payment-integrations", read(types.EntityCustomer, types.ActionRead), handlers.Customer.ListPaymentIntegrations)
			customer.GET("/wallets", read(types.EntityWallet, types.ActionRead), handlers.Wallet.GetCustomerWallets)

			// Customer Dashboard - Session creation. Minting a session token is an
			// impersonation-style action: the token places its bearer inside the
			// target customer's portal context, so it is gated on customer write
			// rather than read. A read-only principal must not be able to mint one.
			customer.GET("/portal/:external_id", write(types.EntityCustomer, types.ActionWrite), handlers.CustomerPortal.CreateSession)
		}

		plan := v1Private.Group("/plans")
		{
			// list plans by filter
			plan.POST("/search", read(types.EntityPlan, types.ActionRead), handlers.Plan.QueryPlans)

			plan.POST("", write(types.EntityPlan, types.ActionWrite), handlers.Plan.CreatePlan)
			plan.GET("", read(types.EntityPlan, types.ActionRead), handlers.Plan.ListPlans)
			plan.GET("/:id", read(types.EntityPlan, types.ActionRead), handlers.Plan.GetPlan)
			plan.PUT("/:id", write(types.EntityPlan, types.ActionWrite), handlers.Plan.UpdatePlan)
			plan.DELETE("/:id", write(types.EntityPlan, types.ActionWrite), handlers.Plan.DeletePlan)
			plan.POST("/:id/clone", write(types.EntityPlan, types.ActionWrite), handlers.Plan.ClonePlan)
			plan.POST("/:id/sync/subscriptions", write(types.EntityPlan, types.ActionWrite), handlers.Plan.SyncPlanPricesV2)
			plan.POST("/:id/sync/subscriptions/v2", write(types.EntityPlan, types.ActionWrite), handlers.Plan.SyncPlanPricesV2)

			// entitlement routes
			plan.GET("/:id/entitlements", read(types.EntityPlan, types.ActionRead), handlers.Plan.GetPlanEntitlements)
			plan.GET("/:id/creditgrants", read(types.EntityPlan, types.ActionRead), handlers.Plan.GetPlanCreditGrants)
		}

		addon := v1Private.Group("/addons")
		{
			// list addons by filter
			addon.POST("/search", read(types.EntityAddon, types.ActionRead), handlers.Addon.QueryAddons)

			addon.POST("", write(types.EntityAddon, types.ActionWrite), handlers.Addon.CreateAddon)
			addon.GET("", read(types.EntityAddon, types.ActionRead), handlers.Addon.ListAddons)
			addon.GET("/:id", read(types.EntityAddon, types.ActionRead), handlers.Addon.GetAddon)
			addon.GET("/lookup/:lookup_key", read(types.EntityAddon, types.ActionRead), handlers.Addon.GetAddonByLookupKey)
			addon.PUT("/:id", write(types.EntityAddon, types.ActionWrite), handlers.Addon.UpdateAddon)
			addon.GET("/:id/entitlements", read(types.EntityAddon, types.ActionRead), handlers.Addon.GetAddonEntitlements)
			addon.GET("/:id/creditgrants", read(types.EntityAddon, types.ActionRead), handlers.Addon.GetAddonCreditGrants)
			addon.POST("/:id/sync/subscriptions", write(types.EntityAddon, types.ActionWrite), handlers.Addon.SyncAddonPrices)
			addon.DELETE("/:id", write(types.EntityAddon, types.ActionWrite), handlers.Addon.DeleteAddon)
		}

		product := v1Private.Group("/products")
		{
			product.POST("/search", read(types.EntityProduct, types.ActionRead), handlers.Product.QueryProducts)
			product.POST("", write(types.EntityProduct, types.ActionWrite), handlers.Product.CreateProduct)
			product.GET("", read(types.EntityProduct, types.ActionRead), handlers.Product.ListProducts)
			product.GET("/:id", read(types.EntityProduct, types.ActionRead), handlers.Product.GetProduct)
			product.PUT("/:id", write(types.EntityProduct, types.ActionWrite), handlers.Product.UpdateProduct)
			product.DELETE("/:id", write(types.EntityProduct, types.ActionWrite), handlers.Product.DeleteProduct)
			product.POST("/:id/assign", write(types.EntityProduct, types.ActionWrite), handlers.Product.AssignProduct)
			product.POST("/:id/change", write(types.EntityProduct, types.ActionWrite), handlers.Product.ChangeProduct)
		}

		contract := v1Private.Group("/contracts")
		{
			contract.POST("/upload", write(types.EntityContract, types.ActionWrite), handlers.Contract.UploadContract)
			contract.POST("/search", read(types.EntityContract, types.ActionRead), handlers.Contract.QueryContracts)
			contract.GET("/:id", read(types.EntityContract, types.ActionRead), handlers.Contract.GetContract)
			contract.GET("/:id/document", read(types.EntityContract, types.ActionRead), handlers.Contract.GetContractDocument)
			contract.GET("/:id/review", read(types.EntityContract, types.ActionRead), handlers.Contract.GetContractReview)
			contract.PUT("/:id/review/:step", write(types.EntityContract, types.ActionWrite), handlers.Contract.SaveContractReviewStep)
			contract.GET("/:id/validations", read(types.EntityContract, types.ActionRead), handlers.Contract.GetContractValidations)
			contract.GET("/:id/schedules", read(types.EntityContract, types.ActionRead), handlers.Contract.GetContractSchedules)
			contract.POST("/:id/complete-draft", write(types.EntitySubscription, types.ActionWrite), handlers.Contract.CompleteDraft)
			contract.POST("/:id/activate", write(types.EntitySubscription, types.ActionWrite), handlers.Contract.Activate)
		}

		performanceObligation := v1Private.Group("/performance_obligations")
		{
			performanceObligation.POST("/search", read(types.EntityContract, types.ActionRead), handlers.PerformanceObligation.QueryPerformanceObligations)
			performanceObligation.GET("/:id", read(types.EntityContract, types.ActionRead), handlers.PerformanceObligation.GetPerformanceObligation)
		}

		accountingPeriod := v1Private.Group("/accounting_periods")
		{
			accountingPeriod.POST("/search", read(types.EntityInvoice, types.ActionRead), handlers.AccountingPeriod.QueryAccountingPeriods)
		}

		journalEntry := v1Private.Group("/journal_entries")
		{
			journalEntry.POST("/search", read(types.EntityInvoice, types.ActionRead), handlers.JournalEntry.QueryJournalEntries)
			journalEntry.GET("/:id", read(types.EntityInvoice, types.ActionRead), handlers.JournalEntry.GetJournalEntry)
		}

		revenueReport := v1Private.Group("/revenue_reports")
		{
			revenueReport.POST("/rollforward", read(types.EntityInvoice, types.ActionRead), handlers.RevenueReport.GetRollforward)
			revenueReport.POST("/waterfall", read(types.EntityInvoice, types.ActionRead), handlers.RevenueReport.GetWaterfall)
			revenueReport.POST("/invoicing_schedule", read(types.EntityInvoice, types.ActionRead), handlers.RevenueReport.GetInvoicingSchedule)
			revenueReport.POST("/arr_waterfall", middleware.BodyLimitMiddleware(middleware.MaxARRWaterfallBodyBytes), read(types.EntityAnalytics, types.ActionRead), handlers.RevenueReport.GetArrWaterfall)
		}

		revenueRecognition := v1Private.Group("/revenue_recognition")
		{
			revenueRecognition.POST("/recognize", write(types.EntityInvoice, types.ActionWrite), handlers.RevenueRecognition.Recognize)
			revenueRecognition.GET("/recognize/:workflow_id", read(types.EntityWorkflow, types.ActionRead), handlers.RevenueRecognition.GetRecognition)
		}

		group := v1Private.Group("/groups")
		{
			group.POST("", write(types.EntityGroup, types.ActionWrite), handlers.Group.CreateGroup)
			group.POST("/search", read(types.EntityGroup, types.ActionRead), handlers.Group.QueryGroups)
			group.GET("/:id", read(types.EntityGroup, types.ActionRead), handlers.Group.GetGroup)
			group.DELETE("/:id", write(types.EntityGroup, types.ActionWrite), handlers.Group.DeleteGroup)
		}

		definitions := v1Private.Group("/workflows/definitions")
		{
			// Room for a 256 KB definition plus the request around it.
			definitionBodyLimit := middleware.BodyLimitMiddleware(512 << 10)
			searchBodyLimit := middleware.BodyLimitMiddleware(64 << 10)

			definitions.POST("", definitionBodyLimit, write(types.EntityWorkflowDefinition, types.ActionWrite), handlers.WorkflowDefinition.CreateWorkflowDefinition)
			definitions.POST("/search", searchBodyLimit, read(types.EntityWorkflowDefinition, types.ActionRead), handlers.WorkflowDefinition.QueryWorkflowDefinitions)
			definitions.GET("/lookup/:lookup_key", read(types.EntityWorkflowDefinition, types.ActionRead), handlers.WorkflowDefinition.GetWorkflowDefinitionByLookupKey)
			definitions.GET("/:id", read(types.EntityWorkflowDefinition, types.ActionRead), handlers.WorkflowDefinition.GetWorkflowDefinition)
			definitions.PUT("/:id", definitionBodyLimit, write(types.EntityWorkflowDefinition, types.ActionWrite), handlers.WorkflowDefinition.UpdateWorkflowDefinition)
			definitions.DELETE("/:id", write(types.EntityWorkflowDefinition, types.ActionWrite), handlers.WorkflowDefinition.DeleteWorkflowDefinition)
			definitions.GET("/:id/version/:version", read(types.EntityWorkflowDefinition, types.ActionRead), handlers.WorkflowDefinition.GetWorkflowDefinitionVersion)
		}

		workflowActions := v1Private.Group("/workflows/actions")
		{
			workflowActions.GET("", read(types.EntityWorkflowDefinition, types.ActionRead), handlers.WorkflowDefinition.ListWorkflowActions)
			workflowActions.POST("/search", middleware.BodyLimitMiddleware(64<<10), read(types.EntityWorkflowDefinition, types.ActionRead), handlers.WorkflowDefinition.QueryWorkflowActions)
			workflowActions.GET("/:name", read(types.EntityWorkflowDefinition, types.ActionRead), handlers.WorkflowDefinition.GetWorkflowAction)
		}

		workflowRuns := v1Private.Group("/workflows/runs")
		{
			workflowRuns.POST("", middleware.BodyLimitMiddleware(64<<10), write(types.EntityWorkflowRun, types.ActionWrite), handlers.WorkflowRun.CreateWorkflowRun)
			workflowRuns.POST("/search", middleware.BodyLimitMiddleware(64<<10), read(types.EntityWorkflowRun, types.ActionRead), handlers.WorkflowRun.QueryWorkflowRuns)
			workflowRuns.GET("/:id", read(types.EntityWorkflowRun, types.ActionRead), handlers.WorkflowRun.GetWorkflowRun)
		}

		subscription := v1Private.Group("/subscriptions")
		{
			subscription.POST("/search", read(types.EntitySubscription, types.ActionRead), handlers.Subscription.QuerySubscriptions)
			subscription.POST("", write(types.EntitySubscription, types.ActionWrite), handlers.Subscription.CreateSubscription)
			subscription.GET("", read(types.EntitySubscription, types.ActionRead), handlers.Subscription.ListSubscriptions)
			subscription.POST("/lineitems/search", read(types.EntitySubscription, types.ActionRead), handlers.Subscription.QuerySubscriptionLineItems)
			subscription.GET("/:id", read(types.EntitySubscription, types.ActionRead), handlers.Subscription.GetSubscription)
			subscription.PUT("/:id", write(types.EntitySubscription, types.ActionWrite), handlers.Subscription.UpdateSubscription)
			subscription.GET("/:id/v2", read(types.EntitySubscription, types.ActionRead), handlers.Subscription.GetSubscriptionV2)
			subscription.POST("/:id/activate", write(types.EntitySubscription, types.ActionWrite), handlers.Subscription.ActivateDraftSubscription)
			subscription.POST("/:id/cancel", write(types.EntitySubscription, types.ActionWrite), handlers.Subscription.CancelSubscription)
			subscription.POST("/:id/pause", write(types.EntitySubscription, types.ActionWrite), handlers.SubscriptionPause.PauseSubscription)
			subscription.POST("/:id/resume", write(types.EntitySubscription, types.ActionWrite), handlers.SubscriptionPause.ResumeSubscription)
			subscription.POST("/usage", read(types.EntitySubscription, types.ActionRead), handlers.Subscription.GetUsageBySubscription)

			subscription.GET("/:id/entitlements", read(types.EntitySubscription, types.ActionRead), handlers.Subscription.GetSubscriptionEntitlements)
			subscription.GET("/:id/grants/upcoming", read(types.EntityCreditGrant, types.ActionRead), handlers.Subscription.GetUpcomingCreditGrantApplications)

			// Addon management for subscriptions - moved under subscription handler
			subscription.POST("/addon", write(types.EntitySubscription, types.ActionWrite), handlers.Subscription.AddAddonToSubscription)
			subscription.DELETE("/addon", write(types.EntitySubscription, types.ActionWrite), handlers.Subscription.RemoveAddonToSubscription)
			subscription.GET("/:id/addons/associations", read(types.EntitySubscription, types.ActionRead), handlers.Subscription.GetActiveAddonAssociations)

			// Subscription plan changes (upgrade/downgrade)
			subscription.POST("/:id/change/preview", read(types.EntitySubscription, types.ActionRead), handlers.SubscriptionChange.PreviewSubscriptionChange)
			subscription.POST("/:id/change/execute", write(types.EntitySubscription, types.ActionWrite), handlers.SubscriptionChange.ExecuteSubscriptionChange)

			// Plan change v2 (swap in place). v1 remains for interval/cadence/currency changes.
			subscription.POST("/:id/change/v2/preview", read(types.EntitySubscription, types.ActionRead), handlers.Subscription.PreviewSubscriptionPlanChangeV2)
			subscription.POST("/:id/change/v2/execute", write(types.EntitySubscription, types.ActionWrite), handlers.Subscription.ExecuteSubscriptionPlanChangeV2)
			subscription.POST(":id/modify/execute", write(types.EntitySubscription, types.ActionWrite), handlers.SubscriptionModification.Execute)
			subscription.POST(":id/modify/preview", read(types.EntitySubscription, types.ActionRead), handlers.SubscriptionModification.Preview)

			// Subscription line item management (POST /lineitems/search registered above)
			subscription.POST("/:id/lineitems", write(types.EntitySubscription, types.ActionWrite), handlers.Subscription.AddSubscriptionLineItem)
			subscription.GET("/lineitems/:id/history", read(types.EntitySubscription, types.ActionRead), handlers.Subscription.GetSubscriptionLineItemHistory)
			subscription.PUT("/lineitems/:id", write(types.EntitySubscription, types.ActionWrite), handlers.Subscription.UpdateSubscriptionLineItem)
			subscription.DELETE("/lineitems/:id", write(types.EntitySubscription, types.ActionWrite), handlers.Subscription.DeleteSubscriptionLineItem)

			// Trigger subscription billing workflow
			subscription.POST("/temporal/:subscription_id/trigger-workflow", write(types.EntitySubscription, types.ActionWrite), handlers.Subscription.TriggerSubscriptionWorkflow)
			subscription.POST("/temporal/:subscription_id/draft-and-compute", write(types.EntitySubscription, types.ActionWrite), handlers.Subscription.TriggerSubscriptionDraftAndComputeWorkflow)

			// Subscription schedules - nested group
			subscription.GET("/:id/schedules", read(types.EntitySubscription, types.ActionRead), handlers.SubscriptionSchedule.ListSchedulesForSubscription)

			schedules := subscription.Group("/schedules")
			{
				schedules.GET("", read(types.EntitySubscription, types.ActionRead), handlers.SubscriptionSchedule.ListSchedules)
				schedules.GET("/:schedule_id", read(types.EntitySubscription, types.ActionRead), handlers.SubscriptionSchedule.GetSchedule)
				schedules.POST("/:schedule_id/cancel", write(types.EntitySubscription, types.ActionWrite), handlers.SubscriptionSchedule.CancelSchedule)
				schedules.POST("/cancel", write(types.EntitySubscription, types.ActionWrite), handlers.SubscriptionSchedule.CancelSchedule)
			}
		}

		wallet := v1Private.Group("/wallets")
		{
			wallet.POST("", write(types.EntityWallet, types.ActionWrite), handlers.Wallet.CreateWallet)
			wallet.GET("", read(types.EntityWallet, types.ActionRead), handlers.Wallet.ListWallets)
			wallet.GET("/:id", read(types.EntityWallet, types.ActionRead), handlers.Wallet.GetWalletByID)
			wallet.GET("/:id/transactions", read(types.EntityWallet, types.ActionRead), handlers.Wallet.GetWalletTransactions)
			wallet.POST("/:id/top-up", write(types.EntityWallet, types.ActionWrite), handlers.Wallet.TopUpWallet)
			wallet.POST("/:id/terminate", write(types.EntityWallet, types.ActionWrite), handlers.Wallet.TerminateWallet)
			wallet.POST("/:id/modify", write(types.EntityWallet, types.ActionWrite), handlers.Wallet.ModifyWallet)
			wallet.GET("/:id/balance/real-time", read(types.EntityWallet, types.ActionRead), handlers.Wallet.GetWalletBalance)
			wallet.GET("/:id/balance/real-time-cached", read(types.EntityWallet, types.ActionRead), handlers.Wallet.GetWalletBalanceForceCached)
			wallet.PUT("/:id", write(types.EntityWallet, types.ActionWrite), handlers.Wallet.UpdateWallet)
			wallet.POST("/:id/debit", write(types.EntityWallet, types.ActionWrite), handlers.Wallet.ManualBalanceDebit)
			wallet.POST("/transactions/search", read(types.EntityWallet, types.ActionRead), handlers.Wallet.QueryWalletTransactions)
			wallet.POST("/search", read(types.EntityWallet, types.ActionRead), handlers.Wallet.QueryWallets)
		}

		// Tenant routes
		tenantRoutes := v1Private.Group("/tenants")
		{
			tenantRoutes.PUT("/update", write(types.EntityTenant, types.ActionWrite), handlers.Tenant.UpdateTenant)
			tenantRoutes.GET("/billing", read(types.EntityTenant, types.ActionRead), handlers.SelfBilling.TenantBilling)
			tenantRoutes.GET("/:id", read(types.EntityTenant, types.ActionRead), handlers.Tenant.GetTenantByID)
		}

		invoices := v1Private.Group("/invoices")
		{
			invoices.POST("/temporal/:invoice_id/finalize", write(types.EntityInvoice, types.ActionWrite), handlers.Invoice.TriggerFinalizeDraftInvoiceWorkflow)
			invoices.POST("/search", read(types.EntityInvoice, types.ActionRead), handlers.Invoice.QueryInvoices)
			invoices.POST("", write(types.EntityInvoice, types.ActionWrite), handlers.Invoice.CreateOneOffInvoice)
			invoices.GET("", read(types.EntityInvoice, types.ActionRead), handlers.Invoice.ListInvoices)
			invoices.GET("/:id", read(types.EntityInvoice, types.ActionRead), handlers.Invoice.GetInvoice)
			invoices.GET("/:id/dunning", read(types.EntityCollections, types.ActionRead), handlers.Playbooks.GetInvoiceDunning)
			invoices.POST("/:id/dunning/promises", write(types.EntityCollections, types.ActionWrite), handlers.Playbooks.RecordInvoicePromise)
			invoices.PUT("/:id", write(types.EntityInvoice, types.ActionWrite), handlers.Invoice.UpdateInvoice)
			invoices.POST("/:id/modify/execute", write(types.EntityInvoice, types.ActionWrite), handlers.InvoiceModification.Execute)
			invoices.POST("/:id/finalize", write(types.EntityInvoice, types.ActionWrite), handlers.Invoice.FinalizeInvoice)
			invoices.POST("/:id/compute", write(types.EntityInvoice, types.ActionWrite), handlers.Invoice.ComputeInvoice)
			invoices.POST("/:id/void", write(types.EntityInvoice, types.ActionWrite), handlers.Invoice.VoidInvoice)
			invoices.POST("/preview", read(types.EntityInvoice, types.ActionRead), handlers.Invoice.GetPreviewInvoice)
			invoices.POST("/internal/preview", read(types.EntityInvoice, types.ActionRead), handlers.Invoice.GetInternalPreviewInvoice)
			invoices.PUT("/:id/payment", write(types.EntityInvoice, types.ActionWrite), handlers.Invoice.UpdatePaymentStatus)
			invoices.POST("/:id/payment/attempt", write(types.EntityInvoice, types.ActionWrite), handlers.Invoice.AttemptPayment)
			invoices.GET("/:id/pdf", read(types.EntityInvoice, types.ActionRead), handlers.Invoice.GetInvoicePDF)
			invoices.POST("/:id/recalculate", write(types.EntityInvoice, types.ActionWrite), handlers.Invoice.RecalculateInvoice)
			invoices.POST("/:id/recalculate-v2", write(types.EntityInvoice, types.ActionWrite), handlers.Invoice.RecalculateInvoiceV2)
			invoices.POST("/:id/comms/trigger", write(types.EntityInvoice, types.ActionWrite), handlers.Invoice.TriggerCommunication)
			invoices.POST("/:id/email", write(types.EntityInvoice, types.ActionWrite), handlers.EmailNotification.SendInvoiceEmail)
			invoices.GET("/:id/emails", read(types.EntityInvoice, types.ActionRead), handlers.EmailNotification.ListInvoiceEmails)
			invoices.POST("/:id/webhook/trigger", write(types.EntityInvoice, types.ActionWrite), handlers.Invoice.TriggerWebhook)
		}

		emails := v1Private.Group("/emails")
		{
			emails.POST("/search", read(types.EntityInvoice, types.ActionRead), handlers.EmailNotification.QueryEmails)
		}

		feature := v1Private.Group("/features")
		{
			feature.POST("", write(types.EntityFeature, types.ActionWrite), handlers.Feature.CreateFeature)
			feature.GET("", read(types.EntityFeature, types.ActionRead), handlers.Feature.ListFeatures)
			feature.GET("/:id", read(types.EntityFeature, types.ActionRead), handlers.Feature.GetFeature)
			feature.PUT("/:id", write(types.EntityFeature, types.ActionWrite), handlers.Feature.UpdateFeature)
			feature.DELETE("/:id", write(types.EntityFeature, types.ActionWrite), handlers.Feature.DeleteFeature)
			feature.POST("/search", read(types.EntityFeature, types.ActionRead), handlers.Feature.QueryFeatures)
			feature.POST("/:id/clone", write(types.EntityFeature, types.ActionWrite), handlers.Feature.CloneFeature)
		}

		if cfg.Activity.Enabled {
			activityRoutes := v1Private.Group("/activity")
			{
				activityRoutes.POST("", read(types.EntityActivity, types.ActionRead), handlers.Activity.ListActivity)
				activityRoutes.GET("/:id", read(types.EntityActivity, types.ActionRead), handlers.Activity.GetActivity)
			}
		}

		collectionsRoutes := v1Private.Group("/collections")
		{
			collectionsRoutes.GET("/board", read(types.EntityCollections, types.ActionRead), handlers.Collections.GetBoard)
			collectionsRoutes.GET("/board/columns/:key", read(types.EntityCollections, types.ActionRead), handlers.Collections.GetBoardColumn)
			collectionsRoutes.GET("/reminders", read(types.EntityCollections, types.ActionRead), handlers.Reminders.ListReminders)
			collectionsRoutes.GET("/reminders/:id", read(types.EntityCollections, types.ActionRead), handlers.Reminders.GetReminder)
			collectionsRoutes.PUT("/reminders/update/:id", write(types.EntityCollections, types.ActionWrite), handlers.Reminders.UpdateReminder)
			collectionsRoutes.PUT("/reminders/bulk-update", write(types.EntityCollections, types.ActionWrite), handlers.Reminders.BulkUpdateReminders)
		}

		playbookRoutes := v1Private.Group("/playbooks")
		{
			playbookBodyLimit := middleware.BodyLimitMiddleware(2 * playbook.MaxConfigBytes)
			playbookRoutes.GET("", read(types.EntityCollections, types.ActionRead), handlers.Playbooks.ListPlaybooks)
			playbookRoutes.POST("", playbookBodyLimit, write(types.EntityCollections, types.ActionWrite), handlers.Playbooks.CreatePlaybook)
			playbookRoutes.PUT("/reorder", write(types.EntityCollections, types.ActionWrite), handlers.Playbooks.ReorderPlaybooks)
			playbookRoutes.POST("/preview", playbookBodyLimit, read(types.EntityCollections, types.ActionRead), handlers.Playbooks.PreviewPlaybook)
			playbookRoutes.GET("/:id", read(types.EntityCollections, types.ActionRead), handlers.Playbooks.GetPlaybook)
			playbookRoutes.PATCH("/:id", playbookBodyLimit, write(types.EntityCollections, types.ActionWrite), handlers.Playbooks.UpdatePlaybook)
			playbookRoutes.DELETE("/:id", write(types.EntityCollections, types.ActionWrite), handlers.Playbooks.DeletePlaybook)
		}

		checkoutSessions := v1Private.Group("/checkout/sessions")
		{
			checkoutSessions.POST("", write(types.EntityCheckoutSession, types.ActionWrite), handlers.CheckoutSession.Create)
			checkoutSessions.POST("/search", read(types.EntityCheckoutSession, types.ActionRead), handlers.CheckoutSession.Query)
			checkoutSessions.GET("/:id", read(types.EntityCheckoutSession, types.ActionRead), handlers.CheckoutSession.Get)
			checkoutSessions.POST("/:id/cancel", write(types.EntityCheckoutSession, types.ActionWrite), handlers.CheckoutSession.Cancel)
			checkoutSessions.DELETE("/:id", write("checkout_session", types.ActionWrite), handlers.CheckoutSession.Delete)
		}

		entitlement := v1Private.Group("/entitlements")
		{
			entitlement.POST("/search", read(types.EntityEntitlement, types.ActionRead), handlers.Entitlement.QueryEntitlements)
			entitlement.POST("", write(types.EntityEntitlement, types.ActionWrite), handlers.Entitlement.CreateEntitlement)
			entitlement.POST("/bulk", write(types.EntityEntitlement, types.ActionWrite), handlers.Entitlement.CreateBulkEntitlement)
			entitlement.GET("", read(types.EntityEntitlement, types.ActionRead), handlers.Entitlement.ListEntitlements)
			entitlement.GET("/:id", read(types.EntityEntitlement, types.ActionRead), handlers.Entitlement.GetEntitlement)
			entitlement.PUT("/:id", write(types.EntityEntitlement, types.ActionWrite), handlers.Entitlement.UpdateEntitlement)
			entitlement.DELETE("/:id", write(types.EntityEntitlement, types.ActionWrite), handlers.Entitlement.DeleteEntitlement)
		}

		creditGrant := v1Private.Group("/creditgrants")
		{
			creditGrant.POST("", write(types.EntityCreditGrant, types.ActionWrite), handlers.CreditGrant.CreateCreditGrant)
			creditGrant.GET("", read(types.EntityCreditGrant, types.ActionRead), handlers.CreditGrant.ListCreditGrants)
			creditGrant.GET("/:id", read(types.EntityCreditGrant, types.ActionRead), handlers.CreditGrant.GetCreditGrant)
			creditGrant.PUT("/:id", write(types.EntityCreditGrant, types.ActionWrite), handlers.CreditGrant.UpdateCreditGrant)
			creditGrant.DELETE("/:id", write(types.EntityCreditGrant, types.ActionWrite), handlers.CreditGrant.DeleteCreditGrant)
		}

		transactions := v1Private.Group("/transactions")
		{
			actionBodyLimit := middleware.BodyLimitMiddleware(middleware.MaxBankTransactionActionBodyBytes)
			transactions.POST("/imports/preview", middleware.BodyLimitMiddleware(middleware.MaxStatementImportBodyBytes), write(types.EntityPayment, types.ActionWrite), handlers.BankTransaction.PreviewImport)
			transactions.POST("/imports/commit", middleware.BodyLimitMiddleware(middleware.MaxStatementImportBodyBytes), write(types.EntityPayment, types.ActionWrite), handlers.BankTransaction.CommitImport)
			transactions.GET("/imports", read(types.EntityPayment, types.ActionRead), handlers.BankTransaction.ListImports)
			transactions.GET("/imports/:file_sha256/progress", read(types.EntityPayment, types.ActionRead), handlers.BankTransaction.GetImportProgress)
			transactions.POST("/imports/:file_sha256/retry", middleware.BodyLimitMiddleware(middleware.MaxBankTransactionActionBodyBytes), write(types.EntityPayment, types.ActionWrite), handlers.BankTransaction.RetryMatching)
			transactions.GET("", read(types.EntityPayment, types.ActionRead), handlers.BankTransaction.ListTransactions)
			transactions.GET("/:id", read(types.EntityPayment, types.ActionRead), handlers.BankTransaction.GetBankTransaction)
			transactions.POST("/:id/confirm", actionBodyLimit, write(types.EntityPayment, types.ActionWrite), handlers.BankTransaction.ConfirmBankTransaction)
			transactions.POST("/:id/ignore", actionBodyLimit, write(types.EntityPayment, types.ActionWrite), handlers.BankTransaction.IgnoreBankTransaction)
			transactions.POST("/:id/reopen", actionBodyLimit, write(types.EntityPayment, types.ActionWrite), handlers.BankTransaction.ReopenBankTransaction)
		}

		payments := v1Private.Group("/payments")
		{
			payments.POST("", write(types.EntityPayment, types.ActionWrite), handlers.Payment.CreatePayment)
			payments.GET("", read(types.EntityPayment, types.ActionRead), handlers.Payment.ListPayments)
			payments.GET("/:id", read(types.EntityPayment, types.ActionRead), handlers.Payment.GetPayment)
			payments.PUT("/:id", write(types.EntityPayment, types.ActionWrite), handlers.Payment.UpdatePayment)
			payments.DELETE("/:id", write(types.EntityPayment, types.ActionWrite), handlers.Payment.DeletePayment)
			payments.POST("/:id/process", write(types.EntityPayment, types.ActionWrite), handlers.Payment.ProcessPayment)

			custPaymentsGroup := payments.Group("/customers")
			{
				custPaymentsGroup.GET("/:id/methods", read(types.EntityPayment, types.ActionRead), handlers.SetupIntent.ListCustomerPaymentMethods)
				custPaymentsGroup.POST("/:id/setup/intent", write(types.EntityPayment, types.ActionWrite), handlers.SetupIntent.CreateSetupIntentSession)
				custPaymentsGroup.GET("/:id/setup/intent", read(types.EntityPayment, types.ActionRead), handlers.SetupIntent.GetSetupIntent)
				custPaymentsGroup.POST("/:id/setup/intent/cancel", write(types.EntityPayment, types.ActionWrite), handlers.SetupIntent.CancelSetupIntent)
			}
		}

		tasks := v1Private.Group("/tasks")
		{
			tasks.POST("", write(types.EntityTask, types.ActionWrite), handlers.Task.CreateTask)
			tasks.GET("", read(types.EntityTask, types.ActionRead), handlers.Task.ListTasks)
			tasks.GET("/:id", read(types.EntityTask, types.ActionRead), handlers.Task.GetTask)
			tasks.PUT("/:id/status", write(types.EntityTask, types.ActionWrite), handlers.Task.UpdateTaskStatus)
			tasks.GET("/:id/download", read(types.EntityTask, types.ActionRead), handlers.Task.DownloadTaskFile)

			// Scheduled tasks routes under /tasks/scheduled
			scheduledTasks := tasks.Group("/scheduled")
			{
				scheduledTasks.POST("", write(types.EntityTask, types.ActionWrite), handlers.ScheduledTask.CreateScheduledTask)
				scheduledTasks.GET("", read(types.EntityTask, types.ActionRead), handlers.ScheduledTask.ListScheduledTasks)
				scheduledTasks.GET("/capabilities", read(types.EntityTask, types.ActionRead), handlers.ScheduledTask.GetCapabilities)
				scheduledTasks.GET("/:id", read(types.EntityTask, types.ActionRead), handlers.ScheduledTask.GetScheduledTask)
				scheduledTasks.PUT("/:id", write(types.EntityTask, types.ActionWrite), handlers.ScheduledTask.UpdateScheduledTask)
				scheduledTasks.DELETE("/:id", write(types.EntityTask, types.ActionWrite), handlers.ScheduledTask.DeleteScheduledTask)
				scheduledTasks.POST("/:id/run", write(types.EntityTask, types.ActionWrite), handlers.ScheduledTask.TriggerForceRun)
			}
		}

		// Tax rate routes
		tax := v1Private.Group("/taxes")
		taxRates := tax.Group("/rates")
		{
			taxRates.POST("", write(types.EntityTax, types.ActionWrite), handlers.Tax.CreateTaxRate)
			taxRates.GET("", read(types.EntityTax, types.ActionRead), handlers.Tax.ListTaxRates)
			taxRates.GET("/:id", read(types.EntityTax, types.ActionRead), handlers.Tax.GetTaxRate)
			taxRates.PUT("/:id", write(types.EntityTax, types.ActionWrite), handlers.Tax.UpdateTaxRate)
			taxRates.DELETE("/:id", write(types.EntityTax, types.ActionWrite), handlers.Tax.DeleteTaxRate)
		}

		// FX rate routes. /resolve and /search are registered before /:id so the
		// param route does not capture them.
		fxRates := v1Private.Group("/forex")
		{
			fxRates.POST("", write(types.EntityFXRate, types.ActionWrite), handlers.FXRate.CreateFXRate)
			fxRates.POST("/query", read(types.EntityFXRate, types.ActionRead), handlers.FXRate.QueryFXRates)
			fxRates.GET("/:id", read(types.EntityFXRate, types.ActionRead), handlers.FXRate.GetFXRate)
			fxRates.PUT("/:id", write(types.EntityFXRate, types.ActionWrite), handlers.FXRate.UpdateFXRate)
			fxRates.DELETE("/:id", write(types.EntityFXRate, types.ActionWrite), handlers.FXRate.DeleteFXRate)
		}

		billingEntities := v1Private.Group("/billing-entities")
		{
			billingEntities.GET("", read(types.EntityBillingEntity, types.ActionRead), handlers.BillingEntity.ListBillingEntities)
			billingEntities.POST("/enable", write(types.EntityBillingEntity, types.ActionWrite, superAdminOnly), handlers.BillingEntity.EnableBillingEntities)
			billingEntities.GET("/status", read(types.EntityBillingEntity, types.ActionRead), handlers.BillingEntity.GetBillingEntitiesStatus)
			billingEntities.POST("", write(types.EntityBillingEntity, types.ActionWrite), handlers.BillingEntity.CreateBillingEntity)
			billingEntities.GET("/:id", read(types.EntityBillingEntity, types.ActionRead), handlers.BillingEntity.GetBillingEntity)
			billingEntities.PUT("/:id", write(types.EntityBillingEntity, types.ActionWrite), handlers.BillingEntity.UpdateBillingEntity)
			billingEntities.GET("/:id/branding", read(types.EntityBillingEntity, types.ActionRead), handlers.BillingEntity.GetBranding)
			billingEntities.PUT("/:id/branding/:asset", brandingBodyLimit, write(types.EntityBillingEntity, types.ActionWrite), handlers.BillingEntity.UploadBrandingAsset)
			billingEntities.DELETE("/:id/branding/:asset", write(types.EntityBillingEntity, types.ActionWrite), handlers.BillingEntity.RemoveBrandingAsset)
		}

		taxAssociations := tax.Group("/associations")
		{
			taxAssociations.POST("", write(types.EntityTax, types.ActionWrite), handlers.Tax.CreateTaxAssociation)
			taxAssociations.GET("", read(types.EntityTax, types.ActionRead), handlers.Tax.ListTaxAssociations)
			taxAssociations.GET("/:id", read(types.EntityTax, types.ActionRead), handlers.Tax.GetTaxAssociation)
			taxAssociations.PUT("/:id", write(types.EntityTax, types.ActionWrite), handlers.Tax.UpdateTaxAssociation)
			taxAssociations.DELETE("/:id", write(types.EntityTax, types.ActionWrite), handlers.Tax.DeleteTaxAssociation)
		}

		// Secret routes
		secrets := v1Private.Group("/secrets")
		{
			// API Key routes
			apiKeys := secrets.Group("/api/keys")
			{
				// Results are scoped to the caller in the service layer; a
				// super_admin sees the whole environment.
				apiKeys.GET("", read(types.EntitySecret, types.ActionRead), handlers.Secret.ListAPIKeys)
				apiKeys.POST("", write(types.EntitySecret, types.ActionWrite), handlers.Secret.CreateAPIKey)
				apiKeys.PATCH("/:id", write(types.EntitySecret, types.ActionWrite), handlers.Secret.UpdateAPIKey)
				apiKeys.DELETE("/:id", write(types.EntitySecret, types.ActionWrite), handlers.Secret.DeleteAPIKey)
			}
		}

		// Connection routes
		connections := v1Private.Group("/connections")
		{
			connections.POST("", write(types.EntityConnection, types.ActionWrite), handlers.Connection.CreateConnection)
			connections.GET("", read(types.EntityConnection, types.ActionRead), handlers.Connection.ListConnections)
			connections.GET("/:id", read(types.EntityConnection, types.ActionRead), handlers.Connection.GetConnection)
			connections.PUT("/:id", write(types.EntityConnection, types.ActionWrite), handlers.Connection.UpdateConnection)
			connections.DELETE("/:id", write(types.EntityConnection, types.ActionWrite), handlers.Connection.DeleteConnection)
			connections.POST("/search", read(types.EntityConnection, types.ActionRead), handlers.Connection.QueryConnections)
			// A mailbox is connected through its provider's sign-in, not POST "", and only by a super_admin.
			connections.POST("/mailbox/oauth/start", write(types.EntityConnection, types.ActionWrite, superAdminOnly), handlers.Connection.StartMailboxOAuth)
			connections.POST("/mailbox/oauth/complete", write(types.EntityConnection, types.ActionWrite, superAdminOnly), handlers.Connection.CompleteMailboxOAuth)
		}

		marketplace := v1Private.Group("/marketplace")
		{
			marketplace.POST("/agreements", write(types.EntityIntegration, types.ActionWrite), handlers.Marketplace.RegisterAgreement)
		}

		usageRecords := v1Private.Group("/usage-records")
		{
			usageRecords.POST("/search", read(types.EntityEvent, types.ActionRead), handlers.UsageRecord.QueryUsageRecords)
		}

		// Costsheet routes
		costsheets := v1Private.Group("/costs")
		{
			costsheets.POST("/search", read(types.EntityCostsheet, types.ActionRead), handlers.Costsheet.QueryCostsheets)
			costsheets.POST("", write(types.EntityCostsheet, types.ActionWrite), handlers.Costsheet.CreateCostsheet)
			costsheets.GET("/:id", read(types.EntityCostsheet, types.ActionRead), handlers.Costsheet.GetCostsheet)
			costsheets.PUT("/:id", write(types.EntityCostsheet, types.ActionWrite), handlers.Costsheet.UpdateCostsheet)
			costsheets.DELETE("/:id", write(types.EntityCostsheet, types.ActionWrite), handlers.Costsheet.DeleteCostsheet)
			costsheets.GET("/active", read(types.EntityCostsheet, types.ActionRead), handlers.Costsheet.GetActiveCostsheetForTenant)
			costsheets.POST("/analytics", read(types.EntityCostsheet, types.ActionRead), handlers.RevenueAnalytics.GetDetailedCostAnalytics)
		}

		// Credit note routes
		refunds := v1Private.Group("/refunds")
		{
			refunds.GET("", read(types.EntityPayment, types.ActionRead), handlers.Refund.ListRefunds)
			refunds.GET("/:id", read(types.EntityPayment, types.ActionRead), handlers.Refund.GetRefund)
			refunds.POST("/:id/retry", write(types.EntityPayment, types.ActionWrite), handlers.Refund.RetryRefund)
		}

		creditNotes := v1Private.Group("/creditnotes")
		{
			creditNotes.POST("", write(types.EntityCreditNote, types.ActionWrite), handlers.CreditNote.CreateCreditNote)
			// Quotes the tax a credit would carry and writes nothing, so it reads like a GET.
			creditNotes.POST("/preview", read(types.EntityCreditNote, types.ActionRead), handlers.CreditNote.PreviewCreditNote)
			creditNotes.GET("", read(types.EntityCreditNote, types.ActionRead), handlers.CreditNote.ListCreditNotes)
			creditNotes.GET("/:id", read(types.EntityCreditNote, types.ActionRead), handlers.CreditNote.GetCreditNote)
			creditNotes.POST("/:id/void", write(types.EntityCreditNote, types.ActionWrite), handlers.CreditNote.VoidCreditNote)
			creditNotes.POST("/:id/finalize", write(types.EntityCreditNote, types.ActionWrite), handlers.CreditNote.FinalizeCreditNote)
		}

		// Integration routes
		integrations := v1Private.Group("/integrations")
		{
			integrations.POST("/link", write(types.EntityIntegration, types.ActionWrite), handlers.Integration.Link)
			integrations.DELETE("/link", write(types.EntityIntegration, types.ActionWrite), handlers.Integration.Delink)
			integrations.POST("/sync", write(types.EntityIntegration, types.ActionWrite), handlers.Integration.Sync)
			integrations.GET("/mappings", read(types.EntityIntegration, types.ActionRead), handlers.Integration.GetMappings)
			integrations.GET("/config", read(types.EntityIntegration, types.ActionRead), handlers.Integration.GetConfig)
			// paddleGroup := integrations.Group("/paddle")
			// {
			// 	paddleGroup.POST("/invoices/:invoice_id/sync", handlers.Paddle.SyncInvoice)
			// }
		}

		commitments := v1Private.Group("/commitments")
		{
			commitments.POST("", write(types.EntityCommitment, types.ActionWrite), handlers.Commitment.CreateCommitment)
			commitments.POST("/preview", read(types.EntityCommitment, types.ActionRead), handlers.Commitment.PreviewCommitment)
			commitments.POST("/search", read(types.EntityCommitment, types.ActionRead), handlers.Commitment.QueryCommitments)
			commitments.GET("/:id", read(types.EntityCommitment, types.ActionRead), handlers.Commitment.GetCommitment)
			commitments.PUT("/:id", write(types.EntityCommitment, types.ActionWrite), handlers.Commitment.UpdateCommitment)
			commitments.POST("/:id/terminate", write(types.EntityCommitment, types.ActionWrite), handlers.Commitment.TerminateCommitment)
			commitments.GET("/:id/billing-terms", read(types.EntityCommitment, types.ActionRead), handlers.Commitment.GetBillingTerms)
			commitments.PUT("/:id/billing-terms", write(types.EntityCommitment, types.ActionWrite), handlers.Commitment.ReplaceBillingTerms)
			commitments.POST("/:id/billing-terms/preview", read(types.EntityCommitment, types.ActionRead), handlers.Commitment.PreviewBillingTerms)
			commitments.GET("/:id/instalments", read(types.EntityCommitment, types.ActionRead), handlers.Commitment.ListInstalments)
			commitments.POST("/:id/instalments/:instalment_id/trigger", write(types.EntityCommitment, types.ActionWrite), handlers.Commitment.TriggerInstalment)
		}

		// Coupon routes
		coupon := v1Private.Group("/coupons")
		{
			coupon.POST("", write(types.EntityCoupon, types.ActionWrite), handlers.Coupon.CreateCoupon)
			coupon.GET("", read(types.EntityCoupon, types.ActionRead), handlers.Coupon.ListCoupons)
			coupon.GET("/code/:code", read(types.EntityCoupon, types.ActionRead), handlers.Coupon.GetCouponByCode)
			coupon.GET("/:id", read(types.EntityCoupon, types.ActionRead), handlers.Coupon.GetCoupon)
			coupon.PUT("/:id", write(types.EntityCoupon, types.ActionWrite), handlers.Coupon.UpdateCoupon)
			coupon.DELETE("/:id", write(types.EntityCoupon, types.ActionWrite), handlers.Coupon.DeleteCoupon)
			coupon.POST("/search", read(types.EntityCoupon, types.ActionRead), handlers.Coupon.QueryCoupons)

			couponAssociations := coupon.Group("/associations")
			{
				couponAssociations.GET("", read(types.EntityCoupon, types.ActionRead), handlers.Coupon.ListCouponAssociations)
				couponAssociations.GET("/:id", read(types.EntityCoupon, types.ActionRead), handlers.Coupon.GetCouponAssociation)
			}
		}

		// Admin routes (API Key only)
		adminRoutes := v1Private.Group("/admin")
		adminRoutes.Use(middleware.APIKeyAuthMiddleware(cfg, secretService, environmentRepo, logger))
		{
			// All admin routes to go here
		}

		// AI helpers (authenticated; same middleware as other /v1 private routes)
		aiRoutes := v1Private.Group("/ai")
		{
			aiPricing := aiRoutes.Group("/pricing")
			{
				aiPricing.POST("/parse-gemini", write(types.EntityAI, types.ActionWrite), handlers.AIPricing.ParseGeminiPricing)
			}
		}

		// Portal routes (UI-specific endpoints)
		portalRoutes := v1Private.Group("/portal")
		{
			onboarding := portalRoutes.Group("/onboarding")
			{
				onboarding.POST("/events", write(types.EntityPortal, types.ActionWrite), handlers.Onboarding.GenerateEvents)
				onboarding.POST("/setup", write(types.EntityPortal, types.ActionWrite), handlers.Onboarding.SetupDemo)
			}

			billing := portalRoutes.Group("/billing")
			{
				billing.GET("/status", read(types.EntityPortal, types.ActionRead), handlers.SelfBilling.Status)
				billing.GET("/summary", read(types.EntityPortal, types.ActionRead), handlers.SelfBilling.Summary)
				billing.POST("/checkout", write(types.EntityPortal, types.ActionWrite, allowSuspended), handlers.SelfBilling.StartCheckout)
				billing.GET("/checkout/:id", write(types.EntityPortal, types.ActionWrite, allowSuspended), handlers.SelfBilling.PollCheckout)
				billing.POST("/checkout/:id/cancel", write(types.EntityPortal, types.ActionWrite, allowSuspended), handlers.SelfBilling.CancelCheckout)
				billing.POST("/portal-session", write(types.EntityPortal, types.ActionWrite, allowSuspended), handlers.SelfBilling.PortalSession)
			}
		}

		// Webhook routes
		webhookGroup := v1Private.Group("/webhooks")
		{
			webhookGroup.GET("/dashboard", write(types.EntityWebhook, types.ActionWrite), handlers.Webhook.GetDashboardURL)
			webhookGroup.POST("/retry", write(types.EntityWebhook, types.ActionWrite), handlers.Webhook.RetryOutboundWebhook)
		}
	}

	// Hosted invoice page: the token is the only credential, and the middleware scopes every request to its invoice.
	hostedInvoiceAPI := router.Group("/public/v1")
	hostedInvoiceAPI.Use(middleware.ErrorHandler(), middleware.HostedInvoiceTokenMiddleware(hostedInvoiceService))
	{
		hostedInvoiceAPI.GET("/invoices", handlers.HostedInvoice.GetInvoice)
		hostedInvoiceAPI.GET("/invoices/pdf", handlers.HostedInvoice.GetInvoicePDF)
		hostedInvoiceAPI.POST("/invoices/pay", handlers.HostedInvoice.PayInvoice)
	}

	// Customer Dashboard - Customer-facing APIs (requires dashboard token)
	customerPortalAPI := router.Group("/v1/customer/portal")
	customerPortalAPI.Use(middleware.SessionTokenAuthMiddleware(cfg, logger))
	// The session token carries the tenant, so the portal is subject to the same
	// tenant suspension rules as the rest of the API. Without this a suspended
	// tenant's customers could keep mutating data through the portal.

	// No RBAC middleware: the portal authenticates with a session token, which
	// carries no API-key role, so any permission check here denies every caller.
	// The session token is itself the authorization — it names the one customer
	// this handler may write.
	customerPortalAPI.Use(middleware.TenantStatusMiddleware(tenantService, logger))
	customerPortalAPI.Use(middleware.ErrorHandler())
	blockSuspended := middleware.BlockWhenSuspended(tenantService)
	{
		// Customer specific
		customerPortalAPI.GET("/info", handlers.CustomerPortal.GetCustomer)
		customerPortalAPI.PUT("/info", blockSuspended, handlers.CustomerPortal.UpdateCustomer)
		customerPortalAPI.GET("/usage", handlers.CustomerPortal.GetUsageSummary)

		// Subscriptions
		customerPortalAPI.POST("/subscriptions", handlers.CustomerPortal.GetSubscriptions)
		customerPortalAPI.GET("/subscriptions/:id", handlers.CustomerPortal.GetSubscription)
		customerPortalAPI.GET("/subscriptions/:id/plan-options", handlers.CustomerPortal.ListPlanOptions)
		customerPortalAPI.POST("/subscriptions/:id/change/preview", handlers.CustomerPortal.PreviewPlanChange)
		customerPortalAPI.POST("/subscriptions/:id/change/execute", blockSuspended, handlers.CustomerPortal.ChangePlan)
		customerPortalAPI.DELETE("/subscriptions/:id/change/scheduled", blockSuspended, handlers.CustomerPortal.CancelScheduledPlanChange)

		// Invoices
		customerPortalAPI.POST("/invoices", handlers.CustomerPortal.GetInvoices)
		customerPortalAPI.GET("/invoices/:id", handlers.CustomerPortal.GetInvoice)
		customerPortalAPI.POST("/invoices/:id/pay", blockSuspended, handlers.CustomerPortal.PayInvoice)
		customerPortalAPI.GET("/invoices/:id/pdf", handlers.CustomerPortal.GetInvoicePDF)

		// Wallets
		customerPortalAPI.POST("/wallets", handlers.CustomerPortal.GetWallets)
		customerPortalAPI.GET("/wallets/:id", handlers.CustomerPortal.GetWallet)
		customerPortalAPI.GET("/wallets/:id/transactions", handlers.CustomerPortal.GetWalletTransactions)
		customerPortalAPI.POST("/wallets/:id/top-up", blockSuspended, handlers.CustomerPortal.TopUpWallet)
		customerPortalAPI.PUT("/wallets/:id/auto-topup", blockSuspended, handlers.CustomerPortal.UpdateAutoTopup)

		// Checkout
		customerPortalAPI.GET("/checkout-sessions/:id", handlers.CustomerPortal.GetCheckoutSession)
		customerPortalAPI.POST("/checkout-sessions/:id/cancel", blockSuspended, handlers.CustomerPortal.CancelCheckoutSession)

		// Payment methods
		customerPortalAPI.GET("/payment-methods", handlers.CustomerPortal.ListPaymentMethods)
		customerPortalAPI.POST("/payment-methods", blockSuspended, handlers.CustomerPortal.AddPaymentMethod)
		customerPortalAPI.POST("/payment-methods/delete", blockSuspended, handlers.CustomerPortal.DeletePaymentMethod)
		customerPortalAPI.POST("/payment-methods/default", blockSuspended, handlers.CustomerPortal.SetDefaultPaymentMethod)

		// Portal config (theme, sections, tabs) — tenant-authored
		customerPortalAPI.GET("/config", handlers.CustomerPortal.GetPortalConfig)

		// Payment integrations — server-derived from the tenant's connections
		customerPortalAPI.GET("/integrations", handlers.CustomerPortal.GetIntegrations)
		customerPortalAPI.GET("/branding", handlers.CustomerPortal.GetBranding)

		// Analytics
		customerPortalAPI.POST("/analytics/revenue", handlers.CustomerPortal.GetAnalytics)
		customerPortalAPI.POST("/analytics/properties", handlers.CustomerPortal.GetPropertyKeys)
		customerPortalAPI.POST("/analytics/properties/values", handlers.CustomerPortal.GetPropertyValues)

		// Cost Analytics
		customerPortalAPI.POST("/analytics/cost", handlers.CustomerPortal.GetCostAnalytics)
	}

	// Public webhook endpoints (no authentication required)
	webhooks := v1Public.Group("/webhooks")
	webhooks.Use(middleware.WebhookBodyLimitMiddleware(middleware.MaxWebhookBodyBytes), middleware.WebhookActorMiddleware, middleware.WebhookLoggingMiddleware(logger, webhookRequestRepo))
	{
		// Each route also takes ?connection={connection_id} to verify and apply the event as that connection
		// Stripe webhook endpoint: POST /v1/webhooks/stripe/{tenant_id}/{environment_id}
		webhooks.POST("/stripe/:tenant_id/:environment_id", handlers.Webhook.HandleStripeWebhook)
		// HubSpot webhook endpoint: POST /v1/webhooks/hubspot/{tenant_id}/{environment_id}
		webhooks.POST("/hubspot/:tenant_id/:environment_id", handlers.Webhook.HandleHubSpotWebhook)
		// Razorpay webhook endpoint: POST /v1/webhooks/razorpay/{tenant_id}/{environment_id}
		webhooks.POST("/razorpay/:tenant_id/:environment_id", handlers.Webhook.HandleRazorpayWebhook)
		// Chargebee webhook endpoint: POST /v1/webhooks/chargebee/{tenant_id}/{environment_id}
		webhooks.POST("/chargebee/:tenant_id/:environment_id", handlers.Webhook.HandleChargebeeWebhook)
		// QuickBooks webhook endpoint: POST /v1/webhooks/quickbooks/{tenant_id}/{environment_id}
		webhooks.POST("/quickbooks/:tenant_id/:environment_id", handlers.Webhook.HandleQuickBooksWebhook)
		// Nomod webhook endpoint: POST /v1/webhooks/nomod/{tenant_id}/{environment_id}
		webhooks.POST("/nomod/:tenant_id/:environment_id", handlers.Webhook.HandleNomodWebhook)
		// Moyasar webhook endpoint: POST /v1/webhooks/moyasar/{tenant_id}/{environment_id}
		webhooks.POST("/moyasar/:tenant_id/:environment_id", handlers.Webhook.HandleMoyasarWebhook)
		// Paddle webhook endpoint: POST /v1/webhooks/paddle/{tenant_id}/{environment_id}
		webhooks.POST("/paddle/:tenant_id/:environment_id", handlers.Webhook.HandlePaddleWebhook)
		// Zoho Books webhook endpoint: POST /v1/webhooks/zoho_books/{tenant_id}/{environment_id}
		webhooks.POST("/zoho_books/:tenant_id/:environment_id", handlers.Webhook.HandleZohoBooksWebhook)
		// Whop webhook endpoint: POST /v1/webhooks/whop/{tenant_id}/{environment_id}
		webhooks.POST("/whop/:tenant_id/:environment_id", handlers.Webhook.HandleWhopWebhook)
	}

	// Email delivery events: POST /v1/webhooks/email/{provider}. One URL per deployment serves every
	// tenant, so it has no tenant in the path and skips WebhookLoggingMiddleware (bodies hold customer emails).
	v1Public.POST("/webhooks/email/:provider",
		middleware.WebhookBodyLimitMiddleware(middleware.MaxWebhookBodyBytes),
		middleware.WebhookActorMiddleware,
		handlers.Webhook.HandleEmailWebhook)

	// Settings routes.
	//
	// Writes require a super admin: the route is shared by every settings key,
	// and one of them decides how people authenticate — a SAML configuration
	// names the identity provider the tenant trusts, so anyone who can change it
	// can have themselves provisioned into the tenant.
	//
	// Reads keep the ordinary setting:read permission. Most settings are
	// configuration the dashboard shows to any member, and requiring an
	// administrator to read an invoice prefix helps nobody. saml_config is the
	// exception and is refused to non-administrators in the service, where the
	// key is known.
	settings := v1Private.Group("/settings")
	{
		settings.GET("/:key", read(types.EntitySetting, types.ActionRead), handlers.Settings.GetSettingByKey)
		settings.PUT("/:key", write(types.EntitySetting, types.ActionWrite, superAdminOnly), handlers.Settings.UpdateSettingByKey)
		settings.DELETE("/:key", write(types.EntitySetting, types.ActionWrite, superAdminOnly), handlers.Settings.DeleteSettingByKey)
	}

	// Alert routes
	alert := v1Private.Group("/alerts")
	{
		// list alert logs by filter
		alert.POST("/search", read(types.EntityAlertSettings, types.ActionRead), handlers.AlertLogsHandler.QueryAlertLogs)
	}

	// Alert settings routes (subscription / subscription line item / group spend alerts)
	alertSetting := alert.Group("/setting")
	{
		alertSetting.POST("", write(types.EntityAlertSettings, types.ActionWrite), handlers.AlertSettingsHandler.CreateAlertSettings)
		alertSetting.POST("/search", read(types.EntityAlertSettings, types.ActionRead), handlers.AlertSettingsHandler.QueryAlertSettings)
		alertSetting.GET("/:id", read(types.EntityAlertSettings, types.ActionRead), handlers.AlertSettingsHandler.GetAlertSettings)
		alertSetting.PUT("/:id", write(types.EntityAlertSettings, types.ActionWrite), handlers.AlertSettingsHandler.UpdateAlertSettings)
		alertSetting.DELETE("/:id", write(types.EntityAlertSettings, types.ActionWrite), handlers.AlertSettingsHandler.DeleteAlertSettings)
	}

	// RBAC routes
	rbac := v1Private.Group("/rbac/roles")
	{
		rbac.GET("", handlers.RBAC.ListRoles)
		rbac.GET("/:id", handlers.RBAC.GetRole)
	}

	// OAuth routes
	oauth := v1Private.Group("/oauth")
	{
		oauth.POST("/init", write(types.EntityOAuth, types.ActionWrite), handlers.OAuth.InitiateOAuth)
		oauth.POST("/complete", write(types.EntityOAuth, types.ActionWrite), handlers.OAuth.CompleteOAuth)
	}

	// Dashboard routes
	dashboardRoutes := v1Private.Group("/dashboard")
	{
		dashboardRoutes.POST("/revenues", read(types.EntityAnalytics, types.ActionRead), handlers.Dashboard.GetRevenues)
		dashboardRoutes.POST("/revenue-dashboard", read(types.EntityAnalytics, types.ActionRead), handlers.Dashboard.GetRevenueDashboard)
	}

	// Workflow monitoring routes.
	// These expose Temporal workflow history, which embeds third-party (Stripe,
	// QuickBooks, Zoho) error payloads, so they are gated on workflow:read even
	// though they are reads. Search and batch are POST for their request bodies
	// but are read-only, hence ActionRead rather than ActionWrite.
	workflows := v1Private.Group("/workflows")
	{
		workflows.POST("/search", read(types.EntityWorkflow, types.ActionRead), handlers.Workflow.QueryWorkflows)
		workflows.POST("/batch", read(types.EntityWorkflow, types.ActionRead), handlers.Workflow.GetWorkflowsBatch)
		workflows.GET("/:workflow_id/:run_id/summary", read(types.EntityWorkflow, types.ActionRead), handlers.Workflow.GetWorkflowSummary)
		workflows.GET("/:workflow_id/:run_id/timeline", read(types.EntityWorkflow, types.ActionRead), handlers.Workflow.GetWorkflowTimeline)
		workflows.GET("/:workflow_id/:run_id", read(types.EntityWorkflow, types.ActionRead), handlers.Workflow.GetWorkflowDetails)
	}

	return router
}

// newEngine routes on the escaped path so a percent-encoded slash in an ID
// (e.g. an external_id) stays inside one path segment and is decoded into the param.
// Gin's own unescaping uses query rules (turning "+" into a space), so params are
// decoded with path rules instead.
func newEngine() *gin.Engine {
	engine := gin.New()
	engine.UseRawPath = true
	engine.UnescapePathValues = false
	engine.Use(unescapeRawPathParams)
	return engine
}

// unescapeRawPathParams decodes params only when gin routed on RawPath; otherwise
// they come from the already-decoded URL.Path and must not be decoded twice.
func unescapeRawPathParams(c *gin.Context) {
	if c.Request.URL.RawPath != "" {
		for i := range c.Params {
			if v, err := url.PathUnescape(c.Params[i].Value); err == nil {
				c.Params[i].Value = v
			}
		}
	}
	c.Next()
}
