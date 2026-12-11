package internal

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"sort"

	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/payment"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/httpclient"
	"github.com/flexprice/flexprice/internal/integration"
	"github.com/flexprice/flexprice/internal/integration/moyasar"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	entRepo "github.com/flexprice/flexprice/internal/repository/ent"
	"github.com/flexprice/flexprice/internal/security"
	"github.com/flexprice/flexprice/internal/tracing"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

const (
	moyasarBackfillActionReturn = "return"
	moyasarBackfillActionSkip   = "skip"
)

// moyasarCardSetupBackfill returns the 1 SAR Moyasar kept for card setups paid after a decline
// marked the Flexprice payment FAILED. Flexprice never recorded those charges, so it only gives
// the money back; it does not save the card or create a payment.
type moyasarCardSetupBackfill struct {
	connectionRepo connection.Repository
	paymentRepo    payment.Repository
	scope          interfaces.BillingEntityScope
	moyasar        func(ctx context.Context) (*integration.MoyasarIntegration, error)
	dryRun         bool
}

type moyasarCardSetupBackfillSummary struct {
	scanned         int
	returned        int
	wouldReturn     int
	skippedByStatus map[string]int
	errors          int
}

func (s moyasarCardSetupBackfillSummary) String() string {
	statuses := lo.Keys(s.skippedByStatus)
	sort.Strings(statuses)
	out := fmt.Sprintf("scanned=%d paid_and_returned=%d", s.scanned, s.returned)
	if s.wouldReturn > 0 {
		out += fmt.Sprintf(" would_return=%d", s.wouldReturn)
	}
	for _, status := range statuses {
		out += fmt.Sprintf(" skipped_%s=%d", status, s.skippedByStatus[status])
	}
	return out + fmt.Sprintf(" errors=%d", s.errors)
}

func (b *moyasarCardSetupBackfill) run(ctx context.Context) (moyasarCardSetupBackfillSummary, error) {
	summary := moyasarCardSetupBackfillSummary{skippedByStatus: map[string]int{}}

	connections, err := b.connectionRepo.ListAllPublished(ctx)
	if err != nil {
		return summary, fmt.Errorf("list connections: %w", err)
	}
	if !lo.ContainsBy(connections, func(c *connection.Connection) bool { return c.ProviderType == types.SecretProviderMoyasar }) {
		log.Printf("no published Moyasar connection in this tenant and environment, nothing to do")
		return summary, nil
	}

	filter := types.NewNoLimitPaymentFilter()
	filter.DestinationType = lo.ToPtr(string(types.PaymentDestinationTypeCustomer))
	filter.PaymentGateway = lo.ToPtr(string(types.PaymentGatewayTypeMoyasar))
	filter.PaymentMethodType = lo.ToPtr(string(types.PaymentMethodTypeCard))
	filter.PaymentStatus = lo.ToPtr(string(types.PaymentStatusFailed))

	failed, err := b.paymentRepo.List(ctx, filter)
	if err != nil {
		return summary, fmt.Errorf("list failed card setup payments: %w", err)
	}

	for _, p := range failed {
		summary.scanned++
		if err := b.process(ctx, p, &summary); err != nil {
			summary.errors++
			log.Printf("ERROR payment_id=%s customer_id=%s error=%v", p.ID, p.DestinationID, err)
		}
	}
	return summary, nil
}

// process looks up every Moyasar charge made for the payment: the checkout form creates a new
// charge ID per card entered, so the declined charge stored on the payment is not the paid one.
func (b *moyasarCardSetupBackfill) process(ctx context.Context, p *payment.Payment, summary *moyasarCardSetupBackfillSummary) error {
	scopedCtx, err := b.scope.ScopeToPayment(ctx, p)
	if err != nil {
		return fmt.Errorf("scope to payment: %w", err)
	}
	moyasarIntegration, err := b.moyasar(scopedCtx)
	if err != nil {
		return fmt.Errorf("get moyasar integration: %w", err)
	}
	charges, err := moyasarIntegration.Client.ListPaymentsByMetadata(scopedCtx, "flexprice_payment_id", p.ID)
	if err != nil {
		return fmt.Errorf("list moyasar charges: %w", err)
	}

	var errs []error
	for _, charge := range charges {
		action := moyasarBackfillActionSkip
		if charge.Status == string(moyasar.MoyasarPaymentStatusPaid) || charge.Status == string(moyasar.MoyasarPaymentStatusCaptured) {
			action = moyasarBackfillActionReturn
		}
		log.Printf("payment_id=%s customer_id=%s moyasar_charge_id=%s moyasar_status=%s action=%s dry_run=%t",
			p.ID, p.DestinationID, charge.ID, charge.Status, action, b.dryRun)

		switch {
		case action == moyasarBackfillActionSkip:
			summary.skippedByStatus[charge.Status]++
		case b.dryRun:
			summary.wouldReturn++
		default:
			voided, err := moyasarIntegration.WebhookHandler.VoidOrRefund(scopedCtx, charge.ID)
			if err != nil {
				errs = append(errs, fmt.Errorf("return charge %s: %w", charge.ID, err))
				continue
			}
			log.Printf("returned payment_id=%s moyasar_charge_id=%s voided=%t", p.ID, charge.ID, voided)
			summary.returned++
		}
	}
	return errors.Join(errs...)
}

// MoyasarBackfillCardSetup voids or refunds Moyasar card-setup charges that were paid on a payment an
// earlier decline marked FAILED. Dry run unless -dry-run=false.
func MoyasarBackfillCardSetup() error {
	tenantID := os.Getenv("TENANT_ID")
	environmentID := os.Getenv("ENVIRONMENT_ID")
	dryRun := os.Getenv("DRY_RUN") != "false"
	if tenantID == "" || environmentID == "" {
		return fmt.Errorf("TENANT_ID and ENVIRONMENT_ID are required")
	}

	cfg, err := config.NewConfig()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	appLogger, err := logger.NewLogger(cfg)
	if err != nil {
		return fmt.Errorf("logger: %w", err)
	}
	entClient, err := postgres.NewEntClients(cfg, appLogger)
	if err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	client := postgres.NewClient(entClient, appLogger, tracing.NewService(cfg, appLogger))
	cacheClient := cache.NewInMemoryCache()
	redisCache := cache.NewRedisCache()

	customerRepo := entRepo.NewCustomerRepository(client, appLogger, redisCache)
	subscriptionRepo := entRepo.NewSubscriptionRepository(client, appLogger, redisCache)
	planRepo := entRepo.NewPlanRepository(client, appLogger, cacheClient)
	invoiceRepo := entRepo.NewInvoiceRepository(client, appLogger)
	paymentRepo := entRepo.NewPaymentRepository(client, appLogger, redisCache)
	paymentMethodRepo := entRepo.NewPaymentMethodRepository(client, appLogger, redisCache)
	priceRepo := entRepo.NewPriceRepository(client, appLogger, redisCache)
	meterRepo := entRepo.NewMeterRepository(client, appLogger, cacheClient)
	featureRepo := entRepo.NewFeatureRepository(client, appLogger, cacheClient, redisCache)
	connectionRepo := entRepo.NewConnectionRepository(client, appLogger, redisCache)
	entityIntegrationMappingRepo := entRepo.NewEntityIntegrationMappingRepository(client, appLogger, redisCache)
	settingsRepo := entRepo.NewSettingsRepository(client, appLogger, cacheClient)

	encService, err := security.NewEncryptionService(cfg, appLogger)
	if err != nil {
		return fmt.Errorf("encryption: %w", err)
	}

	integrationFactory := integration.NewFactory(
		cfg,
		appLogger,
		connectionRepo,
		customerRepo,
		subscriptionRepo,
		planRepo,
		invoiceRepo,
		paymentRepo,
		paymentMethodRepo,
		priceRepo,
		entityIntegrationMappingRepo,
		meterRepo,
		featureRepo,
		encService,
		nil, // TemporalService — not available in script context
		nil, // Locker — not needed in script context
		settingsRepo,
		nil, // taxAppliedRepo — not needed in script context
	)

	params := service.ServiceParams{
		Logger:                       appLogger,
		Config:                       cfg,
		DB:                           client,
		CustomerRepo:                 customerRepo,
		SubRepo:                      subscriptionRepo,
		PlanRepo:                     planRepo,
		InvoiceRepo:                  invoiceRepo,
		InvoiceLineItemRepo:          entRepo.NewInvoiceLineItemRepository(client, appLogger),
		PaymentRepo:                  paymentRepo,
		PriceRepo:                    priceRepo,
		MeterRepo:                    meterRepo,
		FeatureRepo:                  featureRepo,
		TenantRepo:                   entRepo.NewTenantRepository(client, appLogger, cacheClient, redisCache),
		EnvironmentRepo:              entRepo.NewEnvironmentRepository(client, appLogger, cacheClient),
		WalletRepo:                   entRepo.NewWalletRepository(client, appLogger, redisCache),
		ConnectionRepo:               connectionRepo,
		EntityIntegrationMappingRepo: entityIntegrationMappingRepo,
		SettingsRepo:                 settingsRepo,
		BillingEntityRepo:            entRepo.NewBillingEntityRepository(client, appLogger),
		WebhookPublisher:             noopWebhookPublisher{},
		Client:                       httpclient.NewDefaultClient(),
		IntegrationFactory:           integrationFactory,
	}
	integrationFactory.SetServices(service.NewPaymentService(params), service.NewInvoiceService(params))

	ctx := context.Background()
	ctx = types.SetTenantID(ctx, tenantID)
	ctx = types.SetEnvironmentID(ctx, environmentID)
	ctx = types.SetUserID(ctx, "system")

	backfill := &moyasarCardSetupBackfill{
		connectionRepo: connectionRepo,
		paymentRepo:    paymentRepo,
		scope:          service.NewBillingEntityService(params),
		moyasar:        integrationFactory.GetMoyasarIntegration,
		dryRun:         dryRun,
	}
	summary, err := backfill.run(ctx)
	log.Printf("summary dry_run=%t %s", dryRun, summary)
	return err
}
