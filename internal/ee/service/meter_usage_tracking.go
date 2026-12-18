package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand" // nosemgrep: go.lang.security.audit.crypto.math_random.math-random-used -- dedup salt, not security-sensitive
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/ThreeDotsLabs/watermill/message/router/middleware"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/usagerollup"
	"github.com/flexprice/flexprice/internal/ee/analytics"
	"github.com/flexprice/flexprice/internal/expression"
	"github.com/flexprice/flexprice/internal/metrics"
	"github.com/flexprice/flexprice/internal/pubsub"
	"github.com/flexprice/flexprice/internal/pubsub/kafka"
	pubsubRouter "github.com/flexprice/flexprice/internal/pubsub/router"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
)

// Default dedup lock TTL.
const eventDeduplicationLockTTL = config.DefaultRedisDeduplicationTTL

// Bounds marker writes; unmarked events reprocess.
const markEventsProcessedTimeout = 10 * time.Second

// MeterUsageTrackingService handles meter-level usage tracking.
// Unlike FeatureUsageTrackingService, this skips subscription/feature/price resolution.
// It matches events to meters, extracts quantity, and writes to the meter_usage table.
type MeterUsageTrackingService interface {
	// PublishEvent publishes an event for meter usage tracking
	PublishEvent(ctx context.Context, event *events.Event) error

	// RegisterHandler registers the consumer handler with the router
	RegisterHandler(router *pubsubRouter.Router, cfg *config.Configuration)

	// RegisterHandlerLazy registers a dedicated consumer for the events_lazy
	// topic (lazy-mode tenants — see kafka.RouteTenantsOnLazyMode).
	RegisterHandlerLazy(router *pubsubRouter.Router, cfg *config.Configuration)

	// RegisterBulkHandler registers a batch-mode consumer that reads
	// RawEventBatch messages published by the bulk-ingest API path and
	// bulk-inserts meter_usage records for every event in one call.
	RegisterBulkHandler(router *pubsubRouter.Router, cfg *config.Configuration)
}

type meterUsageTrackingService struct {
	ServiceParams
	pubSub              pubsub.PubSub
	lazyPubSub          pubsub.PubSub
	bulkPubSub          pubsub.PubSub
	meterUsageRepo      events.MeterUsageRepository
	expressionEvaluator expression.Evaluator
	analyticsPublisher  analytics.MeterUsageSinkPublisher
	deletionWindow      EventDeletionWindowService
}

// NewMeterUsageTrackingService creates a new meter usage tracking service
func NewMeterUsageTrackingService(
	params ServiceParams,
	meterUsageRepo events.MeterUsageRepository,
	analyticsPublisher analytics.MeterUsageSinkPublisher,
	deletionWindow EventDeletionWindowService,
) MeterUsageTrackingService {
	svc := &meterUsageTrackingService{
		ServiceParams:       params,
		meterUsageRepo:      meterUsageRepo,
		expressionEvaluator: expression.NewCELEvaluator(),
		analyticsPublisher:  analyticsPublisher,
		deletionWindow:      deletionWindow,
	}

	ps, err := kafka.NewPubSubFromConfig(
		params.Config,
		params.Logger,
		params.Config.MeterUsageTracking.ConsumerGroup,
	)
	if err != nil {
		params.Logger.Fatal(context.Background(), "failed to create pubsub for meter usage tracking", "error", err)
		return nil
	}
	svc.pubSub = ps

	lazyPS, err := kafka.NewPubSubFromConfig(
		params.Config,
		params.Logger,
		params.Config.MeterUsageTrackingLazy.ConsumerGroup,
	)
	if err != nil {
		params.Logger.Fatal(context.Background(), "failed to create lazy pubsub for meter usage tracking", "error", err)
		return nil
	}
	svc.lazyPubSub = lazyPS

	bulkPS, err := kafka.NewPubSubFromConfig(
		params.Config,
		params.Logger,
		params.Config.BulkMeterUsageTracking.ConsumerGroup,
	)
	if err != nil {
		params.Logger.Fatal(context.Background(), "failed to create bulk pubsub for meter usage tracking", "error", err)
		return nil
	}
	svc.bulkPubSub = bulkPS

	return svc
}

// PublishEvent publishes an event to the meter usage tracking topic
func (s *meterUsageTrackingService) PublishEvent(ctx context.Context, event *events.Event) error {
	payload, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("failed to marshal event for meter usage tracking: %w", err)
	}

	// Deterministic partition key: tenant + customer
	partitionKey := event.TenantID
	if event.ExternalCustomerID != "" {
		partitionKey = fmt.Sprintf("%s:%s", event.TenantID, event.ExternalCustomerID)
	}

	uniqueID := fmt.Sprintf("%s-%d-%d", event.ID, clock.Now().UnixNano(), rand.Int63()) // #nosec G404 -- dedup salt, not security-sensitive
	msg := message.NewMessage(uniqueID, payload)
	msg.Metadata.Set("tenant_id", event.TenantID)
	msg.Metadata.Set("environment_id", event.EnvironmentID)
	msg.Metadata.Set("partition_key", partitionKey)

	topic := s.Config.MeterUsageTracking.Topic
	if err := s.pubSub.Publish(ctx, topic, msg); err != nil {
		return fmt.Errorf("failed to publish event for meter usage tracking: %w", err)
	}

	return nil
}

// RegisterHandler registers the consumer with throttle middleware
func (s *meterUsageTrackingService) RegisterHandler(router *pubsubRouter.Router, cfg *config.Configuration) {
	if !cfg.MeterUsageTracking.Enabled {
		s.Logger.Info(context.Background(), "meter usage tracking handler disabled by configuration")
		return
	}

	throttle := middleware.NewThrottle(cfg.MeterUsageTracking.RateLimit, time.Second)

	router.AddNoPublishHandler(
		"meter_usage_tracking_handler",
		cfg.MeterUsageTracking.Topic,
		cfg.MeterUsageTracking.TopicDLQ,
		s.pubSub,
		s.processMessage,
		throttle.Middleware,
	)

	s.Logger.Info(context.Background(), "registered meter usage tracking handler",
		"topic", cfg.MeterUsageTracking.Topic,
		"rate_limit", cfg.MeterUsageTracking.RateLimit,
	)
}

// RegisterHandlerLazy registers a separate consumer for the events_lazy topic.
// Same processMessage logic as RegisterHandler; the split lets lazy-mode tenant
// traffic flow through its own topic + consumer group so it can't starve or
// be starved by the normal stream. Mirrors the pattern in
// FeatureUsageTrackingService and CostSheetUsageTrackingService.
func (s *meterUsageTrackingService) RegisterHandlerLazy(router *pubsubRouter.Router, cfg *config.Configuration) {
	if !cfg.MeterUsageTrackingLazy.Enabled {
		s.Logger.Info(context.Background(), "meter usage tracking lazy handler disabled by configuration")
		return
	}

	throttle := middleware.NewThrottle(cfg.MeterUsageTrackingLazy.RateLimit, time.Second)

	router.AddNoPublishHandler(
		"meter_usage_tracking_lazy_handler",
		cfg.MeterUsageTrackingLazy.Topic,
		cfg.MeterUsageTrackingLazy.TopicDLQ,
		s.lazyPubSub,
		s.processMessage,
		throttle.Middleware,
	)

	s.Logger.Info(context.Background(), "registered meter usage tracking lazy handler",
		"topic", cfg.MeterUsageTrackingLazy.Topic,
		"rate_limit", cfg.MeterUsageTrackingLazy.RateLimit,
	)
}

// RegisterBulkHandler subscribes the bulk consumer group to the bulk-events
// topic. One Kafka message = one RawEventBatch = one bulk-insert into
// meter_usage. Runs alongside RegisterHandler(Lazy); the two groups process
// disjoint topics so bulk traffic can't starve the single-event stream.
func (s *meterUsageTrackingService) RegisterBulkHandler(router *pubsubRouter.Router, cfg *config.Configuration) {
	if !cfg.BulkMeterUsageTracking.Enabled {
		s.Logger.Info(context.Background(), "bulk meter usage tracking handler disabled by configuration")
		return
	}

	throttle := middleware.NewThrottle(cfg.BulkMeterUsageTracking.RateLimit, time.Second)

	dlq := cfg.BulkMeterUsageTracking.TopicDLQ
	if dlq == "" {
		dlq = cfg.Kafka.TopicDLQ
	}

	router.AddNoPublishHandler(
		"bulk_meter_usage_tracking_handler",
		cfg.BulkMeterUsageTracking.Topic,
		dlq,
		s.bulkPubSub,
		s.processBulkMessage,
		throttle.Middleware,
	)

	s.Logger.Info(context.Background(), "registered bulk meter usage tracking handler",
		"topic", cfg.BulkMeterUsageTracking.Topic,
		"consumer_group", cfg.BulkMeterUsageTracking.ConsumerGroup,
		"rate_limit", cfg.BulkMeterUsageTracking.RateLimit,
	)
}

func stampIngestedAt(records []*events.MeterUsage) {
	now := clock.Now()
	for _, record := range records {
		record.IngestedAt = now
	}
}

// processBulkMessage unmarshals a RawEventBatch, matches every event to its
// meters, and issues a single BulkInsertMeterUsage. Malformed rows inside the
// batch are skipped so healthy siblings still land in ClickHouse.
func (s *meterUsageTrackingService) processBulkMessage(ctx context.Context, msg *message.Message) (err error) {
	var batch events.EventBatch
	if err := json.Unmarshal(msg.Payload, &batch); err != nil {
		s.Logger.Error(ctx, "failed to unmarshal bulk meter usage batch",
			"error", err,
			"message_uuid", msg.UUID,
		)
		return fmt.Errorf("non-retriable unmarshal error: %w", err)
	}

	if len(batch.Events) == 0 {
		return nil
	}

	if scopeConflict(types.GetTenantID(ctx), batch.TenantID) ||
		scopeConflict(types.GetEnvironmentID(ctx), batch.EnvironmentID) {
		dropScopeMismatch(ctx, s.Logger, "meter_usage_bulk", "dropping bulk meter usage batch: message scope mismatch",
			len(batch.Events), batch.TenantID, batch.EnvironmentID,
			"message_uuid", msg.UUID,
			"batch_size", len(batch.Events),
		)
		return nil
	}

	tenantID := batch.TenantID
	if tenantID == "" {
		tenantID = types.GetTenantID(ctx)
	}
	environmentID := batch.EnvironmentID
	if environmentID == "" {
		environmentID = types.GetEnvironmentID(ctx)
	}
	if tenantID == "" || environmentID == "" {
		s.Logger.Info(ctx, "dropping bulk meter usage batch: scope missing",
			"message_uuid", msg.UUID,
		)
		return nil
	}
	ctx = context.WithValue(ctx, types.CtxTenantID, tenantID)
	ctx = context.WithValue(ctx, types.CtxEnvironmentID, environmentID)

	batchEvents, err := s.normalizeBulkEvents(ctx, batch.Events, tenantID, environmentID, msg.UUID)
	if err != nil {
		return err
	}

	dedupTTL := s.Config.BulkMeterUsageTracking.DeduplicationTTL()
	var dedupKeys []string
	if s.Config.BulkMeterUsageTracking.RedisDeduplicationEnabled && s.ServiceParams.Locker != nil {
		batchEvents, dedupKeys = s.skipProcessedBulkEvents(ctx, batchEvents)
	}

	records := make([]*events.MeterUsage, 0, len(batchEvents))
	eventsToInsert := make([]*events.Event, 0, len(batchEvents))
	metersByID := make(map[string]*meter.Meter)
	var rejected []rejectedEvent
	for _, evt := range batchEvents {
		meters, err := s.MeterRepo.GetMatchingMetersByEventName(ctx, evt.EventName)
		if err != nil {
			// Meter-lookup errors are retriable: return so the whole batch is
			// redelivered rather than silently dropping downstream billing rows.
			return fmt.Errorf("list meters for event %s: %w", evt.EventName, err)
		}
		if len(meters) == 0 {
			rejected = append(rejected, rejectedEvent{evt, types.RejectedEventReasonNoMeterForName})
			continue
		}

		eventProducedRecord := false
		for _, m := range meters {
			if !checkMeterFilters(evt, m.Filters) {
				continue
			}
			qty, err := s.extractQuantity(evt, m)
			if err != nil {
				s.Logger.Error(ctx, "failed to extract quantity, skipping meter",
					"event_id", evt.ID,
					"meter_id", m.ID,
					"error", err,
				)
				continue
			}
			if qty.IsNegative() && m.Aggregation.Type != types.AggregationSum {
				qty = decimal.Zero
			}
			record := &events.MeterUsage{
				Event:      *evt,
				MeterID:    m.ID,
				QtyTotal:   qty,
				UniqueHash: s.generateUniqueHash(evt, m),
			}
			records = append(records, record)
			metersByID[m.ID] = m
			eventProducedRecord = true
		}
		if eventProducedRecord {
			eventsToInsert = append(eventsToInsert, evt)
		} else {
			rejected = append(rejected, rejectedEvent{evt, types.RejectedEventReasonNoMatchingMeter})
		}
	}

	if len(records) == 0 {
		s.markEventsProcessed(ctx, dedupTTL, dedupKeys...)
		s.publishRejectedEventWebhooks(ctx, rejected)
		s.Logger.Debug(ctx, "bulk meter usage batch produced zero records, skipping",
			"batch_size", len(batch.Events),
			"message_uuid", msg.UUID,
		)
		return nil
	}

	stampIngestedAt(records)
	if err := s.meterUsageRepo.BulkInsertMeterUsage(ctx, records, s.Config.BulkMeterUsageTracking.InsertChunkSize); err != nil {
		s.Logger.Error(ctx, "bulk meter usage insert failed",
			"error", err,
			"record_count", len(records),
			"message_uuid", msg.UUID,
		)
		return fmt.Errorf("bulk insert meter usage: %w", err)
	}
	s.markEventsProcessed(ctx, dedupTTL, dedupKeys...)
	s.publishRejectedEventWebhooks(ctx, rejected)

	if s.analyticsPublisher != nil {
		s.analyticsPublisher.PublishMeterUsage(ctx, records)
	}

	s.recordUsageRollup(ctx, records, metersByID)

	s.Logger.Debug(ctx, "bulk meter usage batch inserted",
		"record_count", len(records),
		"batch_size", len(batch.Events),
		"message_uuid", msg.UUID,
	)

	if s.Config.BulkMeterUsageTracking.PostInsertSideEffectsEnabled {
		s.runBulkMeterUsagePostInsertSideEffects(ctx, eventsToInsert)
	}
	return nil
}

// processMessage unmarshals the Kafka message and delegates to processEvent
func (s *meterUsageTrackingService) processMessage(ctx context.Context, msg *message.Message) error {
	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)

	var event events.Event
	if err := json.Unmarshal(msg.Payload, &event); err != nil {
		s.Logger.Error(ctx, "failed to unmarshal event for meter usage tracking",
			"error", err,
			"message_uuid", msg.UUID,
		)
		return nil // non-retriable
	}

	if scopeConflict(event.TenantID, tenantID) || scopeConflict(event.EnvironmentID, environmentID) {
		dropScopeMismatch(ctx, s.Logger, "meter_usage", "dropping event: scope mismatch",
			1, event.TenantID, event.EnvironmentID,
			"event_id", event.ID,
			"message_uuid", msg.UUID,
		)
		return nil
	}

	if tenantID == "" && event.TenantID != "" {
		tenantID = event.TenantID
		ctx = context.WithValue(ctx, types.CtxTenantID, tenantID)
	}
	if environmentID == "" && event.EnvironmentID != "" {
		environmentID = event.EnvironmentID
		ctx = context.WithValue(ctx, types.CtxEnvironmentID, environmentID)
	}

	event.EventName = strings.TrimSpace(event.EventName)

	if tenantID == "" || environmentID == "" {
		s.Logger.Info(ctx, "tenant_id and environment_id are required for meter usage tracking",
			"event_id", event.ID,
			"tenant_id", tenantID,
			"environment_id", environmentID,
		)
		return nil // non-retriable
	}

	// if force reprocess is true, then we need to process the event even if it has already been processed
	if msg.Metadata.Get("force_reprocess") == "true" {
		event.ForceReprocess = true
	}

	if err := s.processEvent(ctx, &event); err != nil {
		s.Logger.Error(ctx, "failed to process event for meter usage tracking",
			"error", err,
			"event_id", event.ID,
		)
		return err // retriable
	}

	return nil
}

// processEvent matches an event to meters and writes meter_usage records.
// No subscription/feature/price resolution needed.
func (s *meterUsageTrackingService) processEvent(ctx context.Context, event *events.Event) (err error) {
	// Ahead of everything else: a suppressed event fires no rejected-event
	// webhook, publishes nothing to the analytics sink, runs no post-insert side
	// effects and sets no dedup marker.
	if s.deletionWindow != nil && s.deletionWindow.IsSuppressed(ctx, event.ExternalCustomerID, event.Timestamp) {
		s.Logger.Error(ctx, "holding event: a deletion is in progress for this customer and period",
			"error", types.ErrEventDeletionInProgress,
			"event_id", event.ID,
			"external_customer_id", event.ExternalCustomerID,
			"timestamp", event.Timestamp,
		)
		return types.ErrEventDeletionInProgress
	}

	// Step 0: Check if the event is already processed
	var dedupKeys []string
	dedupTTL := s.Config.MeterUsageTracking.DeduplicationTTL()
	if event.ID != "" &&
		!event.ForceReprocess &&
		s.Config.MeterUsageTracking.RedisDeduplicationEnabled &&
		s.ServiceParams.Locker != nil {
		cacheKey := cache.GenerateKey(ctx, cache.PrefixEvent, event.ID)
		if s.processedEventKeys(ctx, cacheKey)[cacheKey] {
			s.Logger.Info(ctx, "event already processed, skipping", "event_id", event.ID)
			return nil
		}
		dedupKeys = append(dedupKeys, cacheKey)
	}

	// Step 1: Lookup meters by event name (cache-first)
	meters, err := s.MeterRepo.GetMatchingMetersByEventName(ctx, event.EventName)
	if err != nil {
		return fmt.Errorf("failed to list meters for event %s: %w", event.EventName, err)
	}

	if len(meters) == 0 {
		s.Logger.Debug(ctx, "no meters found for event name, skipping",
			"event_id", event.ID,
			"event_name", event.EventName,
		)
		// fall through — the record loop is a no-op and the len(records)==0
		// check below fires the webhook (single call site).
	}

	// Step 2: Match meters by filters, dedup check, and build usage records
	records := make([]*events.MeterUsage, 0, len(meters))
	for _, m := range meters {
		if !checkMeterFilters(event, m.Filters) {
			continue
		}

		qty, err := s.extractQuantity(event, m)
		if err != nil {
			s.Logger.Error(ctx, "failed to extract quantity, skipping meter",
				"event_id", event.ID,
				"meter_id", m.ID,
				"error", err,
			)
			continue
		}

		if qty.IsNegative() && m.Aggregation.Type != types.AggregationSum {
			s.Logger.Info(ctx, "negative quantity, setting to zero",
				"event_id", event.ID,
				"meter_id", m.ID,
			)
			qty = decimal.Zero
		}

		uniqueHash := s.generateUniqueHash(event, m)

		records = append(records, &events.MeterUsage{
			Event:      *event,
			MeterID:    m.ID,
			QtyTotal:   qty,
			UniqueHash: uniqueHash,
		})
	}

	if len(records) == 0 {
		reason := types.RejectedEventReasonNoMatchingMeter
		if len(meters) == 0 {
			reason = types.RejectedEventReasonNoMeterForName
		}
		s.markEventsProcessed(ctx, dedupTTL, dedupKeys...)
		s.publishRejectedEventWebhook(ctx, event, reason)
		return nil
	}

	// Step 3: Bulk insert
	stampIngestedAt(records)
	if err := s.meterUsageRepo.BulkInsertMeterUsage(ctx, records, 0); err != nil {
		return fmt.Errorf("failed to bulk insert meter usage: %w", err)
	}
	s.markEventsProcessed(ctx, dedupTTL, dedupKeys...)

	if s.analyticsPublisher != nil {
		s.analyticsPublisher.PublishMeterUsage(ctx, records)
	}

	s.recordUsageRollup(ctx, records, lo.KeyBy(meters, func(m *meter.Meter) string { return m.ID }))

	s.Logger.Debug(ctx, "meter usage records inserted",
		"event_id", event.ID,
		"count", len(records),
	)

	// Step 4: Run post-insert side effects
	// This includes:
	// 1. Resolving the customer for the event
	// 2. Running the customer onboarding workflow
	// 3. Checking for spend breaches and logging alerts
	s.runMeterUsagePostInsertSideEffects(ctx, event, records)

	return nil
}

// recordUsageRollup adds inserted usage to the Redis hourly usage for enabled tenants. A redelivery the
// dedup lock misses counts twice until the checkpoint job passes that hour. Failures are logged and counted
// and never fail the message.
func (s *meterUsageTrackingService) recordUsageRollup(
	ctx context.Context,
	records []*events.MeterUsage,
	metersByID map[string]*meter.Meter,
) {
	if s.HourlyUsageRepo == nil || !s.Config.UsageRollup.IsEnabledForTenant(types.GetTenantID(ctx)) {
		return
	}
	cutoff := s.Config.UsageRollup.Cutoff(clock.Now())
	usage := make([]usagerollup.HourlyUsage, 0, len(records))
	tooOld := 0
	for _, r := range records {
		m, ok := metersByID[r.MeterID]
		// A windowed meter bills per window, which one value per hour cannot hold.
		if !ok || r.ExternalCustomerID == "" || m.HasBucketSize() || !usagerollup.SupportsAggregation(m.Aggregation.Type) {
			continue
		}
		if r.Timestamp.Before(cutoff) {
			tooOld++
			continue
		}
		quantity := r.QtyTotal
		if m.Aggregation.Type == types.AggregationCount {
			// One per event, matching ClickHouse's COUNT(DISTINCT id).
			quantity = decimal.NewFromInt(1)
		}
		usage = append(usage, usagerollup.HourlyUsage{
			ExternalCustomerID: r.ExternalCustomerID,
			Hour:               r.Timestamp.UTC().Truncate(time.Hour),
			MeterID:            r.MeterID,
			Aggregation:        m.Aggregation.Type,
			Quantity:           quantity,
		})
	}

	if tooOld > 0 {
		metrics.RecordCounter(ctx, metrics.UsageRollupRows, int64(tooOld), metrics.L(metrics.KeyOutcome, "too_old"))
	}
	rowCount := len(usage)
	if rowCount == 0 {
		return
	}
	if err := s.HourlyUsageRepo.Increment(ctx, usage); err != nil {
		s.Logger.Error(ctx, "failed to write usage rollup", "error", err, "row_count", rowCount)
		metrics.RecordCounter(ctx, metrics.UsageRollupRows, int64(rowCount), metrics.L(metrics.KeyOutcome, "error"))
		return
	}
	metrics.RecordCounter(ctx, metrics.UsageRollupRows, int64(rowCount), metrics.L(metrics.KeyOutcome, "written"))
}

type rejectedEvent struct {
	event  *events.Event
	reason types.RejectedEventReason
}

func (s *meterUsageTrackingService) publishRejectedEventWebhooks(ctx context.Context, rejected []rejectedEvent) {
	for _, r := range rejected {
		s.publishRejectedEventWebhook(ctx, r.event, r.reason)
	}
}

// Holds the batch during a deletion.
func (s *meterUsageTrackingService) normalizeBulkEvents(
	ctx context.Context,
	batchEvents []*events.Event,
	tenantID, environmentID, messageUUID string,
) ([]*events.Event, error) {
	normalized := make([]*events.Event, 0, len(batchEvents))
	for _, evt := range batchEvents {
		if evt == nil {
			continue
		}
		if scopeConflict(evt.TenantID, tenantID) || scopeConflict(evt.EnvironmentID, environmentID) {
			dropScopeMismatch(ctx, s.Logger, "meter_usage_bulk", "dropping bulk event: scope mismatch",
				1, evt.TenantID, evt.EnvironmentID,
				"event_id", evt.ID,
				"message_uuid", messageUUID,
			)
			continue
		}
		if evt.TenantID == "" {
			evt.TenantID = tenantID
		}
		if evt.EnvironmentID == "" {
			evt.EnvironmentID = environmentID
		}
		evt.EventName = strings.TrimSpace(evt.EventName)

		if s.deletionWindow != nil && s.deletionWindow.IsSuppressed(ctx, evt.ExternalCustomerID, evt.Timestamp) {
			s.Logger.Error(ctx, "holding bulk meter usage batch: a deletion is in progress for this customer and period",
				"error", types.ErrEventDeletionInProgress,
				"event_id", evt.ID,
				"external_customer_id", evt.ExternalCustomerID,
				"timestamp", evt.Timestamp,
				"message_uuid", messageUUID,
			)
			return nil, types.ErrEventDeletionInProgress
		}

		normalized = append(normalized, evt)
	}
	return normalized, nil
}

// One marker lookup per batch.
func (s *meterUsageTrackingService) skipProcessedBulkEvents(ctx context.Context, batchEvents []*events.Event) ([]*events.Event, []string) {
	keysByEvent := make(map[*events.Event]string, len(batchEvents))
	var dedupKeys []string
	for _, evt := range batchEvents {
		if evt.ID == "" || evt.ForceReprocess {
			continue
		}
		key := cache.GenerateKey(ctx, cache.PrefixEvent, evt.ID)
		keysByEvent[evt] = key
		dedupKeys = append(dedupKeys, key)
	}
	dedupKeys = lo.Uniq(dedupKeys)
	processed := s.processedEventKeys(ctx, dedupKeys...)

	kept := make([]*events.Event, 0, len(batchEvents))
	seen := make(map[string]struct{}, len(dedupKeys))
	for _, evt := range batchEvents {
		key, tracked := keysByEvent[evt]
		if !tracked {
			kept = append(kept, evt)
			continue
		}
		if _, repeat := seen[key]; repeat || processed[key] {
			s.Logger.Info(ctx, "event already processed, skipping in bulk batch", "event_id", evt.ID)
			continue
		}
		seen[key] = struct{}{}
		kept = append(kept, evt)
	}
	return kept, dedupKeys
}

// Missing or unreadable markers fail open.
func (s *meterUsageTrackingService) processedEventKeys(ctx context.Context, keys ...string) map[string]bool {
	checker, ok := s.ServiceParams.Locker.(cache.KeyMarker)
	if !ok || len(keys) == 0 {
		return nil
	}

	exists, err := checker.KeysExist(ctx, keys...)
	if err != nil {
		s.Logger.Error(ctx, "failed to check meter usage dedup markers", "error", err, "keys", len(keys))
		return nil
	}

	processed := make(map[string]bool, len(keys))
	for i, key := range keys {
		if exists[i] {
			processed[key] = true
		}
	}
	return processed
}

// markEventsProcessed sets dedup markers once the write has succeeded.
func (s *meterUsageTrackingService) markEventsProcessed(ctx context.Context, ttl time.Duration, keys ...string) {
	marker, ok := s.ServiceParams.Locker.(cache.KeyMarker)
	if !ok {
		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), markEventsProcessedTimeout)
	defer cancel()

	if err := marker.MarkKeys(ctx, ttl, keys...); err != nil {
		s.Logger.Error(ctx, "failed to set meter usage dedup markers, events reprocess on redelivery",
			"error", err,
			"unmarked", len(keys),
		)
	}
}

// publishRejectedEventWebhook fires the event.rejected webhook when an event
// produced no meter usage. Opt-in, best-effort (failures are logged, never
// returned), and throttled to once per window per (tenant, env, event_name).
func (s *meterUsageTrackingService) publishRejectedEventWebhook(ctx context.Context, event *events.Event, reason types.RejectedEventReason) {
	if !s.Config.MeterUsageTracking.RejectedEventWebhookEnabled || s.WebhookPublisher == nil {
		return
	}

	// Throttle via a name-keyed lock (distinct from the event-ID dedup lock). The
	// lock is never released — it expires by TTL, which is the window. No Locker =
	// fail open (publish every time).
	if window := s.Config.MeterUsageTracking.RejectedEventWebhookWindow; window > 0 && s.Locker != nil {
		throttleKey := cache.GenerateKey(ctx, cache.PrefixRejectedWebhook, event.EventName)
		lock, err := s.Locker.AcquireLock(ctx, throttleKey, window)
		if err != nil {
			s.Logger.Error(ctx, "failed to acquire throttle lock for rejected event webhook",
				"error", err, "event_name", event.EventName)
		} else if !lock.AcquiredSuccessfully() {
			return // already fired within the window
		}
	}

	internal := webhookDto.InternalRejectedEvent{
		Reason: reason,
		Event: webhookDto.RejectedEventData{
			ID:                 event.ID,
			EventName:          event.EventName,
			CustomerID:         event.CustomerID,
			ExternalCustomerID: event.ExternalCustomerID,
			Source:             event.Source,
			Properties:         event.Properties,
			Timestamp:          event.Timestamp,
		},
	}

	webhookPayload, err := json.Marshal(internal)
	if err != nil {
		s.Logger.Error(ctx, "failed to marshal rejected event webhook payload",
			"error", err, "event_id", event.ID)
		return
	}

	webhookEvent := &types.WebhookEvent{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SYSTEM_EVENT),
		EventName:     types.WebhookEventEventRejected,
		TenantID:      types.GetTenantID(ctx),
		EnvironmentID: types.GetEnvironmentID(ctx),
		UserID:        types.GetUserID(ctx),
		Timestamp:     clock.Now(),
		Payload:       json.RawMessage(webhookPayload),
		EntityType:    types.SystemEntityTypeEvent,
		EntityID:      event.ID,
	}

	if err := s.WebhookPublisher.PublishWebhook(ctx, webhookEvent); err != nil {
		s.Logger.Error(ctx, "failed to publish rejected event webhook",
			"error", err, "event_id", event.ID, "event_name", event.EventName)
	}
}

func checkMeterFilters(event *events.Event, filters []meter.Filter) bool {
	for _, filter := range filters {
		if filter.Exclude {
			if event.MatchesExclusion(filter.Key, filter.Values) {
				return false
			}
			continue
		}
		value, exists := event.Properties[filter.Key]
		if !exists || !lo.Contains(filter.Values, fmt.Sprint(value)) {
			return false
		}
	}
	return true
}

// generateUniqueHash returns a SHA-256 hex string used for deduplication.
// Two cases:
//  1. COUNT_UNIQUE: hash(eventName + fieldName + fieldValue) — two events with
//     the same field value produce the same hash and are deduplicated.
//  2. All other types: hash(eventName + eventID) — every distinct event is unique.
func (s *meterUsageTrackingService) generateUniqueHash(event *events.Event, m *meter.Meter) string {
	var hashStr string

	if m.Aggregation.Type == types.AggregationCountUnique {
		if fieldValue, ok := event.Properties[m.Aggregation.Field]; ok {
			hashStr = fmt.Sprintf("%s:%s:%v", event.EventName, m.Aggregation.Field, fieldValue)
		}
	}

	if hashStr == "" {
		return ""
	}

	hash := sha256.Sum256([]byte(hashStr))
	return hex.EncodeToString(hash[:])
}

// extractQuantity extracts the quantity from event properties based on the meter's aggregation config.
// Simplified version: no subscription or period needed.
func (s *meterUsageTrackingService) extractQuantity(event *events.Event, m *meter.Meter) (decimal.Decimal, error) {
	// CEL expression evaluation
	if m.Aggregation.Expression != "" {
		if m.Aggregation.Type == types.AggregationCountUnique {
			return decimal.Zero, fmt.Errorf("expression not supported with COUNT_UNIQUE")
		}

		qty, err := s.expressionEvaluator.EvaluateQuantity(m.Aggregation.Expression, event.Properties)
		if err != nil {
			return decimal.Zero, fmt.Errorf("CEL evaluation failed for event %s meter %s: %w", event.ID, m.ID, err)
		}
		if m.Aggregation.Multiplier != nil {
			qty = qty.Mul(*m.Aggregation.Multiplier)
		}
		return qty, nil
	}

	switch m.Aggregation.Type {
	case types.AggregationCount:
		return decimal.NewFromInt(1), nil

	case types.AggregationSum, types.AggregationAvg, types.AggregationLatest, types.AggregationMax:
		if m.Aggregation.Field == "" {
			return decimal.Zero, nil
		}
		val, ok := event.Properties[m.Aggregation.Field]
		if !ok {
			return decimal.Zero, nil
		}
		return s.convertToDecimal(val), nil

	case types.AggregationSumWithMultiplier:
		if m.Aggregation.Field == "" || m.Aggregation.Multiplier == nil {
			return decimal.Zero, nil
		}
		val, ok := event.Properties[m.Aggregation.Field]
		if !ok {
			return decimal.Zero, nil
		}
		return s.convertToDecimal(val).Mul(*m.Aggregation.Multiplier), nil

	case types.AggregationCountUnique:
		if m.Aggregation.Field == "" {
			return decimal.Zero, nil
		}
		if _, ok := event.Properties[m.Aggregation.Field]; !ok {
			return decimal.Zero, nil
		}
		return decimal.NewFromInt(1), nil

	case types.AggregationWeightedSum:
		if m.Aggregation.Field == "" {
			return decimal.Zero, nil
		}
		val, ok := event.Properties[m.Aggregation.Field]
		if !ok {
			return decimal.Zero, nil
		}
		return s.convertToDecimal(val), nil

	default:
		s.Logger.Info(context.Background(), "unsupported aggregation type for meter usage",
			"meter_id", m.ID,
			"aggregation_type", m.Aggregation.Type,
		)
		return decimal.Zero, nil
	}
}

// convertToDecimal converts a property value to decimal
func (s *meterUsageTrackingService) convertToDecimal(val interface{}) decimal.Decimal {
	switch v := val.(type) {
	case float64:
		return decimal.NewFromFloat(v)
	case float32:
		return decimal.NewFromFloat32(v)
	case int:
		return decimal.NewFromInt(int64(v))
	case int64:
		return decimal.NewFromInt(v)
	case int32:
		return decimal.NewFromInt(int64(v))
	case uint:
		d, err := decimal.NewFromString(fmt.Sprintf("%d", v))
		if err != nil {
			return decimal.Zero
		}
		return d
	case uint64:
		d, err := decimal.NewFromString(fmt.Sprintf("%d", v))
		if err != nil {
			return decimal.Zero
		}
		return d
	case string:
		d, err := decimal.NewFromString(v)
		if err != nil {
			return decimal.Zero
		}
		return d
	case json.Number:
		d, err := decimal.NewFromString(string(v))
		if err != nil {
			return decimal.Zero
		}
		return d
	default:
		return decimal.Zero
	}
}
