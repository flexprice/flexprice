package marketplace

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/entityintegrationmapping"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/usagerecord"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	temporalModels "github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
)

// SnapshotActivities prices each mapped subscription once. The reporter fans
// the resulting records out to the subscription's connected marketplaces.
type SnapshotActivities struct {
	db                           postgres.IClient
	subscriptionService          service.SubscriptionService
	billingService               service.BillingService
	connectionRepo               connection.Repository
	entityIntegrationMappingRepo entityintegrationmapping.Repository
	subscriptionRepo             subscription.Repository
	customerRepo                 customer.Repository
	usageRecordRepo              usagerecord.Repository
	logger                       *logger.Logger
}

// NewSnapshotActivities takes ServiceParams rather than each repo individually (the pattern used by
// NewInvoiceSyncActivities and friends) — every dependency below already lives on it.
func NewSnapshotActivities(params service.ServiceParams, log *logger.Logger) *SnapshotActivities {
	return &SnapshotActivities{
		db:                           params.DB,
		subscriptionService:          service.NewSubscriptionService(params),
		billingService:               service.NewBillingService(params),
		connectionRepo:               params.ConnectionRepo,
		entityIntegrationMappingRepo: params.EntityIntegrationMappingRepo,
		subscriptionRepo:             params.SubRepo,
		customerRepo:                 params.CustomerRepo,
		usageRecordRepo:              params.UsageRecordRepo,
		logger:                       log,
	}
}

// Each connection shares its customer lookup across all its subscriptions.
type snapshotConnection struct {
	conn      *connection.Connection
	customers map[string]bool
}

type snapshotTarget struct {
	agreementStart time.Time
	policy         types.MarketplaceUsagePolicy
	conflict       bool
	connections    []*snapshotConnection
}

// Each run processes one target per subscription, even with multiple agreements.
type snapshotRun struct {
	targets map[string]*snapshotTarget
	result  *temporalModels.MarketplaceUsageSnapshotWorkflowResult
}

// MarketplaceUsageSnapshotActivity resolves each subscription's window from its connection policy.
func (a *SnapshotActivities) MarketplaceUsageSnapshotActivity(
	ctx context.Context,
	input temporalModels.MarketplaceUsageSnapshotActivityInput,
) (*temporalModels.MarketplaceUsageSnapshotWorkflowResult, error) {
	if input.ScheduledTime.IsZero() {
		return nil, temporal.NewNonRetryableApplicationError("marketplace snapshot requires scheduled_time", "InvalidInput", nil)
	}
	activity.GetLogger(ctx).Info("Starting MarketplaceUsageSnapshotActivity", "scheduled_time", input.ScheduledTime)

	run := &snapshotRun{
		result:  &temporalModels.MarketplaceUsageSnapshotWorkflowResult{ScheduledTime: input.ScheduledTime},
		targets: make(map[string]*snapshotTarget),
	}

	for _, providerType := range types.MarketplaceProviders {
		conns, err := a.connectionRepo.ListPublishedByProvider(ctx, providerType)
		if err != nil {
			a.logger.Error(ctx, "marketplace usage snapshot: failed to list marketplace connections", "marketplace", string(providerType), "error", err, "stage", "list_connections")
			continue
		}

		for _, conn := range conns {
			ctx := types.SetTenantID(ctx, conn.TenantID)
			ctx = types.SetEnvironmentID(ctx, conn.EnvironmentID)
			ctx = connection.WithOwner(ctx, conn)
			a.collectTargets(ctx, conn, run)
		}
	}

	// A usage record is shared across providers. Reject mixed policies before
	// writing anything so provider iteration order cannot change a charge.
	for subscriptionID, target := range run.targets {
		a.snapshotSubscription(ctx, subscriptionID, target, input, run)
	}

	// Emitted through the structured logger, not the workflow logger, so a completed run is greppable
	// under the same prefix as this activity's failures. Without it a healthy run produces no
	// marketplace-prefixed line at all, since every other line here is an error.
	a.logger.Info(ctx, "marketplace usage snapshot: completed",
		"scheduled_time", input.ScheduledTime,
		"total", run.result.Total, "succeeded", run.result.Succeeded, "failed", run.result.Failed)
	return run.result, nil
}

func (a *SnapshotActivities) collectTargets(
	ctx context.Context,
	conn *connection.Connection,
	run *snapshotRun,
) {
	tenantID := conn.TenantID
	environmentID := conn.EnvironmentID
	providerType := string(conn.ProviderType)

	customerMappings, err := a.entityIntegrationMappingRepo.List(ctx, &types.EntityIntegrationMappingFilter{
		QueryFilter:   types.NewNoLimitPublishedQueryFilter(),
		EntityType:    types.IntegrationEntityTypeCustomer,
		ProviderTypes: []string{providerType},
		ConnectionID:  conn.ID,
	})
	if err != nil {
		a.logger.Error(ctx, "marketplace usage snapshot: failed to list customer mappings",
			"tenant_id", tenantID, "environment_id", environmentID, "connection_id", conn.ID, "error", err, "stage", "list_customer_mappings")
		return
	}
	mappedCustomerIDs := make(map[string]bool, len(customerMappings))
	for _, m := range customerMappings {
		mappedCustomerIDs[m.EntityID] = true
	}
	if len(mappedCustomerIDs) == 0 {
		return
	}

	subscriptionMappings, err := a.entityIntegrationMappingRepo.List(ctx, &types.EntityIntegrationMappingFilter{
		QueryFilter:   types.NewNoLimitPublishedQueryFilter(),
		EntityType:    types.IntegrationEntityTypeSubscription,
		ProviderTypes: []string{providerType},
		ConnectionID:  conn.ID,
	})
	if err != nil {
		a.logger.Error(ctx, "marketplace usage snapshot: failed to list subscription mappings",
			"tenant_id", tenantID, "environment_id", environmentID, "connection_id", conn.ID, "error", err, "stage", "list_subscription_mappings")
		return
	}

	config, policyErr := conn.MarketplaceUsage()
	mapping := &snapshotConnection{conn: conn, customers: mappedCustomerIDs}
	for _, m := range subscriptionMappings {
		target := run.targets[m.EntityID]
		if target == nil {
			target = &snapshotTarget{policy: config.Policy, agreementStart: m.CreatedAt}
			run.targets[m.EntityID] = target
		}
		// TODO(FLE-3119): Reject conflicting policies across active subscription mappings at registration and policy update.
		if policyErr != nil || target.policy != config.Policy {
			target.conflict = true
		}
		target.connections = append(target.connections, mapping)
	}
}

// A subscription can have several agreements. Use the first connection that
// also maps the customer, keeping the billing entity scope of that connection.
func (a *SnapshotActivities) snapshotSubscription(
	ctx context.Context,
	subscriptionID string,
	target *snapshotTarget,
	input temporalModels.MarketplaceUsageSnapshotActivityInput,
	run *snapshotRun,
) {
	loadFailed := false
	for _, mapping := range target.connections {
		conn := mapping.conn
		scoped := types.SetTenantID(ctx, conn.TenantID)
		scoped = types.SetEnvironmentID(scoped, conn.EnvironmentID)
		scoped = connection.WithOwner(scoped, conn)
		sub, _, err := a.subscriptionRepo.GetWithLineItems(scoped, subscriptionID)
		if err != nil {
			a.logger.Error(scoped, "marketplace usage snapshot: failed to load subscription",
				"tenant_id", conn.TenantID, "environment_id", conn.EnvironmentID, "subscription_id", subscriptionID,
				"scheduled_time", input.ScheduledTime, "error", err, "stage", "get_subscription")
			loadFailed = true
			continue
		}
		if !mapping.customers[sub.CustomerID] {
			continue
		}
		// The cancellation flush reports a cancelled subscription's usage up to its cancellation. A
		// snapshot window over the same span would be reported a second time.
		if sub.SubscriptionStatus == types.SubscriptionStatusCancelled {
			a.logger.Info(scoped, "marketplace usage snapshot: skipping cancelled subscription",
				"tenant_id", conn.TenantID, "environment_id", conn.EnvironmentID, "subscription_id", sub.ID,
				"scheduled_time", input.ScheduledTime)
			return
		}

		run.result.Total++

		if target.conflict {
			a.logger.Error(scoped, "cannot calculate marketplace usage", "subscription_id", sub.ID, "error", "invalid or conflicting marketplace policies")
			run.result.Failed++
			return
		}
		a.recordSnapshot(scoped, sub, target, input, run)
		return
	}
	if loadFailed {
		run.result.Failed++
	}
}

func (a *SnapshotActivities) recordSnapshot(
	ctx context.Context,
	sub *subscription.Subscription,
	target *snapshotTarget,
	input temporalModels.MarketplaceUsageSnapshotActivityInput,
	run *snapshotRun,
) {
	tenantID, environmentID := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	var periodStart, periodEnd time.Time
	daily := target.policy == types.MarketplaceUsagePolicyDaily
	customerExternalID := ""
	if daily {
		cust, err := a.customerRepo.Get(ctx, sub.CustomerID)
		if err != nil || cust == nil {
			a.logger.Error(ctx, "cannot determine daily usage customer", "subscription_id", sub.ID, "error", err)
			run.result.Failed++
			return
		}
		customerExternalID = cust.ExternalID
		// TODO(FLE-3119): Prevent double billing when a customer changes timezone.
		periodStart, periodEnd, err = previousLocalDay(input.ScheduledTime, cust.Timezone)
		if err != nil {
			a.logger.Error(ctx, "invalid daily usage timezone", "subscription_id", sub.ID, "error", err)
			run.result.Failed++
			return
		}
	} else {
		// Allow four hours for ingestion before closing the standard six-hour window.
		periodEnd = input.ScheduledTime.Add(-4 * time.Hour)
		periodStart = periodEnd.Add(-6 * time.Hour)

		// The reporting window is deterministic per scheduled run, so a matching row means an earlier
		// Temporal attempt for this exact activity call already wrote it (activity retries re-run the
		// whole loop, including subscriptions a prior attempt already finished). Skip re-computing and
		// re-inserting it — this is what makes the activity safe to retry.
		alreadyExists, err := a.usageRecordRepo.ExistsForPeriod(ctx, sub.ID, periodStart, periodEnd)
		if err != nil {
			a.logger.Error(ctx, "marketplace usage snapshot: failed to check for an existing usage record",
				"tenant_id", tenantID, "environment_id", environmentID, "subscription_id", sub.ID, "customer_id", sub.CustomerID,
				"period_start", periodStart, "period_end", periodEnd, "error", err, "stage", "check_existing")
			run.result.Failed++
			return
		}
		if alreadyExists {
			run.result.Succeeded++
			return
		}
	}

	a.priceAndStoreSnapshot(ctx, sub, target, customerExternalID, periodStart, periodEnd, run)
}

func (a *SnapshotActivities) priceAndStoreSnapshot(
	ctx context.Context,
	sub *subscription.Subscription,
	target *snapshotTarget,
	customerExternalID string,
	periodStart, periodEnd time.Time,
	run *snapshotRun,
) {
	tenantID, environmentID := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	daily := target.policy == types.MarketplaceUsagePolicyDaily
	// Keep the full local day as the delta key, but only price usage under the agreement.
	usageStart := periodStart
	if daily && target.agreementStart.After(periodStart) {
		if !target.agreementStart.Before(periodEnd) {
			run.result.Succeeded++
			return
		}
		usageStart = target.agreementStart
	}
	usageResp, err := a.subscriptionService.GetMeterUsageBySubscription(ctx, &dto.GetUsageBySubscriptionRequest{
		SubscriptionID: sub.ID,
		StartTime:      usageStart,
		EndTime:        periodEnd,
		Source:         string(types.UsageSourceInvoiceCreation),
	})
	if err != nil {
		a.logger.Error(ctx, "marketplace usage snapshot: failed to compute meter usage",
			"tenant_id", tenantID, "environment_id", environmentID, "subscription_id", sub.ID, "customer_id", sub.CustomerID,
			"period_start", periodStart, "period_end", periodEnd, "error", err, "stage", "get_meter_usage")
		run.result.Failed++
		return
	}

	_, totalAmount, err := a.billingService.CalculateMeterUsageCharges(
		ctx, sub, usageResp, usageStart, periodEnd, types.UsageSourceInvoiceCreation,
		nil,
	)
	if err != nil {
		a.logger.Error(ctx, "marketplace usage snapshot: failed to calculate charges",
			"tenant_id", tenantID, "environment_id", environmentID, "subscription_id", sub.ID, "customer_id", sub.CustomerID,
			"period_start", periodStart, "period_end", periodEnd, "error", err, "stage", "calculate_charges")
		run.result.Failed++
		return
	}

	// UsageRecord stores the subscription's native currency as the source of truth — this table is
	// shared across marketplaces (AWS/Azure/GCP), so any marketplace-mandated currency conversion
	// (AWS and GCP both require USD) happens per-marketplace at report time, not here.
	if !daily {
		if cust, custErr := a.customerRepo.Get(ctx, sub.CustomerID); custErr == nil && cust != nil {
			customerExternalID = cust.ExternalID
		}
	}

	rec := &usagerecord.UsageRecord{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_USAGE_RECORD),
		CustomerID:         sub.CustomerID,
		CustomerExternalID: customerExternalID,
		SubscriptionID:     sub.ID,
		PlanID:             sub.PlanID,
		Amount:             totalAmount,
		Currency:           usageResp.Currency,
		PeriodStart:        periodStart,
		PeriodEnd:          periodEnd,
		ReportingTimestamp: periodEnd,
		Synced:             false,
		EnvironmentID:      environmentID,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}

	if daily {
		err = a.recordIncrease(ctx, rec)
	} else {
		err = a.usageRecordRepo.Create(ctx, rec)
	}
	if err != nil {
		a.logger.Error(ctx, "marketplace usage snapshot: failed to create usage record",
			"tenant_id", tenantID, "environment_id", environmentID, "subscription_id", sub.ID, "customer_id", sub.CustomerID,
			"period_start", periodStart, "period_end", periodEnd, "error", err, "stage", "create_usage_record")
		run.result.Failed++
		return
	}

	run.result.Succeeded++
}
