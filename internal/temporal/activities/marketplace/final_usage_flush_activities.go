package marketplace

import (
	"context"
	"strconv"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/entityintegrationmapping"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/usagerecord"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/temporal/activities/billingentity"
	temporalModels "github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
)

// reportTimestampSafetyMargin is subtracted from the final record's period_end when it is reported,
// never when it is stored. GCP requires the reported timestamp to be strictly earlier than the
// cancellation instant it holds, and cancelAt is exactly that instant, so a second satisfies the
// comparison without materially under-billing. Applied to every provider rather than branched.
//
// Storing the exact cancelAt keeps the record's window identical on every attempt, so a retry finds
// the same row rather than computing a second one a second wide.
const reportTimestampSafetyMargin = 1 * time.Second

// backlogSubmissionWindow bounds the backlog to rows a marketplace can still accept. None of the
// three take a report older than this, so there is no point fetching one.
const backlogSubmissionWindow = 24 * time.Hour

// FlushActivities computes and reports a cancelled subscription's final marketplace usage. It runs once
// per cancellation, not on a schedule, because AWS and GCP accept a final report for only about an hour
// after cancellation. It reports through the cron's shared reporter so the two paths cannot drift apart.
type FlushActivities struct {
	subscriptionService          service.SubscriptionService
	billingService               service.BillingService
	connectionRepo               connection.Repository
	entityIntegrationMappingRepo entityintegrationmapping.Repository
	subscriptionRepo             subscription.Repository
	customerRepo                 customer.Repository
	usageRecordRepo              usagerecord.Repository
	mktplaceReporter             *MarketplaceReporter
	entityScope                  interfaces.BillingEntityScope
	logger                       *logger.Logger
}

// NewFlushActivities builds the activity set. The reporter is constructed once at registration and
// shared with the reporting cron.
func NewFlushActivities(params service.ServiceParams, mktplaceReporter *MarketplaceReporter, entityScope interfaces.BillingEntityScope, log *logger.Logger) *FlushActivities {
	return &FlushActivities{
		subscriptionService:          service.NewSubscriptionService(params),
		billingService:               service.NewBillingService(params),
		connectionRepo:               params.ConnectionRepo,
		entityIntegrationMappingRepo: params.EntityIntegrationMappingRepo,
		subscriptionRepo:             params.SubRepo,
		customerRepo:                 params.CustomerRepo,
		usageRecordRepo:              params.UsageRecordRepo,
		mktplaceReporter:             mktplaceReporter,
		entityScope:                  entityScope,
		logger:                       log,
	}
}

// subscriptionMarketplaceMappings returns the subscription's published mappings for the marketplace
// providers.
func (a *FlushActivities) subscriptionMarketplaceMappings(ctx context.Context, subscriptionID string) ([]*entityintegrationmapping.EntityIntegrationMapping, error) {
	providerTypes := make([]string, len(types.MarketplaceProviders))
	for i, p := range types.MarketplaceProviders {
		providerTypes[i] = string(p)
	}
	return a.entityIntegrationMappingRepo.List(ctx, &types.EntityIntegrationMappingFilter{
		QueryFilter:   types.NewNoLimitPublishedQueryFilter(),
		EntityID:      subscriptionID,
		EntityType:    types.IntegrationEntityTypeSubscription,
		ProviderTypes: providerTypes,
	})
}

// mappingConnection returns the mapping's connection, else the provider's connection.
func (a *FlushActivities) mappingConnection(ctx context.Context, m *entityintegrationmapping.EntityIntegrationMapping) (*connection.Connection, error) {
	if connectionID := lo.FromPtr(m.ConnectionID); connectionID != "" {
		return a.connectionRepo.Get(ctx, connectionID)
	}
	return a.connectionRepo.GetByProvider(ctx, types.SecretProvider(m.ProviderType))
}

// MarketplaceSubscriptionFinalUsageFlushActivity reports the backlog of unsynced records, then the final
// window up to the cancellation. The mappings stay published: they keep the backlog visible to the
// reporting cron and the subscription's invoices out of Stripe.
func (a *FlushActivities) MarketplaceSubscriptionFinalUsageFlushActivity(
	ctx context.Context,
	input temporalModels.MarketplaceSubscriptionFinalUsageFlushActivityInput,
) (*temporalModels.MarketplaceSubscriptionFinalUsageFlushWorkflowResult, error) {
	ctx = types.SetTenantID(ctx, input.TenantID)
	ctx = types.SetEnvironmentID(ctx, input.EnvironmentID)

	ctx, err := billingentity.ScopeActivity(ctx, a.entityScope, "", "", input.SubscriptionID)
	if err != nil {
		return nil, err
	}

	log := activity.GetLogger(ctx)
	tenantID := input.TenantID
	environmentID := input.EnvironmentID
	result := &temporalModels.MarketplaceSubscriptionFinalUsageFlushWorkflowResult{
		SubscriptionID: input.SubscriptionID,
	}

	subMappings, err := a.subscriptionMarketplaceMappings(ctx, input.SubscriptionID)
	if err != nil {
		a.logger.Error(ctx, "marketplace subscription flush: failed to list subscription marketplace mappings",
			"tenant_id", tenantID, "environment_id", environmentID, "subscription_id", input.SubscriptionID,
			"error", err, "stage", "list_subscription_mappings")
		return nil, err
	}
	if len(subMappings) == 0 {
		log.Info("marketplace subscription flush: subscription has no marketplace mapping, nothing to flush", "subscription_id", input.SubscriptionID)
		return result, nil
	}

	// One unresolvable connection must not stop the others from being reported, but it does fail the
	// run: that provider was never attempted, so nothing can be concluded about it.
	marketplaceConns := make([]*marketplaceConnection, 0, len(subMappings))
	connectionResolutionFailed := false
	var failureReason types.MarketplaceFailureReason
	var providerErrorCode string
	daily := false
	for _, m := range subMappings {
		conn, err := a.mappingConnection(ctx, m)
		if err != nil {
			a.logger.Error(ctx, "marketplace subscription flush: failed to resolve marketplace connection",
				"tenant_id", tenantID, "environment_id", environmentID, "subscription_id", input.SubscriptionID,
				"provider_type", m.ProviderType, "connection_id", lo.FromPtr(m.ConnectionID),
				"error", err, "stage", "get_connection")
			connectionResolutionFailed = true
			if failureReason == "" && ierr.IsNotFound(err) {
				failureReason = types.MarketplaceFailureReasonConnectionUnavailable
			}
			result.Agreements = append(result.Agreements, temporalModels.MarketplaceFlushAgreement{
				Marketplace: types.SecretProvider(m.ProviderType),
				AgreementID: m.ProviderEntityID,
			})
			continue
		}
		config, configErr := conn.MarketplaceUsage()
		if configErr != nil {
			return nil, configErr
		}
		daily = config.Policy == types.MarketplaceUsagePolicyDaily
		if daily && len(subMappings) > 1 {
			return nil, ierr.NewError("daily marketplace flush requires a single AWS agreement").Mark(ierr.ErrValidation)
		}
		if input.AllowDelay && config.FinalFlushDelay > 0 {
			until := input.CancelAt.Add(config.FinalFlushDelay)
			if until.After(clock.Now()) {
				result.DeferUntil = &until
				return result, nil
			}
		}
		prepared, err := a.mktplaceReporter.prepareMarketplaceConnection(connection.WithOwner(ctx, conn), conn)
		if err != nil {
			// already logged inside prepareMarketplaceConnection at the stage that failed
			connectionResolutionFailed = true
			if failureReason == "" {
				switch {
				case ierr.IsNotFound(err):
					failureReason = types.MarketplaceFailureReasonConnectionUnavailable
				case ierr.IsValidation(err):
					failureReason = types.MarketplaceFailureReasonAuthFailed
				case ierr.IsHTTPClient(err):
					failureReason = types.MarketplaceFailureReasonProviderError
				}
			}
			result.Agreements = append(result.Agreements, temporalModels.MarketplaceFlushAgreement{
				Marketplace:  conn.ProviderType,
				ConnectionID: conn.ID,
				AgreementID:  m.ProviderEntityID,
			})
			continue
		}
		marketplaceConns = append(marketplaceConns, prepared)
		result.Agreements = append(result.Agreements, temporalModels.MarketplaceFlushAgreement{
			Marketplace:  conn.ProviderType,
			ConnectionID: conn.ID,
			AgreementID:  m.ProviderEntityID,
		})
	}

	cancelAt := input.CancelAt.UTC()

	// Phase 1: the backlog written by earlier snapshots. Bounded below by the submission window, since
	// an older row can no longer be accepted by any provider, and above by cancelAt, which excludes
	// the final record — phase 2 owns that one, and reporting it here would send it without the
	// timestamp margin the providers require.
	backlogFilter := &types.UsageRecordFilter{
		QueryFilter: &types.QueryFilter{
			Sort:  lo.ToPtr("period_end"),
			Order: lo.ToPtr(types.OrderAsc),
		},
		SubscriptionID: input.SubscriptionID,
		Synced:         lo.ToPtr(false),
		Filters: []*types.FilterCondition{
			{
				Field:    lo.ToPtr("period_end"),
				Operator: lo.ToPtr(types.AFTER),
				DataType: lo.ToPtr(types.DataTypeDate),
				Value:    &types.Value{Date: lo.ToPtr(clock.Now().Add(-backlogSubmissionWindow))},
			},
			{
				Field:    lo.ToPtr("period_end"),
				Operator: lo.ToPtr(types.BEFORE),
				DataType: lo.ToPtr(types.DataTypeDate),
				Value:    &types.Value{Date: lo.ToPtr(cancelAt)},
			},
		},
	}
	if daily {
		// Daily rows use their creation time for metering, including retries.
		cutoff := clock.Now().Add(-backlogSubmissionWindow)
		backlogFilter.Filters = nil
		backlogFilter.TimeRangeFilter = &types.TimeRangeFilter{StartTime: &cutoff}
		backlogFilter.QueryFilter = types.NewNoLimitPublishedQueryFilter()
	}
	backlog, err := a.usageRecordRepo.List(ctx, backlogFilter)
	if err != nil {
		a.logger.Error(ctx, "marketplace subscription flush: failed to list backlog usage records",
			"tenant_id", tenantID, "environment_id", environmentID, "subscription_id", input.SubscriptionID,
			"error", err, "stage", "list_backlog")
		return nil, temporal.NewApplicationErrorWithCause(err.Error(), string(types.MarketplaceFailureReasonFlushFailed), err, result)
	}

	for _, rec := range backlog {
		if daily && (isDailyPolicyCancellationRecord(rec, cancelAt) || rec.PeriodEnd.After(cancelAt)) {
			continue
		}
		if !a.mktplaceReporter.isEligibleForReport(ctx, rec) {
			continue
		}
		_, recFailure := a.reportRecord(ctx, rec, rec.PeriodEnd, marketplaceConns, result)
		if recFailure != nil && failureReason == "" {
			failureReason = recFailure.Reason
			providerErrorCode = recFailure.ProviderErrorCode
		}
	}

	var finalUsageFlush *usagerecord.UsageRecord
	if daily {
		finalUsageFlush, err = a.createOrGetDailyPolicyCancellationRecord(ctx, input.SubscriptionID, cancelAt, subMappings[0].CreatedAt)
	} else {
		var computedThrough time.Time
		computedThrough, err = a.lastComputedPeriodEnd(ctx, input.SubscriptionID, subMappings)
		if err == nil {
			finalUsageFlush, err = a.finalUsageRecord(ctx, input.SubscriptionID, computedThrough, cancelAt, environmentID)
		}
	}
	if err != nil {
		a.logger.Error(ctx, "marketplace subscription flush: failed to prepare final usage", "subscription_id", input.SubscriptionID, "error", err)
		return nil, temporal.NewApplicationErrorWithCause(err.Error(), string(types.MarketplaceFailureReasonFlushFailed), err, result)
	}

	// An ineligible record — non-USD, or a negative amount — can never be accepted, so it is not
	// reported. The eligibility check logs which of the two it was.
	finalUsageFlushFailed := false
	if finalUsageFlush != nil && a.mktplaceReporter.isEligibleForReport(ctx, finalUsageFlush) {
		result.FinalRecordID = finalUsageFlush.ID
		result.PeriodStart = finalUsageFlush.PeriodStart
		result.PeriodEnd = finalUsageFlush.PeriodEnd

		// The providers receive cancelAt less the margin; the stored row keeps the true instant.
		var finalFailure *webhookDto.MarketplaceError
		finalUsageFlushFailed, finalFailure = a.reportRecord(ctx, finalUsageFlush, cancelAt.Add(-reportTimestampSafetyMargin), marketplaceConns, result)
		if finalFailure != nil && failureReason == "" {
			failureReason = finalFailure.Reason
			providerErrorCode = finalFailure.ProviderErrorCode
		}
	}

	if connectionResolutionFailed || finalUsageFlushFailed || result.RecordsFailed > 0 {
		// Returning an error retries the whole activity; connections already holding a sync entry are
		// skipped on retry. The error type carries the reason, and details carry the attempt result
		// followed by the optional structured provider code.
		flushErr := ierr.NewErrorf("marketplace subscription flush failed for subscription %s", input.SubscriptionID).
			WithReportableDetails(map[string]any{
				"subscription_id":              input.SubscriptionID,
				"connection_resolution_failed": connectionResolutionFailed,
				"final_usage_flush_failed":     finalUsageFlushFailed,
				"records_failed":               result.RecordsFailed,
				"records_succeeded":            result.RecordsSucceeded,
				"records_skipped":              result.RecordsSkipped,
			}).
			Mark(ierr.ErrInternal)
		if failureReason == "" {
			failureReason = types.MarketplaceFailureReasonFlushFailed
		}
		return nil, temporal.NewApplicationErrorWithCause(flushErr.Error(), string(failureReason), flushErr, result, providerErrorCode)
	}

	// Emitted through the structured logger, not the workflow logger, so a completed run is greppable
	// under the same prefix as this activity's failures.
	a.logger.Info(ctx, "marketplace subscription flush: completed",
		"tenant_id", tenantID, "environment_id", environmentID,
		"subscription_id", input.SubscriptionID,
		"final_record_id", result.FinalRecordID,
		"records_succeeded", result.RecordsSucceeded,
		"records_skipped", result.RecordsSkipped)
	return result, nil
}

// reportRecord reports one record to every marketplace its subscription holds an agreement on, persists the
// outcome, and records it on result. It reports whether the record was left unreported, along with
// the first failure observed for the record, which fails the run so Temporal retries it.
func (a *FlushActivities) reportRecord(
	ctx context.Context,
	rec *usagerecord.UsageRecord,
	reportPeriodEnd time.Time,
	marketplaceConns []*marketplaceConnection,
	result *temporalModels.MarketplaceSubscriptionFinalUsageFlushWorkflowResult,
) (failed bool, failure *webhookDto.MarketplaceError) {
	if rec.Synced {
		return false, nil
	}

	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)

	var reportableConns []*marketplaceConnection
	for _, marketplaceConn := range marketplaceConns {
		if marketplaceConn.hasAgreementFor(rec.SubscriptionID) {
			reportableConns = append(reportableConns, marketplaceConn)
		}
	}
	if len(reportableConns) == 0 {
		// No provider can be reached, so the record stays exactly as it is: unreported and unsynced.
		// A connection resolved for the subscription's marketplace, but the subscription holds no
		// agreement there: its mapping carries no provider entity id.
		a.logger.Error(ctx, "marketplace subscription flush: usage record has no connection to report to",
			"tenant_id", tenantID, "environment_id", environmentID, "subscription_id", rec.SubscriptionID,
			"usage_record_id", rec.ID, "connections_resolved", len(marketplaceConns),
			"error", "subscription holds no agreement on any resolved marketplace",
			"stage", "relevant_connections")
		result.RecordsFailed++
		result.FailedUsageRecords = append(result.FailedUsageRecords, usageRecordSnapshot(rec))
		if len(marketplaceConns) > 0 {
			return true, webhookDto.NewMarketplaceError(types.MarketplaceFailureReasonConnectionUnavailable, "")
		}
		return true, nil
	}

	reportedRec := *rec
	// Only the final submission overrides the stored timestamp. Leave daily
	// backlog records at their original creation time.
	if !reportPeriodEnd.Equal(rec.PeriodEnd) {
		reportedRec.CreatedAt = reportPeriodEnd
	}
	reportedRec.PeriodEnd = reportPeriodEnd
	reportedMarketplaces, failures := a.mktplaceReporter.reportRecordToMarketplaces(ctx, &reportedRec, reportableConns)
	rec.Syncs = reportedRec.Syncs
	rec.Synced = reportedRec.Synced
	a.logReported(ctx, rec, reportedMarketplaces)

	for _, marketplaceConn := range reportableConns {
		if connFailure, ok := failures[string(marketplaceConn.conn.ProviderType)]; ok && failure == nil {
			failure = connFailure
		}
	}

	if err := a.usageRecordRepo.MarkSynced(ctx, rec.ID, rec.Syncs, rec.Synced); err != nil {
		a.logger.Error(ctx, "marketplace subscription flush: failed to record usage sync state",
			"tenant_id", tenantID, "environment_id", environmentID, "subscription_id", rec.SubscriptionID,
			"usage_record_id", rec.ID, "error", err, "stage", "mark_synced")
		rec.Synced = false
	}

	// A record that reached every marketplace it has an agreement on but was skipped by all of them is not a
	// success: nothing was posted anywhere.
	anyAccepted := false
	for _, marketplaceConn := range reportableConns {
		if entry, ok := rec.Syncs[string(marketplaceConn.conn.ProviderType)]; ok && entry.IsSynced() {
			anyAccepted = true
			break
		}
	}

	switch {
	case !rec.Synced:
		result.RecordsFailed++
		result.FailedUsageRecords = append(result.FailedUsageRecords, usageRecordSnapshot(rec))
		return true, failure
	case anyAccepted:
		result.RecordsSucceeded++
	default:
		result.RecordsSkipped++
	}
	return false, nil
}

// logReported logs one line per connection that accepted this record on this run.
func (a *FlushActivities) logReported(ctx context.Context, rec *usagerecord.UsageRecord, reportedMarketplaces []string) {
	for _, marketplace := range reportedMarketplaces {
		entry := rec.Syncs[marketplace]
		a.logger.Info(ctx, "marketplace subscription flush: usage record synced",
			"tenant_id", types.GetTenantID(ctx), "environment_id", types.GetEnvironmentID(ctx),
			"subscription_id", rec.SubscriptionID, "usage_record_id", rec.ID,
			"marketplace", marketplace, "agreement_id", entry.AgreementID,
			"reporting_id", entry.ReportingID)
	}
}

// lastComputedPeriodEnd returns where the final window starts: the latest period_end across every row,
// synced or not, so no span is billed twice and a cancellation backdated into a snapshot computes
// nothing. With no row yet it is the earliest mapping's creation, when the subscription became reportable.
func (a *FlushActivities) lastComputedPeriodEnd(ctx context.Context, subscriptionID string, subMappings []*entityintegrationmapping.EntityIntegrationMapping) (time.Time, error) {
	rows, err := a.usageRecordRepo.List(ctx, &types.UsageRecordFilter{
		QueryFilter: &types.QueryFilter{
			Sort:  lo.ToPtr("period_end"),
			Order: lo.ToPtr(types.OrderDesc),
			Limit: lo.ToPtr(1),
		},
		SubscriptionID: subscriptionID,
	})
	if err != nil {
		return time.Time{}, err
	}
	if len(rows) > 0 {
		return rows[0].PeriodEnd, nil
	}

	earliest := subMappings[0].CreatedAt
	for _, m := range subMappings[1:] {
		if m.CreatedAt.Before(earliest) {
			earliest = m.CreatedAt
		}
	}
	return earliest, nil
}

// finalUsageRecord returns the stored record ending at cancelAt, or writes one covering [windowStart,
// cancelAt), or nil for a backdated cancellation. Matching on the end alone lets a retry find the earlier
// attempt's record even if a snapshot landed in between, so a resend keeps one identity.
func (a *FlushActivities) finalUsageRecord(ctx context.Context, subscriptionID string, windowStart, cancelAt time.Time, environmentID string) (*usagerecord.UsageRecord, error) {
	tenantID := types.GetTenantID(ctx)

	// Looked up before any computation: on a retry an earlier attempt has already written this record,
	// and there is no reason to recompute usage and charges only to discard them. A snapshot ending
	// exactly at cancelAt matches too, and already covers the final window.
	existing, err := a.usageRecordRepo.List(ctx, &types.UsageRecordFilter{
		QueryFilter: &types.QueryFilter{
			Sort:  lo.ToPtr("period_start"),
			Order: lo.ToPtr(types.OrderAsc),
			Limit: lo.ToPtr(1),
		},
		SubscriptionID: subscriptionID,
		PeriodEnd:      &cancelAt,
	})
	if err != nil {
		a.logger.Error(ctx, "marketplace subscription flush: failed to load the existing final usage record",
			"tenant_id", tenantID, "environment_id", environmentID, "subscription_id", subscriptionID,
			"error", err, "stage", "get_existing_usage_record")
		return nil, err
	}
	if len(existing) > 0 {
		a.logger.Info(ctx, "marketplace subscription flush: final usage record already exists, reporting it",
			"tenant_id", tenantID, "environment_id", environmentID, "subscription_id", subscriptionID,
			"usage_record_id", existing[0].ID, "period_start", existing[0].PeriodStart,
			"period_end", existing[0].PeriodEnd, "synced", existing[0].Synced)
		return existing[0], nil
	}

	if !cancelAt.After(windowStart) {
		return nil, nil
	}

	sub, _, err := a.subscriptionRepo.GetWithLineItems(ctx, subscriptionID)
	if err != nil {
		a.logger.Error(ctx, "marketplace subscription flush: failed to load subscription",
			"tenant_id", tenantID, "environment_id", environmentID, "subscription_id", subscriptionID,
			"error", err, "stage", "get_subscription")
		return nil, err
	}

	usageResp, err := a.subscriptionService.GetMeterUsageBySubscription(ctx, &dto.GetUsageBySubscriptionRequest{
		SubscriptionID: subscriptionID,
		StartTime:      windowStart,
		EndTime:        cancelAt,
		Source:         string(types.UsageSourceInvoiceCreation),
	})
	if err != nil {
		a.logger.Error(ctx, "marketplace subscription flush: failed to compute meter usage",
			"tenant_id", tenantID, "environment_id", environmentID, "subscription_id", subscriptionID,
			"customer_id", sub.CustomerID, "error", err, "stage", "get_meter_usage")
		return nil, err
	}

	_, totalAmount, err := a.billingService.CalculateMeterUsageCharges(
		ctx, sub, usageResp, windowStart, cancelAt, types.UsageSourceInvoiceCreation,
		nil,
	)
	if err != nil {
		a.logger.Error(ctx, "marketplace subscription flush: failed to calculate charges",
			"tenant_id", tenantID, "environment_id", environmentID, "subscription_id", subscriptionID,
			"customer_id", sub.CustomerID, "error", err, "stage", "calculate_charges")
		return nil, err
	}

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
		PeriodStart:        windowStart,
		PeriodEnd:          cancelAt,
		EnvironmentID:      environmentID,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}

	// An already-exists error here means a concurrent attempt won the race against the check above.
	// It is returned like any other failure: the next attempt's check finds that row and reports it.
	if err := a.usageRecordRepo.Create(ctx, rec); err != nil {
		a.logger.Error(ctx, "marketplace subscription flush: failed to create final usage record",
			"tenant_id", tenantID, "environment_id", environmentID, "subscription_id", subscriptionID,
			"customer_id", sub.CustomerID, "usage_record_id", rec.ID, "error", err,
			"stage", "create_usage_record")
		return nil, err
	}

	a.logger.Info(ctx, "marketplace subscription flush: final usage record created",
		"tenant_id", tenantID, "environment_id", environmentID,
		"subscription_id", rec.SubscriptionID, "customer_id", rec.CustomerID, "usage_record_id", rec.ID,
		"period_start", rec.PeriodStart, "period_end", rec.PeriodEnd, "amount", rec.Amount)
	return rec, nil
}

// PublishMarketplaceFlushWebhookActivity publishes a flush's final outcome, once every retry is
// spent: marketplace.usage_flush.completed, or marketplace.usage_flush.failed with every billable
// record the flush could not report. One event per marketplace the subscription holds an agreement on.
func (a *FlushActivities) PublishMarketplaceFlushWebhookActivity(ctx context.Context, input temporalModels.MarketplaceFlushWebhookInput) error {
	ctx = types.SetTenantID(ctx, input.TenantID)
	ctx = types.SetEnvironmentID(ctx, input.EnvironmentID)

	eventName := types.WebhookEventMarketplaceUsageFlushCompleted
	var failure *webhookDto.MarketplaceError
	if input.FailureReason != "" {
		eventName = types.WebhookEventMarketplaceUsageFlushFailed
		failure = webhookDto.NewMarketplaceError(input.FailureReason, input.ProviderErrorCode)
	}

	result := input.Result
	cancelAt := input.CancelAt.UTC()
	event := webhookDto.InternalMarketplaceEvent{
		SubscriptionID:     input.SubscriptionID,
		FailedUsageRecords: result.FailedUsageRecords,
		CancelAt:           &cancelAt,
		Error:              failure,
	}

	// A flush that failed before it resolved any agreement is still reported, without a marketplace.
	if len(result.Agreements) == 0 {
		if failure != nil {
			eventID := flushWebhookEventID(input.WorkflowRunID, input.SubscriptionID, eventName, nil, 0)
			return a.mktplaceReporter.marketplaceService.PublishWebhook(ctx, eventName, types.SystemEntityTypeSubscription, input.SubscriptionID, &event, eventID)
		}
		return nil
	}

	for i, flushAgreement := range result.Agreements {
		marketplaceEvent := event
		marketplaceEvent.Marketplace = flushAgreement.Marketplace
		marketplaceEvent.ConnectionID = flushAgreement.ConnectionID
		marketplaceEvent.AgreementID = flushAgreement.AgreementID
		eventID := flushWebhookEventID(input.WorkflowRunID, input.SubscriptionID, eventName, &flushAgreement, i)
		if err := a.mktplaceReporter.marketplaceService.PublishWebhook(ctx, eventName, types.SystemEntityTypeSubscription, input.SubscriptionID, &marketplaceEvent, eventID); err != nil {
			return err
		}
	}
	return nil
}

// flushWebhookEventID derives a stable system_events id (<= 50 chars) per workflow run and
// agreement so retries of PublishMarketplaceFlushWebhookActivity deduplicate in system_events and Svix.
func flushWebhookEventID(
	runID, subscriptionID string,
	eventName types.WebhookEventName,
	agreement *temporalModels.MarketplaceFlushAgreement,
	index int,
) string {
	if runID == "" {
		return ""
	}
	parts := []string{runID, subscriptionID, string(eventName)}
	if agreement != nil {
		parts = append(parts, string(agreement.Marketplace), agreement.ConnectionID, agreement.AgreementID, strconv.Itoa(index))
	} else {
		parts = append(parts, "no_agreement")
	}
	return marketplaceWebhookEventID(parts...)
}
