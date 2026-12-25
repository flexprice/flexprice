package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/sourcegraph/conc/pool"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/price"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/kafka"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/publisher"
	"github.com/flexprice/flexprice/internal/tracing"
	"github.com/flexprice/flexprice/internal/types"
)

type EventService interface {
	CreateEvent(ctx context.Context, createEventRequest *dto.IngestEventRequest) error
	BulkCreateEvents(ctx context.Context, createEventRequest *dto.BulkIngestEventRequest) error
	GetUsage(ctx context.Context, getUsageRequest *dto.GetUsageRequest) (*events.AggregationResult, error)
	GetUsageByMeter(ctx context.Context, getUsageByMeterRequest *dto.GetUsageByMeterRequest) (*events.AggregationResult, error)
	BulkGetUsageByMeter(ctx context.Context, req []*dto.GetUsageByMeterRequest) (map[string]*events.AggregationResult, error)
	// BulkGetUsageByMeterSync fetches each meter sequentially; any failure returns (nil, err) with no partial map.
	BulkGetUsageByMeterSync(ctx context.Context, req []*dto.GetUsageByMeterRequest) (map[string]*events.AggregationResult, error)
	GetEvents(ctx context.Context, req *dto.GetEventsRequest) (*dto.GetEventsResponse, error)
	GetMonitoringData(ctx context.Context, req *dto.GetMonitoringDataRequest) (*dto.GetMonitoringDataResponse, error)
}

type eventService struct {
	eventRepo      events.Repository
	meterUsageRepo events.MeterUsageRepository
	meterRepo      meter.Repository
	publisher      publisher.EventPublisher
	logger         *logger.Logger
	config         *config.Configuration
	tracingSvc     *tracing.Service
	deletionWindow EventDeletionWindowService
}

func NewEventService(
	eventRepo events.Repository,
	meterUsageRepo events.MeterUsageRepository,
	meterRepo meter.Repository,
	publisher publisher.EventPublisher,
	logger *logger.Logger,
	config *config.Configuration,
	tracingSvc *tracing.Service,
	deletionWindow EventDeletionWindowService,
) EventService {
	return &eventService{
		eventRepo:      eventRepo,
		meterUsageRepo: meterUsageRepo,
		meterRepo:      meterRepo,
		publisher:      publisher,
		logger:         logger,
		config:         config,
		tracingSvc:     tracingSvc,
		deletionWindow: deletionWindow,
	}
}

// refuseDuringDeletion rejects an event belonging to a deletion still running for
// that customer. Refused here rather than held at the consumer: a held message
// blocks its whole Kafka partition, which carries other customers and other
// tenants. Only the named customer is affected, and the caller can retry.
func (s *eventService) refuseDuringDeletion(ctx context.Context, event *events.Event) error {
	if s.deletionWindow == nil || !s.deletionWindow.IsSuppressed(ctx, event.ExternalCustomerID, event.Timestamp) {
		return nil
	}

	return ierr.NewError("an event deletion is in progress for this customer and period").
		WithHint("Retry once the running deletion for this customer finishes").
		WithReportableDetails(map[string]interface{}{
			"external_customer_id": event.ExternalCustomerID,
			"timestamp":            event.Timestamp,
		}).
		Mark(ierr.ErrAlreadyExists)
}

func (s *eventService) CreateEvent(ctx context.Context, createEventRequest *dto.IngestEventRequest) error {
	if err := createEventRequest.Validate(); err != nil {
		return err
	}

	event := createEventRequest.ToEvent(ctx)

	if err := s.refuseDuringDeletion(ctx, event); err != nil {
		return err
	}

	if err := s.publisher.Publish(ctx, event); err != nil {
		s.logger.With(
			"event_id", event.ID,
			"error", err,
		).Error("failed to publish event")
		return publishFailure(err, "Event could not be accepted, please retry")
	}

	createEventRequest.EventID = event.ID
	return nil
}

// CreateBulkEvents creates multiple events in a single operation
func (s *eventService) BulkCreateEvents(ctx context.Context, events *dto.BulkIngestEventRequest) error {
	if len(events.Events) == 0 {
		return nil
	}

	// Batched path: one ClickHouse INSERT per batch downstream. Disabled falls back to one
	// message per event, leaving the `events` topic and its consumers untouched.
	if s.config != nil && s.config.Event.BulkPublishEnabled {
		return s.bulkCreateEventsBatched(ctx, events)
	}

	// Publish failures don't stop the remaining events.
	var failed []error
	allTooLarge := true
	for _, event := range events.Events {
		err := s.CreateEvent(ctx, event)
		if err == nil {
			continue
		}
		tooLarge := kafka.IsMessageTooLarge(err)
		if !tooLarge && !ierr.IsServiceUnavailable(err) {
			return err
		}
		allTooLarge = allTooLarge && tooLarge
		failed = append(failed, err)
	}

	switch {
	case len(failed) == 0:
		return nil
	case allTooLarge:
		return failed[0]
	}
	s.logger.Error(ctx, "failed to publish some events", "failed_count", len(failed), "event_count", len(events.Events), "error", errors.Join(failed...))
	return ierr.NewError(fmt.Sprintf("%d of %d events could not be published", len(failed), len(events.Events))).
		WithHint("Some events could not be accepted, please retry").
		Mark(ierr.ErrServiceUnavailable)
}

// publishFailure: oversize is 400, else 503.
func publishFailure(err error, retryHint string) error {
	if kafka.IsMessageTooLarge(err) {
		return ierr.WithError(err).
			WithHint("Event exceeds the maximum allowed message size").
			Mark(ierr.ErrValidation)
	}
	return ierr.WithError(err).
		WithHint(retryHint).
		Mark(ierr.ErrServiceUnavailable)
}

// bulkCreateEventsBatched validates every event up front so a bad event fails the request
// instead of poisoning a batch the consumer would retry whole.
func (s *eventService) bulkCreateEventsBatched(ctx context.Context, req *dto.BulkIngestEventRequest) error {
	domainEvents := make([]*events.Event, 0, len(req.Events))
	for _, createEventRequest := range req.Events {
		if err := createEventRequest.Validate(); err != nil {
			return err
		}
		event := createEventRequest.ToEvent(ctx)
		if err := s.refuseDuringDeletion(ctx, event); err != nil {
			return err
		}
		createEventRequest.EventID = event.ID
		domainEvents = append(domainEvents, event)
	}

	if err := s.publisher.PublishBatch(ctx, domainEvents); err != nil {
		s.logger.Error(ctx, "failed to publish event batch", "event_count", len(domainEvents), "error", err)
		return publishFailure(err, "Events could not be accepted, please retry")
	}

	return nil
}

func (s *eventService) GetUsage(ctx context.Context, getUsageRequest *dto.GetUsageRequest) (*events.AggregationResult, error) {
	if err := getUsageRequest.Validate(); err != nil {
		return nil, err
	}

	result, err := s.eventRepo.GetUsage(ctx, getUsageRequest.ToUsageParams())
	if err != nil {
		return nil, err
	}

	result.PriceID = getUsageRequest.PriceID
	result.MeterID = getUsageRequest.MeterID
	return result, nil
}

func (s *eventService) GetUsageByMeter(ctx context.Context, req *dto.GetUsageByMeterRequest) (*events.AggregationResult, error) {
	var m *meter.Meter
	var err error
	if req.Meter == nil {
		m, err = s.meterRepo.GetMeter(ctx, req.MeterID)
		if err != nil {
			return nil, err
		}
	} else {
		m = req.Meter
	}

	// Merge single and multiple external customer IDs
	externalCustomerIDs := make([]string, 0)
	if req.ExternalCustomerID != "" {
		externalCustomerIDs = append(externalCustomerIDs, req.ExternalCustomerID)
	}
	if len(req.ExternalCustomerIDs) > 0 {
		externalCustomerIDs = append(externalCustomerIDs, req.ExternalCustomerIDs...)
	}
	externalCustomerIDs = lo.Uniq(externalCustomerIDs)

	getUsageRequest := dto.GetUsageRequest{
		ExternalCustomerIDs:     externalCustomerIDs,
		CustomerID:              req.CustomerID,
		EventName:               m.EventName,
		PropertyName:            m.Aggregation.Field,
		AggregationType:         m.Aggregation.Type,
		StartTime:               req.StartTime,
		WindowSize:              req.WindowSize,
		EndTime:                 req.EndTime,
		Filters:                 req.Filters,
		ExcludedPropertyFilters: m.ExclusionFilters(),
		PriceID:                 req.PriceID,
		MeterID:                 req.MeterID,
		BillingAnchor:           req.BillingAnchor,
		Timezone:                req.Timezone,
	}

	// Pass the multiplier from meter configuration if it's a SUM_WITH_MULTIPLIER aggregation
	if m.Aggregation.Type == types.AggregationSumWithMultiplier {
		getUsageRequest.Multiplier = m.Aggregation.Multiplier
	}

	// Resolve the effective bucket size for this (price, meter) pair. req.Price is
	// nil for price-less callers (the raw usage endpoint), which falls back to the
	// meter's legacy value. The aggregators branch on BucketSize, not WindowSize,
	// so it has to be set here or a bucketed price silently runs the
	// non-windowed query.
	if price.IsBucketedMax(req.Price, m) || price.IsBucketedSum(req.Price, m) {
		getUsageRequest.BucketSize = price.ResolveBucketSize(req.Price, m)
	}

	// Pass meter-level GroupBy through as "properties.<X>" so the request
	// matches the unified GroupBy []string contract.
	if m.Aggregation.GroupBy != "" {
		getUsageRequest.GroupBy = []string{"properties." + m.Aggregation.GroupBy}
	}

	getUsage := s.GetUsage
	if m.UsesExpression() {
		getUsage = s.getMeteredUsage
		// The meter's own filters ran when each event was counted. Running them again would drop
		// usage from before a filter was added, which the invoice keeps.
		getUsageRequest.Filters = lo.OmitBy(req.Filters, func(key string, values []string) bool {
			return slices.Equal(values, m.InclusionFilters()[key])
		})
	}

	usage, err := getUsage(ctx, &getUsageRequest)
	if err != nil {
		return nil, err
	}

	if m.ResetUsage == types.ResetUsageNever {
		getHistoricUsageRequest := getUsageRequest
		getHistoricUsageRequest.StartTime = time.Time{}
		getHistoricUsageRequest.EndTime = req.StartTime
		getHistoricUsageRequest.WindowSize = ""

		historicUsage, err := getUsage(ctx, &getHistoricUsageRequest)
		if err != nil {
			return nil, err
		}

		return s.combineResults(historicUsage, usage, m), nil
	}
	return usage, nil
}

// getMeteredUsage is GetUsage from meter_usage, which holds only the events the consumer counted.
// Raw events hold every event, and SQL cannot run the meter's expression to leave out the rest.
func (s *eventService) getMeteredUsage(ctx context.Context, req *dto.GetUsageRequest) (*events.AggregationResult, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if req.CustomerID != "" {
		return nil, ierr.NewError("customer_id is not supported for a meter with an expression").
			WithHint("Use external_customer_id to read the usage of a meter with an expression").
			Mark(ierr.ErrValidation)
	}

	params := &events.MeterUsageQueryParams{
		TenantID:            types.GetTenantID(ctx),
		EnvironmentID:       types.GetEnvironmentID(ctx),
		ExternalCustomerIDs: req.ExternalCustomerIDs,
		MeterID:             req.MeterID,
		StartTime:           req.StartTime,
		EndTime:             req.EndTime,
		AggregationType:     req.AggregationType,
		WindowSize:          req.WindowSize,
		BillingAnchor:       req.BillingAnchor,
		Timezone:            req.Timezone,
		GroupBy:             req.GroupBy,
		PropertyFilters:     req.Filters,
		UseFinal:            true,
	}

	if req.BucketSize != "" {
		params.WindowSize = req.BucketSize
		result, err := s.meterUsageRepo.GetUsageForBucketedMeters(ctx, params)
		if err != nil {
			return nil, err
		}
		result.EventName = req.EventName
		result.PriceID = req.PriceID
		return result, nil
	}

	usage, err := s.meterUsageRepo.GetUsage(ctx, params)
	if err != nil {
		return nil, err
	}

	result := &events.AggregationResult{
		Value:      usage.TotalValue,
		EventCount: usage.EventCount,
		EventName:  req.EventName,
		Type:       req.AggregationType,
		MeterID:    req.MeterID,
		PriceID:    req.PriceID,
	}
	for _, point := range usage.Points {
		result.Results = append(result.Results, events.UsageResult{
			WindowSize: point.WindowStart,
			Value:      point.Value,
			EventCount: point.EventCount,
		})
	}
	return result, nil
}

// BulkGetUsageByMeter gets usage for multiple meters in parallel using the conc library
func (s *eventService) BulkGetUsageByMeter(ctx context.Context, req []*dto.GetUsageByMeterRequest) (map[string]*events.AggregationResult, error) {
	if len(req) == 0 {
		return make(map[string]*events.AggregationResult), nil
	}
	sentrySvc := s.tracingSvc

	// Get configuration values or use defaults
	// Reduced max workers and batch size to reduce ClickHouse CPU load
	maxWorkers := 3
	batchSize := 10
	timeoutDuration := 10000 * time.Millisecond // Increased from 3s to 10s per meter
	sleepBetweenBatches := 5 * time.Millisecond // 5ms sleep between batches

	// Log the configuration being used
	s.logger.With(
		"max_workers", maxWorkers,
		"batch_size", batchSize,
		"per_meter_timeout_ms", timeoutDuration.Milliseconds(),
		"sleep_between_batches_ms", sleepBetweenBatches.Milliseconds(),
		"request_count", len(req),
	).Info("starting parallel meter usage processing")

	// Create result map with mutex for safe concurrent access
	results := make(map[string]*events.AggregationResult)
	var resultsMu sync.Mutex

	// Track which meters succeeded and which failed
	successCount := 0
	failureCount := 0
	var countMu sync.Mutex

	// Process requests in batches with sleep between batches to reduce ClickHouse load
	for batchStart := 0; batchStart < len(req); batchStart += batchSize {
		batchEnd := batchStart + batchSize
		if batchEnd > len(req) {
			batchEnd = len(req)
		}
		batch := req[batchStart:batchEnd]

		s.logger.With(
			"batch_start", batchStart,
			"batch_end", batchEnd,
			"batch_size", len(batch),
		).Debug("processing meter batch")

		// Create a pool with maximum concurrency and error handling for this batch
		p := pool.New().
			WithContext(ctx).
			WithMaxGoroutines(maxWorkers)

		// Process each meter request in this batch in parallel
		for i, r := range batch {
			r := r // Capture for goroutine
			meterIdx := batchStart + i
			meterID := r.MeterID

			p.Go(func(ctx context.Context) error {
				// For Sentry, follow concurrency best practices
				// 1. Clone the hub for this goroutine
				// 2. Create a transaction specifically for this meter

				// Create a new transaction for this specific meter
				var meterSpanFinisher *tracing.SpanFinisher

				// Create a description for this operation that includes meter details
				operationName := "BulkGetUsageByMeter"
				params := map[string]interface{}{
					"meter_id":    meterID,
					"meter_index": meterIdx,
				}

				// Start a repository span for this meter operation
				span, spanCtx := sentrySvc.StartRepositorySpan(ctx, "clickhouse", "GetUsageByMeter", operationName, params)
				if span != nil {
					ctx = spanCtx
					meterSpanFinisher = &tracing.SpanFinisher{Span: span}
					defer meterSpanFinisher.Finish()
				}

				// Check if context is already canceled before making the request
				if ctx.Err() != nil {
					return ctx.Err()
				}

				// Record the start time for this meter
				processingStart := clock.Mono()

				// Create a timeout context for this specific request
				reqCtx, reqCancel := context.WithTimeout(ctx, timeoutDuration)
				defer reqCancel()

				s.logger.With(
					"meter_id", meterID,
					"price_id", r.PriceID,
					"meter_index", meterIdx,
				).Debug("starting meter usage request")

				result, err := s.GetUsageByMeter(reqCtx, r)

				// Record processing time
				processingDuration := time.Since(processingStart)

				if err != nil {
					// Track failure count
					countMu.Lock()
					failureCount++
					countMu.Unlock()

					s.logger.Info(ctx, "failed to get meter usage",
						"meter_id", meterID,
						"price_id", r.PriceID,
						"meter_index", meterIdx,
						"error", err,
						"processing_time_ms", processingDuration.Milliseconds(),
					)

					// Record the exception (SigNoz Exceptions tab) if observability is enabled
					if sentrySvc != nil && sentrySvc.IsEnabled() {
						sentrySvc.CaptureException(ctx, err)

						// Add breadcrumb about the failure
						sentrySvc.AddBreadcrumb(ctx, "meter_error", fmt.Sprintf("Failed to get usage for meter %s", meterID), map[string]interface{}{
							"meter_id": meterID,
							"price_id": r.PriceID,
							"error":    err.Error(),
						})
					}

					return err
				}

				// Safely store result in map
				resultsMu.Lock()
				results[r.PriceID] = result
				resultsMu.Unlock()

				countMu.Lock()
				successCount++
				countMu.Unlock()

				s.logger.With(
					"meter_id", meterID,
					"price_id", result.PriceID,
					"meter_index", meterIdx,
					"processing_time_ms", processingDuration.Milliseconds(),
				).Debug("completed meter usage request")

				return nil
			})
		}

		// Wait for this batch to complete
		err := p.Wait()
		if err != nil {
			s.logger.Info(ctx, "batch processing failed",
				"batch_start", batchStart,
				"batch_end", batchEnd,
				"error", err,
			)
			// Continue to process remaining batches even if one fails
		}

		// Add sleep between batches to reduce ClickHouse CPU load (except after last batch)
		if batchEnd < len(req) {
			s.logger.With(
				"sleep_ms", sleepBetweenBatches.Milliseconds(),
			).Debug("sleeping between batches")
			time.Sleep(sleepBetweenBatches)
		}
	}

	// Log statistics about the operation
	s.logger.With(
		"success_count", successCount,
		"failure_count", failureCount,
		"total_meters", len(req),
	).Debug("completed parallel meter usage processing")

	// If any meters failed, return error
	if failureCount > 0 {
		return results, fmt.Errorf("one or more meter usage requests failed: %d out of %d meters failed", failureCount, len(req))
	}

	return results, nil
}

// BulkGetUsageByMeterSync fetches usage for each meter in order, one at a time.
// On any error (including context cancellation or per-meter timeout), it returns (nil, err) with no partial results.
func (s *eventService) BulkGetUsageByMeterSync(ctx context.Context, req []*dto.GetUsageByMeterRequest) (map[string]*events.AggregationResult, error) {
	if len(req) == 0 {
		return make(map[string]*events.AggregationResult), nil
	}

	sentrySvc := s.tracingSvc
	timeoutDuration := 10 * time.Second

	s.logger.With(
		"per_meter_timeout_ms", timeoutDuration.Milliseconds(),
		"request_count", len(req),
	).Info("starting sequential meter usage processing")

	results := make(map[string]*events.AggregationResult, len(req))

	for i, r := range req {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		meterID := r.MeterID
		params := map[string]interface{}{
			"meter_id":    meterID,
			"meter_index": i,
		}

		span, spanCtx := sentrySvc.StartRepositorySpan(ctx, "clickhouse", "GetUsageByMeter", "BulkGetUsageByMeterSync", params)
		callCtx := ctx
		var spanFinisher *tracing.SpanFinisher
		if span != nil {
			callCtx = spanCtx
			spanFinisher = &tracing.SpanFinisher{Span: span}
		}

		processingStart := clock.Mono()
		reqCtx, reqCancel := context.WithTimeout(callCtx, timeoutDuration)
		result, err := s.GetUsageByMeter(reqCtx, r)
		reqCancel()
		processingDuration := time.Since(processingStart)

		if spanFinisher != nil {
			spanFinisher.Finish()
		}

		if err != nil {
			s.logger.Info(ctx, "failed to get meter usage",
				"meter_id", meterID,
				"price_id", r.PriceID,
				"meter_index", i,
				"error", err,
				"processing_time_ms", processingDuration.Milliseconds(),
			)

			if sentrySvc != nil && sentrySvc.IsEnabled() {
				sentrySvc.CaptureException(ctx, err)
				sentrySvc.AddBreadcrumb(ctx, "meter_error", fmt.Sprintf("Failed to get usage for meter %s", meterID), map[string]interface{}{
					"meter_id": meterID,
					"price_id": r.PriceID,
					"error":    err.Error(),
				})
			}

			return nil, fmt.Errorf("get usage by meter index %d price_id %s meter_id %s: %w", i, r.PriceID, r.MeterID, err)
		}

		results[r.PriceID] = result

		s.logger.With(
			"meter_id", meterID,
			"price_id", result.PriceID,
			"meter_index", i,
			"processing_time_ms", processingDuration.Milliseconds(),
		).Debug("completed meter usage request")
	}

	s.logger.With(
		"total_meters", len(req),
	).Debug("completed sequential meter usage processing")

	return results, nil
}

func (s *eventService) combineResults(historicUsage, currentUsage *events.AggregationResult, m *meter.Meter) *events.AggregationResult {
	var totalValue decimal.Decimal

	if historicUsage != nil {
		totalValue = totalValue.Add(historicUsage.Value)
	}

	if currentUsage != nil {
		totalValue = totalValue.Add(currentUsage.Value)
	}

	return &events.AggregationResult{
		Value:     totalValue,
		Results:   currentUsage.Results,
		EventName: m.EventName,
		Type:      m.Aggregation.Type,
		PriceID:   currentUsage.PriceID,
		MeterID:   currentUsage.MeterID,
	}
}

func (s *eventService) GetEvents(ctx context.Context, req *dto.GetEventsRequest) (*dto.GetEventsResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	// Set up pagination params
	var useOffsetPagination bool

	if req.IterFirstKey != "" || req.IterLastKey != "" {
		useOffsetPagination = false
	} else {
		useOffsetPagination = true
	}

	// Initialize pageSize from request
	pageSize := req.PageSize
	if pageSize <= 0 {
		pageSize = 50
	}

	offset := req.Offset
	if offset < 0 {
		offset = 0
	}

	iterFirst, err := parseEventIteratorToStruct(req.IterFirstKey)
	if err != nil {
		return nil, err
	}

	iterLast, err := parseEventIteratorToStruct(req.IterLastKey)
	if err != nil {
		return nil, err
	}

	// Set up params for repository call
	params := &events.GetEventsParams{
		ExternalCustomerID:      req.ExternalCustomerID,
		EventName:               req.EventName,
		EventID:                 req.EventID,
		StartTime:               req.StartTime,
		EndTime:                 req.EndTime,
		PropertyFilters:         req.PropertyFilters,
		ExcludedPropertyFilters: req.ExcludedPropertyFilters,
		Source:                  req.Source,
		Sort:                    req.Sort,
		Order:                   req.Order,
		CountTotal:              true,
	}

	if !useOffsetPagination {
		params.IterFirst = iterFirst
		params.IterLast = iterLast
		params.PageSize = pageSize + 1 // +1 to check for more results
	} else {
		params.PageSize = pageSize
		params.Offset = offset
	}

	eventsList, totalCount, err := s.eventRepo.GetEvents(ctx, params)
	if err != nil {
		return nil, err
	}

	response := &dto.GetEventsResponse{
		Events: make([]dto.Event, 0, len(eventsList)),
	}
	response.TotalCount = totalCount

	// Handle cursor-based pagination results
	if !useOffsetPagination {
		hasMore := len(eventsList) > pageSize
		if hasMore {
			eventsList = eventsList[:pageSize]
		}
		response.HasMore = hasMore

		if len(eventsList) > 0 {
			firstEvent := eventsList[0]
			lastEvent := eventsList[len(eventsList)-1]
			response.IterFirstKey = createEventIteratorKey(firstEvent.Timestamp, firstEvent.ID)

			if hasMore {
				response.IterLastKey = createEventIteratorKey(lastEvent.Timestamp, lastEvent.ID)
			}
		}
	} else {
		if len(eventsList) > 0 {
			response.IterFirstKey = createEventIteratorKey(eventsList[0].Timestamp, eventsList[0].ID)
			response.IterLastKey = createEventIteratorKey(eventsList[len(eventsList)-1].Timestamp, eventsList[len(eventsList)-1].ID)
		}

		if totalCount > uint64(pageSize) && uint64(offset+pageSize) < totalCount {
			response.HasMore = true
		}

		response.Offset = offset + pageSize
	}

	// Add events to response
	for _, event := range eventsList {
		response.Events = append(response.Events, dto.Event{
			ID:                 event.ID,
			ExternalCustomerID: event.ExternalCustomerID,
			CustomerID:         event.CustomerID,
			EventName:          event.EventName,
			Timestamp:          event.Timestamp,
			Properties:         event.Properties,
			Source:             event.Source,
			EnvironmentID:      event.EnvironmentID,
		})
	}

	return response, nil
}

func parseEventIteratorToStruct(key string) (*events.EventIterator, error) {
	if key == "" {
		return nil, nil
	}

	parts := strings.Split(key, "::")
	if len(parts) != 2 {
		return nil, ierr.NewError("invalid cursor key format").
			WithHint("Invalid cursor key format").
			Mark(ierr.ErrValidation)
	}

	timestampNanoseconds, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Invalid timestamp while parsing cursor").
			Mark(ierr.ErrValidation)
	}

	timestamp := time.Unix(0, timestampNanoseconds)

	return &events.EventIterator{
		Timestamp: timestamp,
		ID:        parts[1],
	}, nil
}

func createEventIteratorKey(timestamp time.Time, id string) string {
	return fmt.Sprintf("%d::%s", timestamp.UnixNano(), id)
}

func (s *eventService) GetMonitoringData(ctx context.Context, req *dto.GetMonitoringDataRequest) (*dto.GetMonitoringDataResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	// Create Kafka monitoring service
	kafkaMonitoring := kafka.NewMonitoringService(s.config, s.logger)

	// Get total event count with optional windowed time-series data
	eventCountResult, err := s.eventRepo.GetTotalEventCount(ctx, req.StartTime, req.EndTime, req.WindowSize)
	if err != nil {
		s.logger.Info(ctx, "failed to get total event count",
			"error", err,
			"start_time", req.StartTime,
			"end_time", req.EndTime,
			"window_size", req.WindowSize)
		// Continue with zero count on error
		eventCountResult = &events.EventCountResult{TotalCount: 0, Points: []events.EventCountPoint{}}
	}

	// Get tenant and environment from context
	// Note: Consumer groups might be tenant/environment specific in production
	// For now, using global consumer groups from config
	tenantID := types.GetTenantID(ctx)
	envID := types.GetEnvironmentID(ctx)

	s.logger.Info(ctx, "fetching monitoring data",
		"tenant_id", tenantID,
		"environment_id", envID,
		"event_consumption_group", s.config.EventProcessing.ConsumerGroup)

	eventConsumptionTopic, eventConsumptionConsumerGroup := s.getKafkaConsumerConfig(ctx)

	eventConsumptionLag, err := kafkaMonitoring.GetConsumerLag(ctx,
		eventConsumptionTopic,
		eventConsumptionConsumerGroup)
	if err != nil {
		s.logger.Info(ctx, "failed to get event consumption consumer lag",
			"error", err,
			"topic", eventConsumptionTopic,
			"consumer_group", eventConsumptionConsumerGroup)
		eventConsumptionLag = &kafka.ConsumerLag{TotalLag: 0}
	}

	var dtoPoints []dto.EventCountPoint
	for _, point := range eventCountResult.Points {
		dtoPoints = append(dtoPoints, dto.EventCountPoint{
			Timestamp:  point.Timestamp,
			EventCount: point.EventCount,
		})
	}

	response := &dto.GetMonitoringDataResponse{
		TotalCount:     eventCountResult.TotalCount,
		ConsumptionLag: eventConsumptionLag.TotalLag,
		Points:         dtoPoints,
	}

	return response, nil
}

// getKafkaConsumerConfig returns the event consumption Kafka topic + consumer
// group for the tenant, honoring the lazy-tenant routing overrides.
func (s *eventService) getKafkaConsumerConfig(ctx context.Context) (topic, consumerGroup string) {
	tenantID := types.GetTenantID(ctx)

	for _, lazyTenantID := range s.config.Kafka.RouteTenantsOnLazyMode {
		if lazyTenantID == tenantID {
			return s.config.EventProcessingLazy.Topic, s.config.EventProcessingLazy.ConsumerGroup
		}
	}
	return s.config.EventProcessing.Topic, s.config.EventProcessing.ConsumerGroup
}
