package service

import (
	"context"
	"sort"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/feature"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	eventsModels "github.com/flexprice/flexprice/internal/temporal/models/events"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/types"
)

const (
	// Consumer cache lifetime.
	suppressionCacheTTL      = 30 * time.Second
	abandonAge               = 60 * time.Minute
	guardTransactionDeadline = 60 * time.Second
)

// marketplaceProviderTypes have already reported and billed the usage outside
// Flexprice, so there is no invoice to point at.
var marketplaceProviderTypes = []string{
	string(types.IntegrationProviderTypeAWSMarketplace),
	string(types.IntegrationProviderTypeGCPMarketplace),
	string(types.IntegrationProviderTypeAzureMarketplace),
}

// EventDeletionService hard-deletes ingested events and the meter usage they
// produced, recording every deleted event first.
type EventDeletionService interface {
	// Delete accepts the request asynchronously.
	Delete(ctx context.Context, req *dto.DeleteEventsRequest) (*dto.DeleteEventsResponse, error)

	Get(ctx context.Context, requestID string) (*dto.EventDeletionStatusResponse, error)

	// Resume restarts a claimed DELETING request.
	Resume(ctx context.Context, requestID string) (*dto.DeleteEventsResponse, error)

	Claim(ctx context.Context, requestID string) (bool, error)

	// Refused means rows closed FAILED.
	Record(ctx context.Context, requestID string) (refused bool, err error)

	DeleteFrom(ctx context.Context, requestID string, table events.DeletionTable) error

	// Verify also re-arms deletes when not passed.
	Verify(ctx context.Context, requestID string) (passed bool, appended uint64, err error)

	RecomputeDrafts(ctx context.Context, requestID string) error

	Complete(ctx context.Context, requestID string) error

	Recheck(ctx context.Context, requestID string) error

	NoteFailure(ctx context.Context, requestID string, step types.EventDeletionStep, code string) error
}

type eventDeletionService struct {
	ServiceParams
	mutationPoll  time.Duration
	failingGrace  time.Duration
	startWorkflow func(ctx context.Context, requestID string) error
}

func NewEventDeletionService(params ServiceParams) EventDeletionService {
	return &eventDeletionService{
		ServiceParams: params,
		mutationPoll:  mutationPollInterval,
		failingGrace:  mutationFailingGrace,
		startWorkflow: startEventDeletionWorkflow,
	}
}

func startEventDeletionWorkflow(ctx context.Context, requestID string) error {
	temporalSvc := temporalservice.GetGlobalTemporalService()
	if temporalSvc == nil {
		return ierr.NewError("temporal service not available").
			WithHint("Event deletion needs the workflow engine, which is not running").
			Mark(ierr.ErrInternal)
	}

	_, err := temporalSvc.ExecuteWorkflow(ctx, types.TemporalEventDeletionWorkflow,
		eventsModels.EventDeletionWorkflowInput{RequestID: requestID})
	return err
}

func (s *eventDeletionService) Delete(ctx context.Context, req *dto.DeleteEventsRequest) (*dto.DeleteEventsResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	requestID := types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EVENT_DELETION_RUN)

	// Start first: failure leaves no fence.
	if err := s.startWorkflow(ctx, requestID); err != nil {
		return nil, err
	}

	guardCtx, cancel := context.WithTimeout(ctx, guardTransactionDeadline)
	defer cancel()

	if err := s.openRequest(guardCtx, req, requestID); err != nil {
		return nil, err
	}

	s.Logger.Info(ctx, "event deletion started",
		"request_id", requestID,
		"customer_count", len(req.ExternalCustomerIDs),
		"feature_count", len(req.FeatureIDs),
		"period_start", req.PeriodStart,
		"period_end", req.PeriodEnd,
	)

	return &dto.DeleteEventsResponse{
		RequestID: requestID,
		Status:    types.EventDeletionStatusDeleting,
	}, nil
}

func (s *eventDeletionService) Get(ctx context.Context, requestID string) (*dto.EventDeletionStatusResponse, error) {
	rows, err := s.loadRows(ctx, requestID)
	if err != nil {
		return nil, err
	}

	first := rows[0]

	return &dto.EventDeletionStatusResponse{
		RequestID:             first.RequestID,
		Status:                first.DeletionStatus,
		Step:                  first.Step,
		FailureReason:         first.FailureReason,
		LastError:             first.LastError,
		Attempts:              first.Attempts,
		DeletedEvents:         first.DeletedEvents,
		DeletedMeterUsageRows: first.DeletedMeterUsageRows,
		VerifiedAt:            first.VerifiedAt,
		RecheckedAt:           first.RecheckedAt,
		RecheckSurvivors:      first.RecheckSurvivors,
		RecheckReingested:     first.RecheckReingested,
		StartedAt:             first.StartedAt,
		CompletedAt:           first.CompletedAt,
		FailedAt:              first.FailedAt,
	}, nil
}

func (s *eventDeletionService) Resume(ctx context.Context, requestID string) (*dto.DeleteEventsResponse, error) {
	rows, err := s.loadRows(ctx, requestID)
	if err != nil {
		return nil, err
	}

	first := rows[0]
	if first.DeletionStatus != types.EventDeletionStatusDeleting || first.ClaimedAt == nil {
		return nil, ierr.NewError("event deletion request cannot be resumed").
			WithHint("Only a request that was claimed and is still deleting can be resumed").
			WithReportableDetails(map[string]interface{}{
				"request_id": requestID,
				"status":     first.DeletionStatus,
			}).
			Mark(ierr.ErrInvalidOperation)
	}

	// Already running counts as success.
	if err := s.startWorkflow(ctx, requestID); err != nil && !ierr.IsAlreadyExists(err) {
		return nil, err
	}

	return &dto.DeleteEventsResponse{
		RequestID: requestID,
		Status:    types.EventDeletionStatusDeleting,
	}, nil
}

// openRequest resolves the request, runs every guard and commits the state rows in
// one transaction. On return the invoicing hold and the suppression window are live.
func (s *eventDeletionService) openRequest(ctx context.Context, req *dto.DeleteEventsRequest, requestID string) error {
	meterIDs, err := s.resolveMeterIDs(ctx, req.FeatureIDs)
	if err != nil {
		return err
	}

	customers, err := s.resolveCustomers(ctx, req.ExternalCustomerIDs)
	if err != nil {
		return err
	}
	customerIDs := lo.Map(customers, func(c *customer.Customer, _ int) string { return c.ID })

	subs, err := s.resolveSubscriptions(ctx, customerIDs)
	if err != nil {
		return err
	}

	customerIDsToCheck := lo.Uniq(append(customerIDs,
		lo.Map(subs, func(sub *subscription.Subscription, _ int) string { return sub.CustomerID })...))

	affected := affectedSubscriptions(subs, meterIDs)

	// The fence must cover the same customers the guard checks. A subscription
	// owner pulled in by the parent hop is guarded but was not named, so without
	// this its invoice could finalize while its usage is being deleted.
	fenced, err := s.resolveCustomersByID(ctx, customerIDsToCheck)
	if err != nil {
		return err
	}
	externalIDByCustomerID := lo.SliceToMap(fenced, func(c *customer.Customer) (string, string) {
		return c.ID, c.ExternalID
	})
	fencedExternalIDs := lo.Uniq(lo.Compact(lo.Values(externalIDByCustomerID)))
	sort.Strings(fencedExternalIDs)

	startedAt := clock.Now()

	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		// At READ COMMITTED this guard read and finalization's gate read can both
		// pass without seeing the other's uncommitted write. Both sides take the
		// same key; sorted, so two holders cannot wait on each other.
		for _, externalCustomerID := range fencedExternalIDs {
			key := deletionLockKey(txCtx, externalCustomerID)
			if lockErr := s.DB.LockWithWait(txCtx, postgres.LockRequest{Key: key}); lockErr != nil {
				return ierr.WithError(lockErr).
					WithHint("Could not serialize the deletion against invoice finalization").
					WithReportableDetails(map[string]interface{}{"external_customer_id": externalCustomerID}).
					Mark(ierr.ErrDatabase)
			}
		}

		inProgress, listErr := s.EventDeletionRequestRepo.ListAll(txCtx,
			inProgressDeletionFilter(fencedExternalIDs))
		if listErr != nil {
			return listErr
		}
		// The fence ignores an abandoned row, but the unique partial index does not,
		// so it would refuse the insert below. Closed here rather than by a sweeper:
		// a tenant retrying the deletion is exactly when the stale row is in the way.
		abandoned, listErr := s.EventDeletionRequestRepo.ListAll(txCtx,
			abandonedDeletionFilter(fencedExternalIDs))
		if listErr != nil {
			return listErr
		}
		if len(abandoned) > 0 {
			abandonedIDs := lo.Map(abandoned, func(row *events.DeletionRequest, _ int) string { return row.ID })
			s.Logger.Error(txCtx, "closing event deletion requests abandoned by a dead process",
				"error", "event deletion request still DELETING past abandonAge",
				"request_count", len(abandonedIDs),
			)
			if markErr := s.EventDeletionRequestRepo.MarkTerminal(txCtx, abandonedIDs,
				types.EventDeletionStatusFailed, types.EventDeletionReasonAbandoned); markErr != nil {
				return markErr
			}
		}

		if len(inProgress) > 0 {
			return ierr.NewError("a deletion is already in progress for this customer").
				WithHint("Wait for the running deletion to finish before starting another one").
				WithReportableDetails(map[string]interface{}{
					"reason":               types.EventDeletionReasonDeletionInProgress,
					"external_customer_id": inProgress[0].ExternalCustomerID,
					"request_id":           inProgress[0].RequestID,
				}).
				Mark(ierr.ErrAlreadyExists)
		}

		if guardErr := s.guardMarketplace(txCtx, customerIDsToCheck, externalIDByCustomerID); guardErr != nil {
			return guardErr
		}

		if guardErr := s.guardFinalizedInvoices(txCtx, req, meterIDs, customerIDsToCheck, affected); guardErr != nil {
			return guardErr
		}

		rows := make([]*events.DeletionRequest, 0, len(fencedExternalIDs))
		for _, externalCustomerID := range fencedExternalIDs {
			rows = append(rows, &events.DeletionRequest{
				ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EVENT_DELETION_REQUEST),
				RequestID:          requestID,
				ExternalCustomerID: externalCustomerID,
				PeriodStart:        req.PeriodStart.UTC(),
				PeriodEnd:          req.PeriodEnd.UTC(),
				DeletionStatus:     types.EventDeletionStatusDeleting,
				StartedAt:          startedAt,
				SkipPayload:        lo.FromPtrOr(req.SkipPayload, true),
				NamedCustomerIDs:   req.ExternalCustomerIDs,
				MeterIDs:           meterIDs,
				EventIDs:           req.EventIDs,
			})
		}

		return s.EventDeletionRequestRepo.CreateBulk(txCtx, rows)
	})
}

// releaseDedupLocks drops the dedup lock for every deleted id, so a
// re-ingest under the same id lands. Best effort: a surviving lock only
// delays the re-ingest until its TTL.
func (s *eventDeletionService) releaseDedupLocks(ctx context.Context, eventIDs []string) {
	// Also covers a nil Locker, which is how a deployment without Redis arrives
	// here: dedup is off there, so no lock was ever taken.
	releaser, ok := s.Locker.(cache.KeyReleaser)
	if !ok {
		return
	}

	keys := lo.Map(eventIDs, func(id string, _ int) string {
		return cache.GenerateKey(ctx, cache.PrefixEvent, id)
	})
	if err := releaser.ReleaseKeys(ctx, keys...); err != nil {
		s.Logger.Error(ctx, "failed to release the deduplication locks for the deleted events",
			"error", err,
			"event_count", len(eventIDs),
		)
		return
	}

	s.Logger.Info(ctx, "released the deduplication locks for the deleted events", "event_count", len(eventIDs))
}

// recomputeDrafts recomputes the drafts the deletion made stale. The workflow
// covers only the current period, so older overlapping drafts are computed
// directly. Returns the first error so the caller can retry.
func (s *eventDeletionService) recomputeDrafts(ctx context.Context, subscriptionIDs []string, scope *events.MeterUsageQueryParams) error {
	if len(subscriptionIDs) == 0 {
		return nil
	}

	subscriptionService := NewSubscriptionService(s.ServiceParams)
	invoiceService := NewInvoiceService(s.ServiceParams)
	for _, subscriptionID := range subscriptionIDs {
		if _, err := subscriptionService.TriggerSubscriptionDraftAndComputeWorkflow(ctx, subscriptionID); err != nil {
			return err
		}

		filter := types.NewNoLimitInvoiceFilter()
		filter.InvoiceStatus = []types.InvoiceStatus{types.InvoiceStatusDraft}
		filter.SubscriptionID = subscriptionID
		filter.PeriodStartLT = lo.ToPtr(scope.EndTime)
		filter.PeriodEndGT = lo.ToPtr(scope.StartTime)
		filter.SkipLineItems = true
		drafts, err := s.InvoiceRepo.List(ctx, filter)
		if err != nil {
			return err
		}

		for _, draft := range drafts {
			if _, _, err := invoiceService.ComputeInvoice(ctx, draft.ID, nil); err != nil {
				return err
			}
		}
	}

	return nil
}

// resolveMeterIDs maps the named features to their meters. A request naming only
// unmetered features is refused rather than silently widening to the customer.
func (s *eventDeletionService) resolveMeterIDs(ctx context.Context, featureIDs []string) ([]string, error) {
	if len(featureIDs) == 0 {
		return nil, nil
	}

	filter := types.NewDefaultFeatureFilter()
	filter.FeatureIDs = featureIDs
	features, err := s.FeatureRepo.ListAll(ctx, filter)
	if err != nil {
		return nil, err
	}

	found := lo.SliceToMap(features, func(f *feature.Feature) (string, string) { return f.ID, f.MeterID })
	missing := lo.Filter(featureIDs, func(id string, _ int) bool {
		_, ok := found[id]
		return !ok
	})
	if len(missing) > 0 {
		return nil, ierr.NewError("unknown feature").
			WithHint("Every feature_id must exist in this environment").
			WithReportableDetails(map[string]interface{}{"feature_ids": missing}).
			Mark(ierr.ErrValidation)
	}

	meterIDs := lo.Uniq(lo.Compact(lo.Values(found)))
	if len(meterIDs) == 0 {
		return nil, ierr.NewError("none of the named features is metered").
			WithHint("Only metered features produce usage that can be deleted").
			WithReportableDetails(map[string]interface{}{"feature_ids": featureIDs}).
			Mark(ierr.ErrValidation)
	}
	return meterIDs, nil
}

// resolveCustomers reads the named customers. ListAll, not List: List carries
// Limit 50, which would truncate a 100-customer request and leave the rest unguarded.
func (s *eventDeletionService) resolveCustomers(ctx context.Context, externalCustomerIDs []string) ([]*customer.Customer, error) {
	filter := types.NewCustomerFilter()
	filter.ExternalIDs = externalCustomerIDs
	customers, err := s.CustomerRepo.ListAll(ctx, filter)
	if err != nil {
		return nil, err
	}

	found := lo.SliceToMap(customers, func(c *customer.Customer) (string, struct{}) {
		return c.ExternalID, struct{}{}
	})
	missing := lo.Filter(externalCustomerIDs, func(id string, _ int) bool {
		_, ok := found[id]
		return !ok
	})
	if len(missing) > 0 {
		return nil, ierr.NewError("unknown customer").
			WithHint("Every external_customer_id must exist in this environment").
			WithReportableDetails(map[string]interface{}{"external_customer_ids": missing}).
			Mark(ierr.ErrValidation)
	}
	return customers, nil
}

// resolveCustomersByID reads customers already known to exist, so no validation
// is needed. ListAll, not List, for the same pagination reason as above.
func (s *eventDeletionService) resolveCustomersByID(ctx context.Context, customerIDs []string) ([]*customer.Customer, error) {
	if len(customerIDs) == 0 {
		return nil, nil
	}
	filter := types.NewCustomerFilter()
	filter.CustomerIDs = customerIDs
	return s.CustomerRepo.ListAll(ctx, filter)
}

// resolveSubscriptions reads the customers' subscriptions with line items, then
// pulls in the parents, because an inherited child owns no line items. Every status,
// because the repository reads active only otherwise and a cancelled or paused
// subscription still holds the finalized invoices the guard has to see. Narrowing
// happens on the invoice, not here.
func (s *eventDeletionService) resolveSubscriptions(ctx context.Context, customerIDs []string) ([]*subscription.Subscription, error) {
	filter := types.NewSubscriptionFilter()
	filter.CustomerIDs = customerIDs
	filter.SubscriptionStatus = types.AllSubscriptionStatuses()
	filter.WithLineItems = true
	subs, err := s.SubRepo.ListAll(ctx, filter)
	if err != nil {
		return nil, err
	}

	known := lo.SliceToMap(subs, func(sub *subscription.Subscription) (string, struct{}) {
		return sub.ID, struct{}{}
	})
	parentIDs := make([]string, 0)
	for _, sub := range subs {
		parentID := lo.FromPtr(sub.ParentSubscriptionID)
		if parentID == "" {
			continue
		}
		if _, ok := known[parentID]; ok {
			continue
		}
		parentIDs = append(parentIDs, parentID)
	}
	parentIDs = lo.Uniq(parentIDs)
	if len(parentIDs) == 0 {
		return subs, nil
	}

	parentFilter := types.NewSubscriptionFilter()
	parentFilter.SubscriptionIDs = parentIDs
	parentFilter.SubscriptionStatus = types.AllSubscriptionStatuses()
	parentFilter.WithLineItems = true
	parents, err := s.SubRepo.ListAll(ctx, parentFilter)
	if err != nil {
		return nil, err
	}
	return append(subs, parents...), nil
}

// affectedSubscriptions narrows to the subscriptions carrying a meter in scope.
// With no meter set there is nothing to narrow with, so all of them are.
func affectedSubscriptions(subs []*subscription.Subscription, meterIDs []string) []*subscription.Subscription {
	if len(meterIDs) == 0 {
		return subs
	}
	return lo.Filter(subs, func(sub *subscription.Subscription, _ int) bool {
		return lo.SomeBy(sub.LineItems, func(item *subscription.SubscriptionLineItem) bool {
			return lo.Contains(meterIDs, item.GetMeterID())
		})
	})
}

// guardMarketplace refuses the request when any customer in scope reports usage
// to a marketplace.
func (s *eventDeletionService) guardMarketplace(ctx context.Context, customerIDs []string, externalIDByCustomerID map[string]string) error {
	if len(customerIDs) == 0 {
		return nil
	}

	filter := types.NewNoLimitEntityIntegrationMappingFilter()
	filter.EntityType = types.IntegrationEntityTypeCustomer
	filter.EntityIDs = customerIDs
	filter.ProviderTypes = marketplaceProviderTypes
	mappings, err := s.EntityIntegrationMappingRepo.List(ctx, filter)
	if err != nil {
		return err
	}
	if len(mappings) == 0 {
		return nil
	}

	blocking := mappings[0]
	return ierr.NewError("deletion is not allowed for a marketplace customer").
		WithHint("Usage for marketplace customers has already been reported and billed outside Flexprice").
		WithReportableDetails(map[string]interface{}{
			"reason":               types.EventDeletionReasonMarketplaceCustomer,
			"customer_id":          blocking.EntityID,
			"external_customer_id": externalIDByCustomerID[blocking.EntityID],
			"provider_type":        blocking.ProviderType,
		}).
		Mark(ierr.ErrInvalidOperation)
}

// guardFinalizedInvoices refuses the request when the period touches a finalized
// invoice. Subscription-level when features were named, customer-level otherwise.
func (s *eventDeletionService) guardFinalizedInvoices(
	ctx context.Context,
	req *dto.DeleteEventsRequest,
	meterIDs []string,
	customerIDs []string,
	affected []*subscription.Subscription,
) error {
	if len(meterIDs) > 0 {
		for _, sub := range affected {
			filter := s.finalizedInvoiceFilter(req)
			filter.SubscriptionID = sub.ID
			invoices, err := s.InvoiceRepo.List(ctx, filter)
			if err != nil {
				return err
			}
			if len(invoices) > 0 {
				return errFinalizedInvoiceBlocksDeletion(map[string]interface{}{
					"subscription_id": sub.ID,
					"customer_id":     sub.CustomerID,
					"invoice_id":      invoices[0].ID,
					"period_start":    invoices[0].PeriodStart,
					"period_end":      invoices[0].PeriodEnd,
				})
			}
		}
		return nil
	}

	for _, customerID := range customerIDs {
		filter := s.finalizedInvoiceFilter(req)
		filter.CustomerID = customerID
		invoices, err := s.InvoiceRepo.List(ctx, filter)
		if err != nil {
			return err
		}
		if len(invoices) > 0 {
			return errFinalizedInvoiceBlocksDeletion(map[string]interface{}{
				"customer_id":  customerID,
				"invoice_id":   invoices[0].ID,
				"period_start": invoices[0].PeriodStart,
				"period_end":   invoices[0].PeriodEnd,
			})
		}
	}

	// The finalization gate keys on both customer columns, so a delegated-invoicing
	// invoice billed to another customer must block here too. Without this the
	// guard is narrower than the gate and such an invoice would not stop the delete.
	subscriptionCustomerFilter := s.finalizedInvoiceFilter(req)
	subscriptionCustomerFilter.SubscriptionCustomerIDs = customerIDs
	invoices, err := s.InvoiceRepo.List(ctx, subscriptionCustomerFilter)
	if err != nil {
		return err
	}
	if len(invoices) > 0 {
		return errFinalizedInvoiceBlocksDeletion(map[string]interface{}{
			"customer_id":  lo.FromPtr(invoices[0].SubscriptionCustomerID),
			"invoice_id":   invoices[0].ID,
			"period_start": invoices[0].PeriodStart,
			"period_end":   invoices[0].PeriodEnd,
		})
	}
	return nil
}

// finalizedInvoiceFilter matches every finalized invoice whose period overlaps the
// requested one. Strict on both sides, because periods are half-open: [Jan, Feb)
// does not overlap a [Feb, Mar) deletion.
func (s *eventDeletionService) finalizedInvoiceFilter(req *dto.DeleteEventsRequest) *types.InvoiceFilter {
	filter := types.NewNoLimitInvoiceFilter()
	filter.InvoiceStatus = []types.InvoiceStatus{types.InvoiceStatusFinalized}
	filter.PeriodStartLT = lo.ToPtr(req.PeriodEnd.UTC())
	filter.PeriodEndGT = lo.ToPtr(req.PeriodStart.UTC())
	filter.SkipLineItems = true
	return filter
}

func errFinalizedInvoiceBlocksDeletion(details map[string]interface{}) error {
	details["reason"] = types.EventDeletionReasonFinalizedInvoiceExists
	return ierr.NewError("finalized invoice exists in the requested period").
		WithHint("Deletion is not allowed for a period that has already been invoiced").
		WithReportableDetails(details).
		Mark(ierr.ErrInvalidOperation)
}

// deletionLockKey is taken by both the deletion guard and the invoice finalization
// gate. It is the only thing that serializes their reads.
func deletionLockKey(ctx context.Context, externalCustomerID string) string {
	return "evtdel:" + types.GetTenantID(ctx) + ":" + types.GetEnvironmentID(ctx) + ":" + externalCustomerID
}

func inProgressDeletionFilter(externalCustomerIDs []string) *types.EventDeletionRequestFilter {
	filter := types.NewNoLimitEventDeletionRequestFilter()
	filter.DeletionStatus = types.EventDeletionStatusDeleting
	filter.ExternalCustomerIDs = externalCustomerIDs
	filter.ClaimedOrStartedAtGT = lo.ToPtr(clock.Now().Add(-abandonAge))
	return filter
}

func abandonedDeletionFilter(externalCustomerIDs []string) *types.EventDeletionRequestFilter {
	filter := types.NewNoLimitEventDeletionRequestFilter()
	filter.DeletionStatus = types.EventDeletionStatusDeleting
	filter.ExternalCustomerIDs = externalCustomerIDs
	filter.Claimed = lo.ToPtr(false)
	filter.StartedAtLT = lo.ToPtr(clock.Now().Add(-abandonAge))
	return filter
}
