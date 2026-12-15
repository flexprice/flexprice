package service

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/price"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/kafka"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/publisher"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

type EventService interface {
	CreateEvent(ctx context.Context, createEventRequest *dto.IngestEventRequest) error
	BulkCreateEvents(ctx context.Context, createEventRequest *dto.BulkIngestEventRequest) error
	GetUsage(ctx context.Context, getUsageRequest *dto.GetUsageRequest) (*events.AggregationResult, error)
	GetUsageByMeter(ctx context.Context, getUsageByMeterRequest *dto.GetUsageByMeterRequest) (*events.AggregationResult, error)
	GetEvents(ctx context.Context, req *dto.GetEventsRequest) (*dto.GetEventsResponse, error)
	GetMonitoringData(ctx context.Context, req *dto.GetMonitoringDataRequest) (*dto.GetMonitoringDataResponse, error)
}

type eventService struct {
	eventRepo      events.Repository
	meterRepo      meter.Repository
	publisher      publisher.EventPublisher
	logger         *logger.Logger
	config         *config.Configuration
	deletionWindow EventDeletionWindowService
}

func NewEventService(
	eventRepo events.Repository,
	meterRepo meter.Repository,
	publisher publisher.EventPublisher,
	logger *logger.Logger,
	config *config.Configuration,
	deletionWindow EventDeletionWindowService,
) EventService {
	return &eventService{
		eventRepo:      eventRepo,
		meterRepo:      meterRepo,
		publisher:      publisher,
		logger:         logger,
		config:         config,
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

	usage, err := s.GetUsage(ctx, &getUsageRequest)
	if err != nil {
		return nil, err
	}

	if m.ResetUsage == types.ResetUsageNever {
		getHistoricUsageRequest := getUsageRequest
		getHistoricUsageRequest.StartTime = time.Time{}
		getHistoricUsageRequest.EndTime = req.StartTime
		getHistoricUsageRequest.WindowSize = ""

		historicUsage, err := s.GetUsage(ctx, &getHistoricUsageRequest)
		if err != nil {
			return nil, err
		}

		return s.combineResults(historicUsage, usage, m), nil
	}
	return usage, nil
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
