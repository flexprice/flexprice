package service

import (
	"context"
	"fmt"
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
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/types"
)

const (
	// Consumer cache lifetime.
	suppressionCacheTTL      = 30 * time.Second
	guardTransactionDeadline = 60 * time.Second
	recheckDelay             = time.Hour
	legacyAbandonedAfter     = time.Hour

	// Caps deletions and rechecks per run.
	MaxPendingDeletions = 500
)

var marketplaceProviderTypes = []string{
	string(types.IntegrationProviderTypeAWSMarketplace),
	string(types.IntegrationProviderTypeGCPMarketplace),
	string(types.IntegrationProviderTypeAzureMarketplace),
}

type EventDeletionService interface {
	// Delete accepts the request asynchronously.
	Delete(ctx context.Context, req *dto.DeleteEventsRequest) (*dto.DeleteEventsResponse, error)

	Get(ctx context.Context, requestID string) (*dto.EventDeletionStatusResponse, error)

	// List pages requests newest first, one item per request.
	List(ctx context.Context, req *dto.ListEventDeletionsRequest) (*types.ListResponse[*dto.EventDeletionStatusResponse], error)

	// Retry requeues a failed DELETING request.
	Retry(ctx context.Context, requestID string) (*dto.DeleteEventsResponse, error)

	// ListPending lists due requests.
	ListPending(ctx context.Context) (*PendingEventDeletions, error)

	// Refused means rows closed FAILED.
	Record(ctx context.Context, requestID string) (refused bool, err error)

	DeleteFrom(ctx context.Context, requestID string, table events.DeletionTable) error

	Verify(ctx context.Context, requestID string) (passed bool, appended uint64, err error)

	RecomputeDrafts(ctx context.Context, requestID string) error

	Complete(ctx context.Context, requestID string) error

	Recheck(ctx context.Context, requestID string) error

	NoteFailure(ctx context.Context, requestID string, step types.EventDeletionStep, code string) error
}

// PendingEventDeletions is the first row per due request.
type PendingEventDeletions struct {
	Deletions []*events.DeletionRequest
	Rechecks  []*events.DeletionRequest
}

type eventDeletionService struct {
	ServiceParams
	mutationPoll time.Duration
	failingGrace time.Duration
	temporalUp   func() bool
}

func NewEventDeletionService(params ServiceParams) EventDeletionService {
	return &eventDeletionService{
		ServiceParams: params,
		mutationPoll:  mutationPollInterval,
		failingGrace:  mutationFailingGrace,
		temporalUp:    func() bool { return temporalservice.GetGlobalTemporalService() != nil },
	}
}

func (s *eventDeletionService) Delete(ctx context.Context, req *dto.DeleteEventsRequest) (*dto.DeleteEventsResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	if !s.temporalUp() {
		return nil, ierr.NewError("event deletion is unavailable without Temporal").
			WithHint("Event deletion needs the Temporal worker; enable Temporal").
			Mark(ierr.ErrInvalidOperation)
	}

	requestID := types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EVENT_DELETION_RUN)

	guardCtx, cancel := context.WithTimeout(ctx, guardTransactionDeadline)
	defer cancel()

	if err := s.openRequest(guardCtx, req, requestID); err != nil {
		return nil, err
	}

	s.Logger.Info(ctx, "event deletion queued",
		"request_id", requestID,
		"customer_count", len(req.ExternalCustomerIDs),
		"feature_count", len(req.FeatureIDs),
		"period_start", req.PeriodStart,
		"period_end", req.PeriodEnd,
	)

	return &dto.DeleteEventsResponse{RequestID: requestID}, nil
}

func (s *eventDeletionService) Get(ctx context.Context, requestID string) (*dto.EventDeletionStatusResponse, error) {
	rows, err := s.loadRows(ctx, requestID)
	if err != nil {
		return nil, err
	}

	return statusResponse(rows), nil
}

func (s *eventDeletionService) List(
	ctx context.Context,
	req *dto.ListEventDeletionsRequest,
) (*types.ListResponse[*dto.EventDeletionStatusResponse], error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	filter := req.Filter()

	rows, total, err := s.EventDeletionRequestRepo.ListRequests(ctx, filter)
	if err != nil {
		return nil, err
	}

	var requestIDs []string
	legs := make(map[string][]*events.DeletionRequest)
	for _, row := range rows {
		if _, seen := legs[row.RequestID]; !seen {
			requestIDs = append(requestIDs, row.RequestID)
		}
		legs[row.RequestID] = append(legs[row.RequestID], row)
	}

	items := make([]*dto.EventDeletionStatusResponse, 0, len(requestIDs))
	for _, requestID := range requestIDs {
		items = append(items, statusResponse(legs[requestID]))
	}

	resp := types.NewListResponse(items, total, filter.GetLimit(), filter.GetOffset())
	return &resp, nil
}

// statusResponse aggregates the legs of one request; rows must be non-empty.
func statusResponse(rows []*events.DeletionRequest) *dto.EventDeletionStatusResponse {
	first := rows[0]

	// Counts are final only once the deletes ran.
	var deletedEvents, deletedMeterUsageRows *uint64
	if first.Step.Deleted() {
		deletedEvents = &first.ManifestEvents
		deletedMeterUsageRows = &first.DeletedMeterUsageRows
	}

	externalCustomerIDs := first.ExternalCustomerIDs
	if len(externalCustomerIDs) == 0 {
		for _, row := range rows {
			externalCustomerIDs = append(externalCustomerIDs, row.ExternalCustomerID)
		}
		externalCustomerIDs = lo.Uniq(externalCustomerIDs)
	}

	return &dto.EventDeletionStatusResponse{
		RequestID:             first.RequestID,
		Status:                first.DeletionStatus,
		Step:                  first.Step,
		FailureReason:         first.FailureReason,
		LastError:             first.LastError,
		DeletedEvents:         deletedEvents,
		DeletedMeterUsageRows: deletedMeterUsageRows,
		Recheck:               first.Recheck,
		StartedAt:             first.StartedAt,
		CompletedAt:           first.CompletedAt,
		FailedAt:              first.FailedAt,
		ExternalCustomerIDs:   externalCustomerIDs,
		FeatureIDs:            first.FeatureIDs,
		EventIDsCount:         len(first.EventIDs),
		PeriodStart:           first.PeriodStart,
		PeriodEnd:             first.PeriodEnd,
		SkipPayload:           first.SkipPayload,
		CreatedBy:             first.CreatedBy,
		CreatedAt:             first.CreatedAt,
	}
}

func (s *eventDeletionService) Retry(ctx context.Context, requestID string) (*dto.DeleteEventsResponse, error) {
	rows, err := s.loadRows(ctx, requestID)
	if err != nil {
		return nil, err
	}

	first := rows[0]
	if first.DeletionStatus != types.EventDeletionStatusDeleting {
		return nil, ierr.NewError("event deletion request cannot be retried").
			WithHint("Only a request that is still deleting can be retried").
			WithReportableDetails(map[string]interface{}{
				"request_id": requestID,
				"status":     first.DeletionStatus,
			}).
			Mark(ierr.ErrInvalidOperation)
	}

	if first.Step == "" {
		return nil, ierr.NewError("event deletion request predates retry support").
			WithHint("This is a Phase 1 request closed automatically after an hour; resubmit the deletion after that").
			WithReportableDetails(map[string]interface{}{"request_id": requestID}).
			Mark(ierr.ErrInvalidOperation)
	}

	if lo.FromPtr(first.LastError) == "" {
		return nil, ierr.NewError("event deletion request is already queued").
			WithHint("The request is already queued for the next scheduled run; poll GET /v1/events/delete/{request_id} for status").
			WithReportableDetails(map[string]interface{}{"request_id": requestID}).
			Mark(ierr.ErrAlreadyExists)
	}

	progress := &events.DeletionProgress{ClearLastError: true}
	if err := s.EventDeletionRequestRepo.UpdateProgress(ctx, requestID, progress); err != nil {
		return nil, err
	}

	return &dto.DeleteEventsResponse{RequestID: requestID}, nil
}

func (s *eventDeletionService) ListPending(ctx context.Context) (*PendingEventDeletions, error) {
	now := clock.Now()

	deletingFilter := types.NewNoLimitEventDeletionRequestFilter()
	deletingFilter.DeletionStatus = types.EventDeletionStatusDeleting
	deletingFilter.HasLastError = lo.ToPtr(false)
	deletingFilter.StartedAtLT = lo.ToPtr(now.Add(-suppressionCacheTTL))
	deleting, err := s.EventDeletionRequestRepo.ListAll(ctx, deletingFilter)
	if err != nil {
		return nil, err
	}

	recheckFilter := types.NewNoLimitEventDeletionRequestFilter()
	recheckFilter.DeletionStatus = types.EventDeletionStatusCompleted
	recheckFilter.CompletedAtLT = lo.ToPtr(now.Add(-recheckDelay))
	recheckFilter.Rechecked = lo.ToPtr(false)
	recheckFilter.HasLastError = lo.ToPtr(false)
	completed, err := s.EventDeletionRequestRepo.ListAll(ctx, recheckFilter)
	if err != nil {
		return nil, err
	}

	// Legacy rows have no step.
	var staleLegacyIDs []string
	current := make([]*events.DeletionRequest, 0, len(deleting))
	for _, row := range deleting {
		if row.Step != "" {
			current = append(current, row)
			continue
		}

		if row.StartedAt.Before(now.Add(-legacyAbandonedAfter)) {
			staleLegacyIDs = append(staleLegacyIDs, row.ID)
		}
	}

	if len(staleLegacyIDs) > 0 {
		err := s.EventDeletionRequestRepo.MarkTerminal(ctx, staleLegacyIDs,
			types.EventDeletionStatusFailed, types.EventDeletionReasonAbandoned)
		if err != nil {
			return nil, err
		}

		s.Logger.Info(ctx, "closed abandoned legacy event deletion rows", "row_ids", staleLegacyIDs)
	}

	completed = lo.Filter(completed, func(row *events.DeletionRequest, _ int) bool {
		return row.Step != ""
	})

	return &PendingEventDeletions{
		Deletions: firstRowPerRequest(current, func(row *events.DeletionRequest) time.Time { return row.StartedAt }),
		Rechecks: firstRowPerRequest(completed, func(row *events.DeletionRequest) time.Time {
			return lo.FromPtr(row.CompletedAt)
		}),
	}, nil
}

func firstRowPerRequest(rows []*events.DeletionRequest, at func(*events.DeletionRequest) time.Time) []*events.DeletionRequest {
	sort.SliceStable(rows, func(i, j int) bool { return at(rows[i]).Before(at(rows[j])) })

	unique := lo.UniqBy(rows, func(row *events.DeletionRequest) string { return row.RequestID })
	if len(unique) > MaxPendingDeletions {
		return unique[:MaxPendingDeletions]
	}

	return unique
}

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

	// Fence covers every guarded customer.
	fenced, err := s.resolveCustomersByID(ctx, customerIDsToCheck)
	if err != nil {
		return err
	}
	externalIDByCustomerID := lo.SliceToMap(fenced, func(c *customer.Customer) (string, string) {
		return c.ID, c.ExternalID
	})
	fencedExternalIDs := lo.Uniq(lo.Compact(lo.Values(externalIDByCustomerID)))
	sort.Strings(fencedExternalIDs)

	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		// Advisory lock serializes guard and gate.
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
		if len(inProgress) > 0 {
			return ierr.NewError("a deletion is already in progress for this customer").
				WithHint("Check its status at GET /v1/events/delete/{request_id} and retry it if it recorded a failure").
				WithReportableDetails(map[string]interface{}{
					"reason":               types.EventDeletionReasonDeletionInProgress,
					"external_customer_id": inProgress[0].ExternalCustomerID,
					"request_id":           inProgress[0].RequestID,
					"step":                 inProgress[0].Step,
					"last_error":           lo.FromPtr(inProgress[0].LastError),
				}).
				Mark(ierr.ErrAlreadyExists)
		}

		if guardErr := s.guardMarketplace(txCtx, customerIDsToCheck, externalIDByCustomerID); guardErr != nil {
			return guardErr
		}

		if guardErr := s.guardFinalizedInvoices(txCtx, req, meterIDs, customerIDsToCheck, affected); guardErr != nil {
			return guardErr
		}

		if guardErr := s.guardManuallyEditedDrafts(txCtx, req, affected); guardErr != nil {
			return guardErr
		}

		// Suppression wait counts from commit.
		startedAt := clock.Now()
		rows := make([]*events.DeletionRequest, 0, len(fencedExternalIDs))
		for _, externalCustomerID := range fencedExternalIDs {
			rows = append(rows, &events.DeletionRequest{
				ID:                  types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EVENT_DELETION_REQUEST),
				RequestID:           requestID,
				ExternalCustomerID:  externalCustomerID,
				PeriodStart:         req.PeriodStart.UTC(),
				PeriodEnd:           req.PeriodEnd.UTC(),
				DeletionStatus:      types.EventDeletionStatusDeleting,
				Step:                types.EventDeletionStepWaiting,
				StartedAt:           startedAt,
				SkipPayload:         lo.FromPtrOr(req.SkipPayload, true),
				ExternalCustomerIDs: req.ExternalCustomerIDs,
				FeatureIDs:          req.FeatureIDs,
				EventIDs:            req.EventIDs,
			})
		}

		return s.EventDeletionRequestRepo.CreateBulk(txCtx, rows)
	})
}

func (s *eventDeletionService) releaseDedupLocks(ctx context.Context, eventIDs []string) error {
	// Nil locker disables dedup locks.
	releaser, ok := s.Locker.(cache.KeyReleaser)
	if !ok {
		return nil
	}

	keys := lo.Map(eventIDs, func(id string, _ int) string {
		return cache.GenerateKey(ctx, cache.PrefixEvent, id)
	})
	if err := releaser.ReleaseKeys(ctx, keys...); err != nil {
		s.Logger.Error(ctx, "failed to release the deduplication locks for the deleted events",
			"error", err,
			"event_count", len(eventIDs),
		)
		return err
	}

	s.Logger.Info(ctx, "released the deduplication locks for the deleted events", "event_count", len(eventIDs))
	return nil
}

func (s *eventDeletionService) recomputeDrafts(ctx context.Context, subscriptionIDs []string, scope *events.MeterUsageQueryParams) error {
	if len(subscriptionIDs) == 0 {
		return nil
	}

	invoiceService := NewInvoiceService(s.ServiceParams)
	for _, subscriptionID := range subscriptionIDs {
		if err := s.computeDrafts(ctx, invoiceService, subscriptionID, scope); err != nil {
			return err
		}
	}

	return nil
}

func (s *eventDeletionService) computeDrafts(
	ctx context.Context,
	invoiceService InvoiceService,
	subscriptionID string,
	scope *events.MeterUsageQueryParams,
) error {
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
		if draft.IsManuallyEdited {
			return ierr.NewError("draft invoice was manually edited during the deletion").
				WithHint("Void the draft, then retry the deletion").
				WithReportableDetails(map[string]interface{}{
					"reason":          types.EventDeletionReasonManuallyEditedDraft,
					"subscription_id": subscriptionID,
					"invoice_id":      draft.ID,
				}).
				Mark(ierr.ErrValidation)
		}

		if _, _, err := invoiceService.ComputeInvoice(ctx, draft.ID, nil); err != nil {
			return fmt.Errorf("%w: %w", types.ErrEventDeletionRetryable, err)
		}
	}

	return nil
}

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

func (s *eventDeletionService) resolveCustomersByID(ctx context.Context, customerIDs []string) ([]*customer.Customer, error) {
	if len(customerIDs) == 0 {
		return nil, nil
	}
	filter := types.NewCustomerFilter()
	filter.CustomerIDs = customerIDs
	return s.CustomerRepo.ListAll(ctx, filter)
}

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

func (s *eventDeletionService) guardFinalizedInvoices(
	ctx context.Context,
	req *dto.DeleteEventsRequest,
	meterIDs []string,
	customerIDs []string,
	affected []*subscription.Subscription,
) error {
	// Parent subscriptions bill child usage under their own customer.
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

	if len(meterIDs) > 0 {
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

	// Gate keys on both customer columns.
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

func (s *eventDeletionService) guardManuallyEditedDrafts(
	ctx context.Context,
	req *dto.DeleteEventsRequest,
	affected []*subscription.Subscription,
) error {
	for _, sub := range affected {
		filter := s.finalizedInvoiceFilter(req)
		filter.InvoiceStatus = []types.InvoiceStatus{types.InvoiceStatusDraft}
		filter.SubscriptionID = sub.ID
		drafts, err := s.InvoiceRepo.List(ctx, filter)
		if err != nil {
			return err
		}

		for _, draft := range drafts {
			if !draft.IsManuallyEdited {
				continue
			}

			return ierr.NewError("manually edited draft invoice exists in the requested period").
				WithHint("Draft invoices with manual edits cannot be recomputed; void or finalize the draft first").
				WithReportableDetails(map[string]interface{}{
					"reason":          types.EventDeletionReasonManuallyEditedDraft,
					"subscription_id": sub.ID,
					"customer_id":     sub.CustomerID,
					"invoice_id":      draft.ID,
					"period_start":    draft.PeriodStart,
					"period_end":      draft.PeriodEnd,
				}).
				Mark(ierr.ErrValidation)
		}
	}

	return nil
}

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

// Shared with invoice finalization gate.
func deletionLockKey(ctx context.Context, externalCustomerID string) string {
	return "evtdel:" + types.GetTenantID(ctx) + ":" + types.GetEnvironmentID(ctx) + ":" + externalCustomerID
}

func inProgressDeletionFilter(externalCustomerIDs []string) *types.EventDeletionRequestFilter {
	filter := types.NewNoLimitEventDeletionRequestFilter()
	filter.DeletionStatus = types.EventDeletionStatusDeleting
	filter.ExternalCustomerIDs = externalCustomerIDs
	return filter
}
