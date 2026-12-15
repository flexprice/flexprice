package marketplace

import (
	"context"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/entityintegrationmapping"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/usagerecord"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/logger"
	temporalModels "github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/sdk/activity"
)

// marketplaceProviderTypes are the marketplace SecretProviders both crons iterate.
var marketplaceProviderTypes = []types.SecretProvider{
	types.SecretProviderAWSMarketplace,
	types.SecretProviderGCPMarketplace,
	types.SecretProviderAzureMarketplace,
}

// SnapshotActivities creates the usage records that will later be reported to a marketplace. For
// every published marketplace connection (AWS, GCP or Azure) it computes the usage of each subscription
// holding an agreement on that marketplace
// for the reporting window, using the same commitment- and overage-aware computation as real
// invoicing, and writes one usage record per subscription in the subscription's own billing currency
// — marketplace-mandated currency conversion (both AWS and GCP require USD) happens per-marketplace
// at report time, not here. A record is provider-agnostic: it does not pin a connection_id, so if a
// subscription is mapped to more than one marketplace, the unique index on (subscription_id,
// period_start, period_end) collapses every connection's attempt into the same one row — the
// reporting cron fans that single row out to every mapped marketplace itself.
type SnapshotActivities struct {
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

// snapshotRun is the state one MarketplaceUsageSnapshotActivity invocation accumulates across every
// connection and provider it processes. It is created fresh per invocation and passed down the call
// tree — never stored on SnapshotActivities itself, which is a long-lived singleton shared across
// concurrent and successive activity invocations; a field there would leak counts between runs and
// race across concurrent ones.
type snapshotRun struct {
	result *temporalModels.MarketplaceUsageSnapshotWorkflowResult
	// seen holds the subscription IDs already counted in this run. A subscription mapped to more than
	// one marketplace connection is walked once per connection, but must only ever be counted and
	// processed once — Total/Succeeded then reflect distinct subscriptions snapshotted, matching the
	// rows actually written, not the number of (connection, subscription) pairs walked to get there.
	seen map[string]bool
}

// MarketplaceUsageSnapshotActivity is the activity entrypoint. The reporting window
// (PeriodStart/PeriodEnd) is computed by the workflow and passed in unchanged. It processes every
// tenant/environment that has a published marketplace connection: AWS, GCP or Azure.
func (a *SnapshotActivities) MarketplaceUsageSnapshotActivity(
	ctx context.Context,
	input temporalModels.MarketplaceUsageSnapshotActivityInput,
) (*temporalModels.MarketplaceUsageSnapshotWorkflowResult, error) {
	log := activity.GetLogger(ctx)
	log.Info("Starting MarketplaceUsageSnapshotActivity", "period_start", input.PeriodStart, "period_end", input.PeriodEnd)

	run := &snapshotRun{
		result: &temporalModels.MarketplaceUsageSnapshotWorkflowResult{
			PeriodStart: input.PeriodStart,
			PeriodEnd:   input.PeriodEnd,
		},
		seen: make(map[string]bool),
	}

	for _, providerType := range marketplaceProviderTypes {
		conns, err := a.connectionRepo.ListPublishedByProvider(ctx, providerType)
		if err != nil {
			a.logger.Error(ctx, "marketplace usage snapshot: failed to list marketplace connections", "marketplace", string(providerType), "error", err, "stage", "list_connections")
			continue
		}

		for _, conn := range conns {
			ctx := types.SetTenantID(ctx, conn.TenantID)
			ctx = types.SetEnvironmentID(ctx, conn.EnvironmentID)
			ctx = connection.WithOwner(ctx, conn)
			a.processConnection(ctx, conn, input, run)
		}
	}

	// Emitted through the structured logger, not the workflow logger, so a completed run is greppable
	// under the same prefix as this activity's failures. Without it a healthy run produces no
	// marketplace-prefixed line at all, since every other line here is an error.
	a.logger.Info(ctx, "marketplace usage snapshot: completed",
		"period_start", input.PeriodStart, "period_end", input.PeriodEnd,
		"total", run.result.Total, "succeeded", run.result.Succeeded, "failed", run.result.Failed)
	return run.result, nil
}

// processConnection writes a usage record for each subscription holding an agreement on this
// connection's marketplace. It resolves that marketplace's mapped customers first, then snapshots
// each such subscription that
// belongs to one of them. Subscriptions are scoped to this connection's own provider_type — not "any
// marketplace" — but the resulting row itself is provider-agnostic: if the same subscription is also
// mapped to a different marketplace, that marketplace's own pass over this loop resolves to the same
// (subscription_id, period_start, period_end) and is absorbed by run.seen/ExistsForPeriod in
// snapshotSubscription below, rather than writing a second row or double-counting the result.
func (a *SnapshotActivities) processConnection(
	ctx context.Context,
	conn *connection.Connection,
	input temporalModels.MarketplaceUsageSnapshotActivityInput,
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

	for _, subMapping := range subscriptionMappings {
		a.snapshotSubscription(ctx, tenantID, environmentID, subMapping.EntityID, mappedCustomerIDs, input, run)
	}
}

// snapshotSubscription computes one subscription's usage for the window and writes a usage record.
func (a *SnapshotActivities) snapshotSubscription(
	ctx context.Context,
	tenantID, environmentID, subscriptionID string,
	mappedCustomerIDs map[string]bool,
	input temporalModels.MarketplaceUsageSnapshotActivityInput,
	run *snapshotRun,
) {
	// CalculateMeterUsageCharges iterates sub.LineItems to drive its per-line-item recalculation
	sub, _, err := a.subscriptionRepo.GetWithLineItems(ctx, subscriptionID)
	if err != nil {
		a.logger.Error(ctx, "marketplace usage snapshot: failed to load subscription",
			"tenant_id", tenantID, "environment_id", environmentID, "subscription_id", subscriptionID,
			"period_start", input.PeriodStart, "period_end", input.PeriodEnd, "error", err, "stage", "get_subscription")
		run.result.Failed++
		return
	}

	// Only report subscriptions whose customer also has a marketplace mapping for this connection's provider.
	if !mappedCustomerIDs[sub.CustomerID] {
		return
	}

	// The cancellation flush reports a cancelled subscription's usage up to its cancellation. A
	// snapshot window over the same span would be reported a second time.
	if sub.SubscriptionStatus == types.SubscriptionStatusCancelled {
		a.logger.Info(ctx, "marketplace usage snapshot: skipping cancelled subscription",
			"tenant_id", tenantID, "environment_id", environmentID, "subscription_id", sub.ID,
			"period_start", input.PeriodStart, "period_end", input.PeriodEnd)
		return
	}

	// A subscription mapped to more than one marketplace reaches this point once per
	// connection. It is only ever counted and processed on the first of those passes in this run —
	// the second pass would only rediscover the same row via ExistsForPeriod below, contributing
	// nothing new, so it is skipped before counting rather than counted again after finding nothing.
	if run.seen[sub.ID] {
		return
	}
	run.seen[sub.ID] = true

	run.result.Total++

	// The reporting window is deterministic per scheduled run, so a matching row means an earlier
	// Temporal attempt for this exact activity call already wrote it (activity retries re-run the
	// whole loop, including subscriptions a prior attempt already finished). Skip re-computing and
	// re-inserting it — this is what makes the activity safe to retry.
	alreadyExists, err := a.usageRecordRepo.ExistsForPeriod(ctx, sub.ID, input.PeriodStart, input.PeriodEnd)
	if err != nil {
		a.logger.Error(ctx, "marketplace usage snapshot: failed to check for an existing usage record",
			"tenant_id", tenantID, "environment_id", environmentID, "subscription_id", sub.ID, "customer_id", sub.CustomerID,
			"period_start", input.PeriodStart, "period_end", input.PeriodEnd, "error", err, "stage", "check_existing")
		run.result.Failed++
		return
	}
	if alreadyExists {
		run.result.Succeeded++
		return
	}

	usageResp, err := a.subscriptionService.GetMeterUsageBySubscription(ctx, &dto.GetUsageBySubscriptionRequest{
		SubscriptionID: sub.ID,
		StartTime:      input.PeriodStart,
		EndTime:        input.PeriodEnd,
		Source:         string(types.UsageSourceInvoiceCreation),
	})
	if err != nil {
		a.logger.Error(ctx, "marketplace usage snapshot: failed to compute meter usage",
			"tenant_id", tenantID, "environment_id", environmentID, "subscription_id", sub.ID, "customer_id", sub.CustomerID,
			"period_start", input.PeriodStart, "period_end", input.PeriodEnd, "error", err, "stage", "get_meter_usage")
		run.result.Failed++
		return
	}

	_, totalAmount, err := a.billingService.CalculateMeterUsageCharges(
		ctx, sub, usageResp, input.PeriodStart, input.PeriodEnd, types.UsageSourceInvoiceCreation,
		nil,
	)
	if err != nil {
		a.logger.Error(ctx, "marketplace usage snapshot: failed to calculate charges",
			"tenant_id", tenantID, "environment_id", environmentID, "subscription_id", sub.ID, "customer_id", sub.CustomerID,
			"period_start", input.PeriodStart, "period_end", input.PeriodEnd, "error", err, "stage", "calculate_charges")
		run.result.Failed++
		return
	}

	// UsageRecord stores the subscription's native currency as the source of truth — this table is
	// shared across marketplaces (AWS/Azure/GCP), so any marketplace-mandated currency conversion
	// (AWS and GCP both require USD) happens per-marketplace at report time, not here.
	customerExternalID := ""
	if cust, custErr := a.customerRepo.Get(ctx, sub.CustomerID); custErr == nil && cust != nil {
		customerExternalID = cust.ExternalID
	}

	rec := &usagerecord.UsageRecord{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_USAGE_RECORD),
		CustomerID:         sub.CustomerID,
		CustomerExternalID: customerExternalID,
		SubscriptionID:     sub.ID,
		PlanID:             sub.PlanID,
		Amount:             totalAmount,
		Currency:           usageResp.Currency,
		PeriodStart:        input.PeriodStart,
		PeriodEnd:          input.PeriodEnd,
		Synced:             false,
		EnvironmentID:      environmentID,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}

	if err := a.usageRecordRepo.Create(ctx, rec); err != nil {
		a.logger.Error(ctx, "marketplace usage snapshot: failed to create usage record",
			"tenant_id", tenantID, "environment_id", environmentID, "subscription_id", sub.ID, "customer_id", sub.CustomerID,
			"period_start", input.PeriodStart, "period_end", input.PeriodEnd, "error", err, "stage", "create_usage_record")
		run.result.Failed++
		return
	}

	run.result.Succeeded++
}
