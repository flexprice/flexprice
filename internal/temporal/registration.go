package temporal

import (
	"fmt"

	"github.com/flexprice/flexprice/internal/clickhouse"
	domainsystemevent "github.com/flexprice/flexprice/internal/domain/systemevent"
	"github.com/flexprice/flexprice/internal/ee/service"
	banktransactionsvc "github.com/flexprice/flexprice/internal/ee/service/banktransaction"
	"github.com/flexprice/flexprice/internal/ee/service/collections"
	contractsvc "github.com/flexprice/flexprice/internal/ee/service/contract"
	"github.com/flexprice/flexprice/internal/ee/service/revenue"
	"github.com/flexprice/flexprice/internal/ee/service/selfbilling"
	workflowsvc "github.com/flexprice/flexprice/internal/ee/service/workflows"
	workflowCustomerActivities "github.com/flexprice/flexprice/internal/ee/service/workflows/activities/customer"
	workflowSubscriptionActivities "github.com/flexprice/flexprice/internal/ee/service/workflows/activities/subscription"
	workflowRunActivities "github.com/flexprice/flexprice/internal/ee/service/workflows/activities/workflowrun"
	"github.com/flexprice/flexprice/internal/ee/service/workflows/runner"
	"github.com/flexprice/flexprice/internal/integration/awsmarketplace"
	"github.com/flexprice/flexprice/internal/integration/azuremarketplace"
	"github.com/flexprice/flexprice/internal/integration/gcpmarketplace"
	addonActivities "github.com/flexprice/flexprice/internal/temporal/activities/addon"
	alertActivities "github.com/flexprice/flexprice/internal/temporal/activities/alerts"
	arrActivities "github.com/flexprice/flexprice/internal/temporal/activities/arr"
	bankTransactionActivities "github.com/flexprice/flexprice/internal/temporal/activities/banktransaction"
	billingEntityActivities "github.com/flexprice/flexprice/internal/temporal/activities/billingentity"
	chargebeeActivities "github.com/flexprice/flexprice/internal/temporal/activities/chargebee"
	contractActivities "github.com/flexprice/flexprice/internal/temporal/activities/contract"
	cronActivities "github.com/flexprice/flexprice/internal/temporal/activities/cron"
	customerActivities "github.com/flexprice/flexprice/internal/temporal/activities/customer"
	dlqActivities "github.com/flexprice/flexprice/internal/temporal/activities/dlq"
	dunningActivities "github.com/flexprice/flexprice/internal/temporal/activities/dunning"
	environmentActivities "github.com/flexprice/flexprice/internal/temporal/activities/environment"
	eventsActivities "github.com/flexprice/flexprice/internal/temporal/activities/events"
	exportActivities "github.com/flexprice/flexprice/internal/temporal/activities/export"
	hubspotActivities "github.com/flexprice/flexprice/internal/temporal/activities/hubspot"
	invoiceActivities "github.com/flexprice/flexprice/internal/temporal/activities/invoice"
	marketplaceActivities "github.com/flexprice/flexprice/internal/temporal/activities/marketplace"
	moyasarActivities "github.com/flexprice/flexprice/internal/temporal/activities/moyasar"
	nomodActivities "github.com/flexprice/flexprice/internal/temporal/activities/nomod"
	paddleActivities "github.com/flexprice/flexprice/internal/temporal/activities/paddle"
	planActivities "github.com/flexprice/flexprice/internal/temporal/activities/plan"
	prepareProcessedEventsActivities "github.com/flexprice/flexprice/internal/temporal/activities/prepareprocessedevents"
	productActivities "github.com/flexprice/flexprice/internal/temporal/activities/product"
	qbActivities "github.com/flexprice/flexprice/internal/temporal/activities/quickbooks"
	razorpayActivities "github.com/flexprice/flexprice/internal/temporal/activities/razorpay"
	stripeActivities "github.com/flexprice/flexprice/internal/temporal/activities/stripe"
	subscriptionActivities "github.com/flexprice/flexprice/internal/temporal/activities/subscription"
	tabsActivities "github.com/flexprice/flexprice/internal/temporal/activities/tabs"
	taskActivities "github.com/flexprice/flexprice/internal/temporal/activities/task"
	whopActivities "github.com/flexprice/flexprice/internal/temporal/activities/whop"
	workflowActivities "github.com/flexprice/flexprice/internal/temporal/activities/workflow"
	zohoActivities "github.com/flexprice/flexprice/internal/temporal/activities/zoho"
	temporalService "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/temporal/workflows"
	cronWorkflows "github.com/flexprice/flexprice/internal/temporal/workflows/cron"
	dlqWorkflows "github.com/flexprice/flexprice/internal/temporal/workflows/dlq"
	dunningWorkflows "github.com/flexprice/flexprice/internal/temporal/workflows/dunning"
	eventsWorkflows "github.com/flexprice/flexprice/internal/temporal/workflows/events"
	exportWorkflows "github.com/flexprice/flexprice/internal/temporal/workflows/export"
	invoiceWorkflows "github.com/flexprice/flexprice/internal/temporal/workflows/invoice"
	subscriptionWorkflows "github.com/flexprice/flexprice/internal/temporal/workflows/subscription"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/webhook"
)

// WorkerConfig defines the configuration for a specific task queue worker
type WorkerConfig struct {
	TaskQueue  types.TemporalTaskQueue
	Workflows  []interface{}
	Activities []interface{}
}

// cronActivityBundle groups activities registered on the Temporal "cron" task queue only.
type cronActivityBundle struct {
	creditGrant                  *cronActivities.CreditGrantActivities
	subscription                 *cronActivities.SubscriptionCronActivities
	walletCreditExpiry           *cronActivities.WalletCreditExpiryActivities
	webhookOutboundRetry         *cronActivities.WebhookOutboundRetryActivities
	paddleInvoicePullSync        *cronActivities.PaddleInvoicePullSyncActivities
	moyasarAuthPaymentSettlement *cronActivities.MoyasarAuthPaymentSettlementActivities
	razorpayPaymentStatusSync    *cronActivities.RazorpayPaymentStatusSyncActivities
	checkoutSessionExpiry        *cronActivities.CheckoutSessionExpiryActivities
	marketplaceSnapshot          *marketplaceActivities.SnapshotActivities
	marketplaceReport            *marketplaceActivities.ReportActivities
	dailyDraftAndCompute         *cronActivities.DailyDraftAndComputeActivities
	revenueRollup                *cronActivities.RevenueRollupActivities
	meterUsageOptimize           *cronActivities.MeterUsageOptimizeActivities
	revenueRecognition           *cronActivities.RevenueRecognitionActivities
	selfBillingHourly            *cronActivities.SelfBillingHourlyActivities
	usageCheckpoint              *cronActivities.UsageCheckpointActivities
	commitment                   *cronActivities.CommitmentCronActivities
	emailDispatch                *cronActivities.EmailDispatchActivities
	invoiceOverdue               *cronActivities.InvoiceOverdueActivities
	staleExportSweep             *cronActivities.StaleExportSweepActivities
	arrReplay                    *cronActivities.ARRReplayActivities
}

// RegisterWorkflowsAndActivities registers all workflows and activities with the temporal service
func RegisterWorkflowsAndActivities(
	temporalService temporalService.TemporalService,
	params service.ServiceParams,
	webhookService *webhook.WebhookService,
	chStore *clickhouse.ClickHouseStore,
	contractIngest contractsvc.ContractIngestService,
	bankTransactions banktransactionsvc.BankTransactionService,
	systemEventRepo domainsystemevent.Repository,
) error {
	// Create workflow tracking activity (follows standard activity pattern)
	workflowTrackingActivities := workflowActivities.NewWorkflowTrackingActivities(
		params,
		params.WorkflowExecutionRepo,
		params.Logger,
	)

	// Create activity instances with dependencies
	planService := service.NewPlanService(params)
	planActivities := planActivities.NewPlanActivities(planService, params.Logger)

	addonService := service.NewAddonService(params)
	addonActivities := addonActivities.NewAddonActivities(addonService, params.Logger)

	prepareEventsActivities := prepareProcessedEventsActivities.NewPrepareProcessedEventsActivities(params)

	taskService := service.NewTaskService(params)
	taskActivities := taskActivities.NewTaskActivities(taskService, params.Logger)

	// QuickBooks price sync activities
	qbPriceSyncActivities := qbActivities.NewQuickBooksPriceSyncActivities(
		params.IntegrationFactory,
		params.ConnectionRepo,
		params.PlanRepo,
		params.PriceRepo,
		params.Logger,
	)

	// Export activities
	taskActivity := exportActivities.NewTaskActivity(params.TaskRepo, params.Logger)

	scheduledTaskActivity := exportActivities.NewScheduledTaskActivity(
		params.ScheduledTaskRepo,
		params.TaskRepo,
		params.Logger,
	)

	// Meter usage service satisfies UsageAnalyticsGetter for the usage_analytics
	// entity type export path.
	meterUsageService := service.NewMeterUsageService(params)

	entityScope := service.NewBillingEntityService(params)

	// Create wallet service for credit usage export
	walletService := service.NewWalletService(params)
	exportActivity := exportActivities.NewExportActivity(
		params.MeterUsageRepo,
		params.PriceRepo,
		params.InvoiceRepo,
		params.WalletRepo,
		walletService,
		params.CustomerRepo,
		params.ConnectionRepo,
		params.IntegrationFactory,
		params.StorageResolver,
		params.Config,
		params.Logger,
		meterUsageService,
		params.EventRepo,
		params.SubscriptionLineItemRepo,
		params.CommitmentRepo,
		params.RevenueFactRepo,
		service.NewAnalyticsService(params),
	)

	deliveryActivity := exportActivities.NewDeliveryActivity(
		params.EmailProvider,
		params.UserRepo,
		params.RedisCache,
		params.TaskRepo,
		params.Config,
		params.Logger,
	)

	// HubSpot activities - clean and simple, delegates to existing services
	hubspotDealSyncActivities := hubspotActivities.NewDealSyncActivities(
		params.IntegrationFactory,
		entityScope,
		params.Logger,
	)

	hubspotInvoiceSyncActivities := hubspotActivities.NewInvoiceSyncActivities(
		params.IntegrationFactory,
		entityScope,
		params.Logger,
	)

	subscriptionService := service.NewSubscriptionService(params)

	arrService := service.NewARRService(params)
	productService := service.NewProductService(params)
	productActivities := productActivities.NewProductActivities(productService, arrService, params.Logger)
	arrActs := arrActivities.NewARRActivities(params.SubRepo, systemEventRepo, arrService, params.Logger)

	scheduleBillingActivities := subscriptionActivities.NewSubscriptionActivities(subscriptionService)
	billingActivities := subscriptionActivities.NewBillingActivities(
		subscriptionService,
		params,
		params.Logger,
	)

	invoiceActs := invoiceActivities.NewInvoiceActivities(
		params,
		params.Logger,
	)

	hubspotQuoteSyncActivities := hubspotActivities.NewQuoteSyncActivities(
		params.IntegrationFactory,
		entityScope,
		params.Logger,
	)

	// Nomod activities - need to create customer service
	customerService := service.NewCustomerService(params)
	nomodInvoiceSyncActivities := nomodActivities.NewInvoiceSyncActivities(
		params.IntegrationFactory,
		customerService,
		entityScope,
		params.Logger,
	)
	nomodCustomerSyncActivities := nomodActivities.NewCustomerSyncActivities(
		params.IntegrationFactory,
		customerService,
		entityScope,
		params.Logger,
	)

	// Whop activities
	whopInvoiceSyncActivities := whopActivities.NewInvoiceSyncActivities(
		params.IntegrationFactory,
		customerService,
		entityScope,
		params.Logger,
	)

	// Moyasar activities
	moyasarInvoiceService := service.NewInvoiceService(params)
	moyasarInvoiceSyncActivities := moyasarActivities.NewInvoiceSyncActivities(
		params.IntegrationFactory,
		customerService,
		moyasarInvoiceService,
		entityScope,
		params.Logger,
	)

	// Paddle activities
	paddleInvoiceSyncActivities := paddleActivities.NewInvoiceSyncActivities(
		params.IntegrationFactory,
		customerService,
		entityScope,
		params.Logger,
	)
	paddleCustomerSyncActivities := paddleActivities.NewCustomerSyncActivities(
		params.IntegrationFactory,
		customerService,
		params.InvoiceRepo,
		entityScope,
		params.Logger,
	)
	paddleSubscriptionSyncActivities := paddleActivities.NewSubscriptionSyncActivities(
		params.IntegrationFactory,
		entityScope,
		params.Logger,
	)

	// Stripe/Razorpay/Chargebee/QuickBooks invoice sync activities
	stripeInvoiceSyncActivities := stripeActivities.NewInvoiceSyncActivities(
		params,
		entityScope,
		params.Logger,
	)
	stripeCustomerSyncActivities := stripeActivities.NewCustomerSyncActivities(
		params.IntegrationFactory,
		customerService,
		entityScope,
		params.Logger,
	)
	razorpayInvoiceSyncActivities := razorpayActivities.NewInvoiceSyncActivities(
		params,
		entityScope,
		params.Logger,
	)
	razorpayCustomerSyncActivities := razorpayActivities.NewCustomerSyncActivities(
		params.IntegrationFactory,
		customerService,
		entityScope,
		params.Logger,
	)
	chargebeeInvoiceSyncActivities := chargebeeActivities.NewInvoiceSyncActivities(
		params,
		entityScope,
		params.Logger,
	)
	chargebeeCustomerSyncActivities := chargebeeActivities.NewCustomerSyncActivities(
		params.IntegrationFactory,
		entityScope,
		params.Logger,
	)
	qbInvoiceSyncActivities := qbActivities.NewQuickBooksInvoiceSyncActivities(
		params,
		entityScope,
		params.Logger,
	)
	qbCustomerSyncActivities := qbActivities.NewQuickBooksCustomerSyncActivities(
		params.IntegrationFactory,
		customerService,
		entityScope,
		params.Logger,
	)
	zohoInvoiceSyncActivities := zohoActivities.NewInvoiceSyncActivities(
		params.IntegrationFactory,
		entityScope,
		params.Logger,
	)
	zohoCreditNoteSyncActivities := zohoActivities.NewCreditNoteSyncActivities(
		params.IntegrationFactory,
		entityScope,
		params.CreditNoteRepo,
		params.RefundRepo,
		params.Logger,
	)
	tabsInvoiceSyncActivities := tabsActivities.NewInvoiceSyncActivities(
		params.IntegrationFactory,
		entityScope,
		params.Logger,
	)
	contractExtractionActivities := contractActivities.NewExtractionActivities(
		contractIngest,
		params.Logger,
	)
	bankStatementClassificationActivities := bankTransactionActivities.NewClassificationActivities(bankTransactions)

	// Customer activities
	customerActivities := customerActivities.NewCustomerActivities(
		params,
		params.Logger,
	)

	// Meter-usage-driven alert activities (spend-breach + wallet-balance checks).
	// Registered on TemporalTaskQueueWorkflows alongside CustomerOnboardingWorkflow;
	// both are event-driven, low-frequency-per-customer, short-lived workflows.
	alertActs := alertActivities.NewAlertActivities(params, params.Logger)

	// Environment clone activities
	envActivities := environmentActivities.NewEnvironmentActivities(params)

	beActivities := billingEntityActivities.NewBillingEntityActivities(params)
	dunningActs := dunningActivities.NewDunningActivities(collections.NewDunningService(params))
	workflowRunService := workflowsvc.NewRunService(params)
	lifecycle := workflowRunActivities.NewWorkflowRunActivities(workflowRunService)
	customerActions := workflowsvc.NewCustomerActions(service.NewCustomerService(params), workflowRunService)
	customerWorkflowActs := workflowCustomerActivities.NewCustomerActivities(customerActions)
	subscriptionActions := workflowsvc.NewSubscriptionActions(params, subscriptionService, workflowRunService)
	subscriptionWorkflowActs := workflowSubscriptionActivities.NewSubscriptionActivities(subscriptionActions)
	workflowRunActivityFuncs := []interface{}{
		lifecycle.MarkWorkflowRunStartedActivity,
		lifecycle.FinishWorkflowRunActivity,
		customerWorkflowActs.FindOrCreateCustomerActivity,
		subscriptionWorkflowActs.ChangePlanActivity,
	}

	// Reprocess raw events activities
	rawEventsReprocessingService := service.NewRawEventsReprocessingService(params)
	reprocessRawEventsActivities := eventsActivities.NewReprocessRawEventsActivities(rawEventsReprocessingService, params.Logger)

	// DLQ replay activities
	dlqReplayService := service.NewDLQReplayService(params)
	replayDLQActivities := dlqActivities.NewReplayDLQActivities(dlqReplayService)

	// Cron workflow activities (reuses subscriptionService and walletService from above)
	creditGrantService := service.NewCreditGrantService(params)
	tenantService := service.NewTenantService(params)
	envAccessService := service.NewEnvAccessService(params.Config)
	settingsService := service.NewSettingsService(params)
	environmentService := service.NewEnvironmentService(params.EnvironmentRepo, envAccessService, settingsService, params)
	eventDeletionActivities := eventsActivities.NewEventDeletionActivities(
		service.NewEventDeletionService(params), tenantService, environmentService, params.Logger)
	// Marketplace activities
	awsMarketplaceClient := awsmarketplace.NewClient(params.Config, params.Logger)
	gcpMarketplaceClient := gcpmarketplace.NewClient(params.Config, params.Logger)
	azureMarketplaceClient := azuremarketplace.NewClient(params.Logger)
	// One reporter shared by both the scheduled reporting cron and the cancellation flush, so the two
	// report through identical per-provider code.
	mktplaceReporter := marketplaceActivities.NewMarketplaceReporter(
		params,
		awsMarketplaceClient,
		gcpMarketplaceClient,
		azureMarketplaceClient,
		params.Logger,
	)
	marketplaceSnapshotActivities := marketplaceActivities.NewSnapshotActivities(params, params.Logger)
	marketplaceReportActivities := marketplaceActivities.NewReportActivities(params, mktplaceReporter, params.Logger)
	marketplaceFlushActivities := marketplaceActivities.NewFlushActivities(params, mktplaceReporter, entityScope, params.Logger)

	cronBundle := &cronActivityBundle{
		creditGrant:                  cronActivities.NewCreditGrantActivities(creditGrantService, params.Logger),
		subscription:                 cronActivities.NewSubscriptionCronActivities(subscriptionService, params.Logger),
		walletCreditExpiry:           cronActivities.NewWalletCreditExpiryActivities(walletService, tenantService, environmentService, params.Logger),
		webhookOutboundRetry:         cronActivities.NewWebhookOutboundRetryActivities(webhookService, params.Logger),
		paddleInvoicePullSync:        cronActivities.NewPaddleInvoicePullSyncActivities(params.InvoiceRepo, temporalService, params.Logger),
		moyasarAuthPaymentSettlement: cronActivities.NewMoyasarAuthPaymentSettlementActivities(params.IntegrationFactory, params.PaymentRepo, entityScope, params.Logger),
		razorpayPaymentStatusSync:    cronActivities.NewRazorpayPaymentStatusSyncActivities(params.PaymentRepo, service.NewPaymentService(params), params.Logger),
		checkoutSessionExpiry:        cronActivities.NewCheckoutSessionExpiryActivities(service.NewCheckoutSessionService(params), params.Logger),
		marketplaceSnapshot:          marketplaceSnapshotActivities,
		marketplaceReport:            marketplaceReportActivities,
		dailyDraftAndCompute:         cronActivities.NewDailyDraftAndComputeActivities(service.NewInvoiceService(params), subscriptionService, params.Logger),
		revenueRollup:                cronActivities.NewRevenueRollupActivities(revenue.New(params), params.Config, params.Logger),
		meterUsageOptimize:           cronActivities.NewMeterUsageOptimizeActivities(chStore.GetConn(), params.Config),
		revenueRecognition:           cronActivities.NewRevenueRecognitionActivities(params.RevenueRecognitionService, params.BillingAccountingService, params.AccountingService, settingsService, params.Logger),
		selfBillingHourly:            cronActivities.NewSelfBillingHourlyActivities(selfbilling.New(params), params.Logger),
		usageCheckpoint:              cronActivities.NewUsageCheckpointActivities(service.NewUsageCheckpointService(params), params.Config, params.Logger),
		commitment:                   cronActivities.NewCommitmentCronActivities(service.NewCommitmentService(params), params.Logger),
		emailDispatch:                cronActivities.NewEmailDispatchActivities(service.NewEmailNotificationService(params), params.Logger),
		invoiceOverdue:               cronActivities.NewInvoiceOverdueActivities(service.NewInvoiceService(params), params.Logger),
		staleExportSweep:             cronActivities.NewStaleExportSweepActivities(params.TaskRepo, params.ScheduledTaskRepo, params.Logger),
		arrReplay:                    cronActivities.NewARRReplayActivities(arrService, params.Logger),
	}

	// Get all task queues and register workflows/activities for each
	for _, taskQueue := range types.GetAllTaskQueues() {
		config := buildWorkerConfig(
			taskQueue,
			workflowTrackingActivities,
			planActivities,
			addonActivities,
			productActivities,
			prepareEventsActivities,
			taskActivities,
			taskActivity,
			scheduledTaskActivity,
			exportActivity,
			deliveryActivity,
			hubspotDealSyncActivities,
			hubspotInvoiceSyncActivities,
			hubspotQuoteSyncActivities,
			qbPriceSyncActivities,
			nomodInvoiceSyncActivities,
			nomodCustomerSyncActivities,
			whopInvoiceSyncActivities,
			moyasarInvoiceSyncActivities,
			paddleInvoiceSyncActivities,
			paddleCustomerSyncActivities,
			paddleSubscriptionSyncActivities,
			stripeInvoiceSyncActivities,
			stripeCustomerSyncActivities,
			razorpayInvoiceSyncActivities,
			razorpayCustomerSyncActivities,
			chargebeeInvoiceSyncActivities,
			chargebeeCustomerSyncActivities,
			qbInvoiceSyncActivities,
			qbCustomerSyncActivities,
			zohoInvoiceSyncActivities,
			tabsInvoiceSyncActivities,
			contractExtractionActivities,
			bankStatementClassificationActivities,
			customerActivities,
			scheduleBillingActivities,
			billingActivities,
			invoiceActs,
			reprocessRawEventsActivities,
			eventDeletionActivities,
			replayDLQActivities,
			envActivities,
			beActivities,
			dunningActs,
			workflowRunActivityFuncs,
			cronBundle,
			alertActs,
			marketplaceFlushActivities,
			zohoCreditNoteSyncActivities,
			arrActs,
		)
		if err := registerWorker(temporalService, config); err != nil {
			return fmt.Errorf("failed to register worker for task queue %s: %w", taskQueue, err)
		}
	}

	return nil
}

// buildWorkerConfig creates a worker configuration for a specific task queue
func buildWorkerConfig(
	taskQueue types.TemporalTaskQueue,
	workflowTrackingActivities *workflowActivities.WorkflowTrackingActivities,
	planActivities *planActivities.PlanActivities,
	addonActivities *addonActivities.AddonActivities,
	productActivities *productActivities.ProductActivities,
	prepareEventsActivities *prepareProcessedEventsActivities.PrepareProcessedEventsActivities,
	taskActivities *taskActivities.TaskActivities,
	taskActivity *exportActivities.TaskActivity,
	scheduledTaskActivity *exportActivities.ScheduledTaskActivity,
	exportActivity *exportActivities.ExportActivity,
	deliveryActivity *exportActivities.DeliveryActivity,
	hubspotDealSyncActivities *hubspotActivities.DealSyncActivities,
	hubspotInvoiceSyncActivities *hubspotActivities.InvoiceSyncActivities,
	hubspotQuoteSyncActivities *hubspotActivities.QuoteSyncActivities,
	qbPriceSyncActivities *qbActivities.QuickBooksPriceSyncActivities,
	nomodInvoiceSyncActivities *nomodActivities.InvoiceSyncActivities,
	nomodCustomerSyncActivities *nomodActivities.CustomerSyncActivities,
	whopInvoiceSyncActivities *whopActivities.InvoiceSyncActivities,
	moyasarInvoiceSyncActivities *moyasarActivities.InvoiceSyncActivities,
	paddleInvoiceSyncActivities *paddleActivities.InvoiceSyncActivities,
	paddleCustomerSyncActivities *paddleActivities.CustomerSyncActivities,
	paddleSubscriptionSyncActivities *paddleActivities.SubscriptionSyncActivities,
	stripeInvoiceSyncActivities *stripeActivities.InvoiceSyncActivities,
	stripeCustomerSyncActivities *stripeActivities.CustomerSyncActivities,
	razorpayInvoiceSyncActivities *razorpayActivities.InvoiceSyncActivities,
	razorpayCustomerSyncActivities *razorpayActivities.CustomerSyncActivities,
	chargebeeInvoiceSyncActivities *chargebeeActivities.InvoiceSyncActivities,
	chargebeeCustomerSyncActivities *chargebeeActivities.CustomerSyncActivities,
	qbInvoiceSyncActivities *qbActivities.QuickBooksInvoiceSyncActivities,
	qbCustomerSyncActivities *qbActivities.QuickBooksCustomerSyncActivities,
	zohoInvoiceSyncActivities *zohoActivities.InvoiceSyncActivities,
	tabsInvoiceSyncActivities *tabsActivities.InvoiceSyncActivities,
	contractExtractionActivities *contractActivities.ExtractionActivities,
	bankStatementClassificationActivities *bankTransactionActivities.ClassificationActivities,
	customerActivities *customerActivities.CustomerActivities,
	scheduleBillingActivities *subscriptionActivities.SubscriptionActivities,
	billingActivities *subscriptionActivities.BillingActivities,
	invoiceActs *invoiceActivities.InvoiceActivities,
	reprocessRawEventsActivities *eventsActivities.ReprocessRawEventsActivities,
	eventDeletionActivities *eventsActivities.EventDeletionActivities,
	replayDLQActivities *dlqActivities.ReplayDLQActivities,
	envActivities *environmentActivities.EnvironmentActivities,
	beActivities *billingEntityActivities.BillingEntityActivities,
	dunningActs *dunningActivities.DunningActivities,
	workflowRunActivityFuncs []interface{},
	cron *cronActivityBundle,
	alertActs *alertActivities.AlertActivities,
	marketplaceFlushActivities *marketplaceActivities.FlushActivities,
	zohoCreditNoteSyncActivities *zohoActivities.CreditNoteSyncActivities,
	arrActs *arrActivities.ARRActivities,
) WorkerConfig {
	workflowsList := []interface{}{}
	// Add tracking activity to all task queues
	activitiesList := []interface{}{
		workflowTrackingActivities.TrackWorkflowStart,
		workflowTrackingActivities.TrackWorkflowEnd,
	}

	switch taskQueue {
	case types.TemporalTaskQueueTask:
		workflowsList = append(workflowsList,
			workflows.TaskProcessingWorkflow,
			workflows.HubSpotDealSyncWorkflow,
			workflows.HubSpotInvoiceSyncWorkflow,
			workflows.HubSpotQuoteSyncWorkflow,
			workflows.NomodInvoiceSyncWorkflow,
			workflows.WhopInvoiceSyncWorkflow,
			workflows.WhopInvoiceMarkPaidWorkflow,
			workflows.MoyasarInvoiceSyncWorkflow,
			workflows.PaddleInvoiceSyncWorkflow,
			workflows.PaddleInvoicePullSyncWorkflow,
			workflows.StripeInvoiceSyncWorkflow,
			workflows.RazorpayInvoiceSyncWorkflow,
			workflows.ChargebeeInvoiceSyncWorkflow,
			workflows.QuickBooksInvoiceSyncWorkflow,
			workflows.ZohoBooksInvoiceSyncWorkflow,
			workflows.ZohoBooksInvoiceMarkPaidWorkflow,
			workflows.ZohoBooksCreditNoteSyncWorkflow,
			workflows.TabsInvoiceSyncWorkflow,
			workflows.ContractExtractionWorkflow,
			workflows.BankStatementClassificationWorkflow,
			workflows.StripeCustomerSyncWorkflow,
			workflows.RazorpayCustomerSyncWorkflow,
			workflows.ChargebeeCustomerSyncWorkflow,
			workflows.QuickBooksCustomerSyncWorkflow,
			workflows.NomodCustomerSyncWorkflow,
			workflows.PaddleCustomerSyncWorkflow,
			workflows.PaddleSubscriptionSyncWorkflow,
			workflows.PrepareProcessedEventsWorkflow,
		)
		activitiesList = append(activitiesList,
			taskActivities.ProcessTask,
			hubspotDealSyncActivities.CreateLineItems,
			hubspotDealSyncActivities.UpdateDealAmount,
			hubspotInvoiceSyncActivities.SyncInvoiceToHubSpot,
			hubspotQuoteSyncActivities.CreateQuoteAndLineItems,
			nomodInvoiceSyncActivities.SyncInvoiceToNomod,
			whopInvoiceSyncActivities.SyncInvoiceToWhop,
			whopInvoiceSyncActivities.MarkWhopInvoicePaid,
			moyasarInvoiceSyncActivities.SyncInvoiceToMoyasar,
			paddleInvoiceSyncActivities.SyncInvoiceToPaddle,
			paddleInvoiceSyncActivities.PullAndUpdatePaddleInvoice,
			stripeInvoiceSyncActivities.SyncInvoiceToStripe,
			razorpayInvoiceSyncActivities.SyncInvoiceToRazorpay,
			chargebeeInvoiceSyncActivities.SyncInvoiceToChargebee,
			qbInvoiceSyncActivities.SyncInvoiceToQuickBooks,
			zohoInvoiceSyncActivities.SyncInvoiceToZoho,
			zohoInvoiceSyncActivities.MarkZohoBooksInvoicePaid,
			zohoCreditNoteSyncActivities.SyncCreditNoteToZoho,
			tabsInvoiceSyncActivities.SyncInvoiceToTabs,
			contractExtractionActivities.ExtractContract,
			contractExtractionActivities.MarkContractExtractionFailed,
			contractExtractionActivities.MatchContractCustomer,
			contractExtractionActivities.MarkCustomerMatchUnavailable,
			bankStatementClassificationActivities.ClassifyBankStatement,
			bankStatementClassificationActivities.MarkBankStatementSuggestionFailed,
			invoiceActs.PublishInvoiceSyncWebhookActivity,
			stripeCustomerSyncActivities.SyncCustomerToStripe,
			razorpayCustomerSyncActivities.SyncCustomerToRazorpay,
			chargebeeCustomerSyncActivities.SyncCustomerToChargebee,
			qbCustomerSyncActivities.SyncCustomerToQuickBooks,
			nomodCustomerSyncActivities.SyncCustomerToNomod,
			paddleCustomerSyncActivities.SyncCustomerToPaddle,
			paddleCustomerSyncActivities.EnsureCustomerSyncedToPaddle,
			paddleSubscriptionSyncActivities.SyncSubscriptionToPaddle,
			paddleSubscriptionSyncActivities.CheckSubscriptionSyncStatus,
			prepareEventsActivities.CreateFeatureAndPriceActivity,
			prepareEventsActivities.RolloutToSubscriptionsActivity,
		)

	case types.TemporalTaskQueuePrice:
		workflowsList = append(workflowsList,
			workflows.PriceSyncWorkflow,
			workflows.PriceSyncV2Workflow,
			workflows.AddonPriceSyncWorkflow,
			workflows.ProductMoveWorkflow,
			workflows.QuickBooksPriceSyncWorkflow,
		)
		activitiesList = append(activitiesList,
			planActivities.SyncPlanPrices,
			planActivities.SyncPlanPricesV2,
			addonActivities.SyncAddonPrices,
			productActivities.MoveProduct,
			qbPriceSyncActivities.SyncPriceToQuickBooks,
		)

	case types.TemporalTaskQueueExport:
		// Export workflows
		workflowsList = append(workflowsList,
			exportWorkflows.ExecuteExportWorkflow,
		)
		// Export activities
		activitiesList = append(activitiesList,
			taskActivity.CreateTask,
			taskActivity.UpdateTaskStatus,
			taskActivity.CompleteTask,
			scheduledTaskActivity.GetScheduledTaskDetails,
			exportActivity.ExportData,
			exportActivity.ExportDataToDestinations,
			deliveryActivity.SendExportEmails,
			deliveryActivity.RecordDeliveries,
		)
	case types.TemporalTaskQueueSubscription:
		workflowsList = append(
			workflowsList,
			subscriptionWorkflows.ScheduleSubscriptionBillingWorkflow,
			subscriptionWorkflows.ProcessSubscriptionBillingWorkflow,
			invoiceWorkflows.RecalculateInvoiceWorkflow,
			subscriptionWorkflows.MarketplaceSubscriptionFinalUsageFlushWorkflow,
		)
		activitiesList = append(activitiesList,
			// Schedule billing activities
			scheduleBillingActivities.ScheduleBillingActivity,
			// Early cycle invoice activities
			scheduleBillingActivities.ScheduleEarlyCycleInvoicesActivity,
			// Subscription billing period activities
			billingActivities.CheckDraftSubscriptionActivity,
			billingActivities.CalculatePeriodsActivity,
			billingActivities.CreateDraftInvoicesActivity,
			billingActivities.UpdateCurrentPeriodActivity,
			billingActivities.CheckCancellationActivity,
			billingActivities.ProcessPendingPlanChangesActivity,
			billingActivities.TriggerInvoiceWorkflowActivity,
			// Invoice recalculation (v2)
			invoiceActs.RecalculateInvoiceActivity,
			marketplaceFlushActivities.MarketplaceSubscriptionFinalUsageFlushActivity,
			marketplaceFlushActivities.PublishMarketplaceFlushWebhookActivity,
		)

	case types.TemporalTaskQueueARR:
		workflowsList = append(workflowsList, workflows.ARRCompute, workflows.ARRBackfillWorkflow)
		activitiesList = append(activitiesList,
			arrActs.StartARRBackfills,
			arrActs.ListARRSubscriptions,
			arrActs.ComputeARRBatch,
			arrActs.ResolveARRReplayTargets,
		)

	case types.TemporalTaskQueueInvoice:
		workflowsList = append(
			workflowsList,
			invoiceWorkflows.ProcessInvoiceWorkflow,
			invoiceWorkflows.FinalizeDraftInvoiceWorkflow,
			invoiceWorkflows.ScheduleDraftFinalizationWorkflow,
			invoiceWorkflows.ComputeInvoiceWorkflow,
			invoiceWorkflows.DraftAndComputeSubscriptionInvoiceWorkflow,
		)
		activitiesList = append(activitiesList,
			// Invoice workflow activities
			invoiceActs.ComputeInvoiceActivity,
			invoiceActs.CreateDraftForCurrentSubscriptionPeriodActivity,
			invoiceActs.ListPastPeriodDraftsActivity,
			invoiceActs.FinalizeInvoiceActivity,
			// invoiceActs.SyncInvoiceToVendorActivity, // Disabled: FinalizeInvoice publishes
			// WebhookEventInvoiceUpdateFinalized; the integration consumer dispatches sync
			// workflows per-provider, so running this activity would duplicate the sync.
			invoiceActs.AttemptInvoicePaymentActivity,
			// Draft finalization cron activity
			invoiceActs.FinalizeDueDraftsActivity,
		)

	case types.TemporalTaskQueueWorkflows:
		// Customer workflows
		workflowsList = append(workflowsList,
			workflows.CustomerOnboardingWorkflow,
			workflows.PrepareProcessedEventsWorkflow,
			workflows.EnvironmentCloneWorkflow,
			workflows.BillingEntityEnableWorkflow,
			workflows.UsageAlertWorkflow,
			dunningWorkflows.DunningWorkflow,
		)
		activitiesList = append(activitiesList,
			dunningActs.DunningLoadInvoiceActivity,
			dunningActs.DunningStageDraftActivity,
			dunningActs.DunningQueueSendActivity,
			dunningActs.DunningMarkPromiseMissedActivity,
			dunningActs.DunningPauseServicesActivity,
			dunningActs.DunningProjectRunActivity,
			customerActivities.CreateCustomerActivity,
			customerActivities.CreateWalletActivity,
			customerActivities.CreateSubscriptionActivity,
			prepareEventsActivities.CreateFeatureAndPriceActivity,
			prepareEventsActivities.RolloutToSubscriptionsActivity,
			planActivities.SyncPlanPrices,
			envActivities.CloneEnvironmentFeatures,
			envActivities.CloneEnvironmentPlans,
			beActivities.PrepareBillingEntityEnable,
			beActivities.AssignBillingEntityCustomers,
			beActivities.AssignBillingEntityInvoices,
			beActivities.CompleteBillingEntityEnable,
			alertActs.SpendAndEntitlementAlertsActivity,
			alertActs.WalletAlertsActivity,
		)
	case types.TemporalTaskQueueReprocessEvents:
		workflowsList = append(workflowsList,
			eventsWorkflows.ReprocessRawEventsWorkflow,
			dlqWorkflows.ReplayDLQWorkflow,
		)
		activitiesList = append(activitiesList,
			reprocessRawEventsActivities.ReprocessRawEvents,
			replayDLQActivities.ReplayDLQ,
		)

	case types.TemporalTaskQueueEventDeletion:
		workflowsList = append(workflowsList,
			eventsWorkflows.EventDeletionSchedulerWorkflow,
		)
		activitiesList = append(activitiesList,
			eventDeletionActivities,
		)

	case types.TemporalTaskQueueWorkflowRuns:
		workflowsList = append(workflowsList,
			runner.RunWorkflow,
		)
		activitiesList = append(activitiesList, workflowRunActivityFuncs...)

	case types.TemporalTaskQueueCron:
		workflowsList = append(workflowsList,
			cronWorkflows.CreditGrantProcessingWorkflow,
			cronWorkflows.SubscriptionAutoCancellationWorkflow,
			cronWorkflows.SubscriptionOverdueInvoicesWorkflow,
			cronWorkflows.InvoiceOverdueDetectorWorkflow,
			cronWorkflows.WalletCreditExpiryWorkflow,
			cronWorkflows.SubscriptionBillingPeriodsWorkflow,
			cronWorkflows.SubscriptionRenewalDueAlertsWorkflow,
			cronWorkflows.SubscriptionTrialEndDueWorkflow,
			cronWorkflows.OutboundWebhookStaleRetryWorkflow,
			cronWorkflows.AutoInvoiceThresholdBillingWorkflow,
			cronWorkflows.PaddleInvoicePullSyncCronWorkflow,
			cronWorkflows.MoyasarAuthPaymentSettlementWorkflow,
			cronWorkflows.RazorpayPaymentStatusSyncWorkflow,
			cronWorkflows.CheckoutSessionExpiryWorkflow,
			cronWorkflows.MarketplaceUsageSnapshotWorkflow,
			cronWorkflows.MarketplaceUsageReportWorkflow,
			cronWorkflows.DailyDraftAndComputeWorkflow,
			cronWorkflows.RevenueRollupWorkflow,
			cronWorkflows.MeterUsageOptimizeWorkflow,
			cronWorkflows.RevenueRecognitionWorkflow,
			cronWorkflows.RevenueRecognitionBackfillWorkflow,
			cronWorkflows.SelfBillingHourlyWorkflow,
			cronWorkflows.UsageCheckpointWorkflow,
			cronWorkflows.BillingInstalmentsDueWorkflow,
			cronWorkflows.EmailDispatchWorkflow,
			cronWorkflows.StaleExportSweepWorkflow,
			cronWorkflows.ARRReplayCron,
		)
		activitiesList = append(activitiesList,
			cron.creditGrant.ProcessScheduledCreditGrantApplicationsActivity,
			cron.subscription.ProcessAutoCancellationActivity,
			cron.subscription.ProcessOverdueSubscriptionInvoicesActivity,
			cron.invoiceOverdue.MarkOverdueInvoicesActivity,
			cron.walletCreditExpiry.ExpireCreditsActivity,
			cron.subscription.UpdateBillingPeriodsActivity,
			cron.subscription.ProcessRenewalDueAlertsActivity,
			cron.subscription.ProcessTrialEndDueActivity,
			cron.webhookOutboundRetry.RetryStaleOutboundWebhooksActivity,
			cron.subscription.ProcessAutoInvoiceThresholdBillingActivity,
			cron.paddleInvoicePullSync.FetchAndTriggerPaddleInvoicePullSyncActivity,
			cron.moyasarAuthPaymentSettlement.ReconcilePendingAuthPaymentsActivity,
			cron.moyasarAuthPaymentSettlement.VoidOrRefundSucceededAuthPaymentsActivity,
			cron.razorpayPaymentStatusSync.SyncRazorpayInFlightPaymentsActivity,
			cron.checkoutSessionExpiry.ExpireCheckoutSessionsActivity,
			cron.marketplaceSnapshot.MarketplaceUsageSnapshotActivity,
			cron.marketplaceReport.MarketplaceUsageReportActivity,
			cron.dailyDraftAndCompute.DailyDraftAndComputeActivity,
			cron.revenueRollup.RollupDirtyActivity,
			cron.revenueRollup.ReconcileBookedInvoicesActivity,
			cron.meterUsageOptimize.OptimizeMeterUsageActivity,
			cron.revenueRecognition.RecognizeRevenueActivity,
			cron.revenueRecognition.BackfillRevenueActivity,
			cron.selfBillingHourly.SelfBillingHourlyActivity,
			cron.usageCheckpoint.ListUsageCheckpointEnvironmentsActivity,
			cron.usageCheckpoint.CheckpointEnvironmentUsageActivity,
			cron.commitment.BillDueInstalmentsActivity,
			cron.emailDispatch.DispatchEmailsActivity,
			cron.staleExportSweep.SweepStaleExportRunsActivity,
			cron.arrReplay.TriggerARRReplayActivity,
		)

	case types.TemporalTaskQueueBilling:
		// Isolate bulk daily invoice work from interactive requests.
		workflowsList = append(workflowsList,
			invoiceWorkflows.DraftAndComputeSubscriptionInvoiceWorkflow,
		)
		activitiesList = append(activitiesList,
			invoiceActs.CreateDraftForCurrentSubscriptionPeriodActivity,
			invoiceActs.ComputeInvoiceActivity,
			invoiceActs.ListPastPeriodDraftsActivity,
		)
	}
	return WorkerConfig{
		TaskQueue:  taskQueue,
		Workflows:  workflowsList,
		Activities: activitiesList,
	}
}

// registerWorker registers workflows and activities for a specific task queue
func registerWorker(temporalService temporalService.TemporalService, config WorkerConfig) error {
	// Register workflows
	for i, workflow := range config.Workflows {
		if err := temporalService.RegisterWorkflow(config.TaskQueue, workflow); err != nil {
			return fmt.Errorf("failed to register workflow %d for task queue %s: %w", i, config.TaskQueue.String(), err)
		}
	}

	// Register activities
	for i, activity := range config.Activities {
		if err := temporalService.RegisterActivity(config.TaskQueue, activity); err != nil {
			return fmt.Errorf("failed to register activity %d for task queue %s: %w", i, config.TaskQueue.String(), err)
		}
	}

	return nil
}
