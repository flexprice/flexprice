package service

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Shopify/sarama"
	pkgerrors "github.com/pkg/errors"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/meter"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/suite"
)

type EventServiceSuite struct {
	suite.Suite
	ctx       context.Context
	service   EventService
	eventRepo *testutil.InMemoryEventStore
	publisher *testutil.InMemoryPublisherService
	logger    *logger.Logger
	config    *config.Configuration
}

func TestEventService(t *testing.T) {
	suite.Run(t, new(EventServiceSuite))
}

func (s *EventServiceSuite) SetupTest() {
	s.ctx = testutil.SetupContext()
	s.eventRepo = testutil.NewInMemoryEventStore()
	s.publisher = testutil.NewInMemoryEventPublisher(s.eventRepo).(*testutil.InMemoryPublisherService)
	s.logger = logger.NewNoopLogger()
	s.config = config.GetDefaultConfig()

	// Add Kafka config required by getKafkaConsumerConfig method
	s.config.Kafka.RouteTenantsOnLazyMode = []string{}
	s.config.EventProcessing = config.EventProcessingConfig{
		Topic:         "events",
		ConsumerGroup: "flexprice-consumer-test",
	}
	s.config.EventProcessingLazy = config.EventProcessingLazyConfig{
		Topic:         "events_lazy",
		ConsumerGroup: "v1_event_processing_lazy",
	}
	s.service = NewEventService(
		s.eventRepo,
		nil, // meter usage repo not needed for these tests
		nil, // meter repo not needed for these tests
		s.publisher,
		s.logger,
		s.config,
		nil, // tracing disabled in unit tests
		nil, // no deletion window: these tests run no deletion
	)
}

// deletionWindowFor mirrors the real window: one customer's deletion, tested
// against the real period check rather than a reimplementation of it.
type deletionWindowFor struct{ request *events.DeletionRequest }

func (w deletionWindowFor) IsSuppressed(_ context.Context, externalCustomerID string, ts time.Time) bool {
	if w.request.ExternalCustomerID != externalCustomerID {
		return false
	}
	return w.request.IncludesTimestamp(ts)
}

// deletingCustomerWindow is a deletion running over March for one customer.
func (s *EventServiceSuite) deletingCustomerWindow() deletionWindowFor {
	return deletionWindowFor{request: &events.DeletionRequest{
		ExternalCustomerID: "customer-deleting",
		PeriodStart:        time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC),
		PeriodEnd:          time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC),
	}}
}

func (s *EventServiceSuite) serviceWithDeletionWindow() EventService {
	return NewEventService(s.eventRepo, nil, nil, s.publisher, s.logger, s.config, nil, s.deletingCustomerWindow())
}

func (s *EventServiceSuite) ingest(eventID, externalCustomerID string, ts time.Time) error {
	return s.serviceWithDeletionWindow().CreateEvent(s.ctx, &dto.IngestEventRequest{
		EventID:            eventID,
		ExternalCustomerID: externalCustomerID,
		EventName:          "api_request",
		Timestamp:          ts,
	})
}

// Refused at ingestion so it never reaches Kafka, where a held message would
// block the partition for everyone sharing it.
func (s *EventServiceSuite) TestCreateEvent_RefusedForTheDeletingCustomerInPeriod() {
	err := s.ingest("evt_in_period", "customer-deleting", time.Date(2026, 3, 15, 12, 0, 0, 0, time.UTC))

	s.Error(err)
	s.False(s.publisher.HasEvent("evt_in_period"), "nothing may reach Kafka for that customer and period")
}

// The block is the deleted period only. The same customer keeps ingesting
// everything outside it.
func (s *EventServiceSuite) TestCreateEvent_AcceptedForTheDeletingCustomerOutsidePeriod() {
	s.NoError(s.ingest("evt_after", "customer-deleting", time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)))
	s.True(s.publisher.HasEvent("evt_after"), "period_end is exclusive, so this one is outside")

	s.NoError(s.ingest("evt_before", "customer-deleting", time.Date(2026, 2, 28, 23, 59, 59, 0, time.UTC)))
	s.True(s.publisher.HasEvent("evt_before"))
}

// The block is that one customer only. The rest of the tenant is untouched,
// in the deleted period and outside it alike.
func (s *EventServiceSuite) TestCreateEvent_AcceptedForAnotherCustomerOfTheSameTenant() {
	s.NoError(s.ingest("evt_other", "customer-other", time.Date(2026, 3, 15, 12, 0, 0, 0, time.UTC)))

	s.True(s.publisher.HasEvent("evt_other"), "another customer ingests normally mid-deletion")
}

func (s *EventServiceSuite) TearDownTest() {
	s.publisher.Clear()
}

func (s *EventServiceSuite) TestCreateEvent() {
	testCases := []struct {
		name          string
		input         *dto.IngestEventRequest
		expectedError bool
		publishErr    error
		checkErr      func(error) bool
		verify        func(input *dto.IngestEventRequest)
	}{
		{
			name: "successful_event_creation",
			input: &dto.IngestEventRequest{
				EventID:            "test-1",
				ExternalCustomerID: "customer-1",
				EventName:          "api_request",
				Timestamp:          time.Now(),
				Properties: map[string]interface{}{
					"duration_ms": 150,
				},
			},
			expectedError: false,
			verify: func(input *dto.IngestEventRequest) {
				// First verify event was published (this should happen immediately)
				s.True(s.publisher.HasEvent("test-1"), "Event should be published")

				// Give some time for the consumer to process the event
				time.Sleep(500 * time.Millisecond)

				// Then verify it was stored by the consumer
				res := s.eventRepo.HasEvent("test-1")
				if !res {
					return
				}

				// Wait for the event to be stored
				// Verify event details through GetEvents
				params := &events.GetEventsParams{
					ExternalCustomerID: input.ExternalCustomerID,
					EventName:          input.EventName,
					StartTime:          input.Timestamp.Add(-time.Hour), // Buffer to ensure we catch the event
					EndTime:            input.Timestamp.Add(time.Hour),
					PageSize:           10,
				}
				storedEvents, _, err := s.eventRepo.GetEvents(s.ctx, params)
				s.NoError(err)
				s.Len(storedEvents, 1)

				event := storedEvents[0]
				s.Equal(input.EventName, event.EventName)
				s.Equal(input.ExternalCustomerID, event.ExternalCustomerID)
			},
		},
		{
			name: "missing_required_fields",
			input: &dto.IngestEventRequest{
				EventID: "test-2",
			},
			expectedError: true,
			verify: func(input *dto.IngestEventRequest) {
				s.False(s.publisher.HasEvent("test-2"), "Event should not be published")
				time.Sleep(100 * time.Millisecond) // Wait for potential consumer processing
				s.False(s.eventRepo.HasEvent("test-2"), "Event should not be stored")
			},
		},
		{
			name:          "publish_failure_is_service_unavailable",
			input:         publishFailureRequest("test-fail"),
			expectedError: true,
			publishErr:    errors.New("not the leader"),
			checkErr:      ierr.IsServiceUnavailable,
			verify:        func(*dto.IngestEventRequest) {},
		},
		{
			name:          "oversized_message_is_validation_error",
			input:         publishFailureRequest("test-big"),
			expectedError: true,
			publishErr:    pkgerrors.Wrap(sarama.ErrMessageSizeTooLarge, "cannot produce message"),
			checkErr:      ierr.IsValidation,
			verify:        func(*dto.IngestEventRequest) {},
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			svc := s.service
			if tc.publishErr != nil {
				svc = NewEventService(s.eventRepo, nil, nil, failingPublisher{tc.publishErr}, s.logger, s.config, nil, nil)
			}
			err := svc.CreateEvent(s.ctx, tc.input)

			if tc.expectedError {
				s.Error(err)
			} else {
				s.NoError(err)
			}
			if tc.checkErr != nil {
				s.True(tc.checkErr(err), "unexpected error class: %v", err)
			}

			tc.verify(tc.input)
		})
	}
}

func (s *EventServiceSuite) TestGetUsage() {
	// Use a fixed base time anchored at minute :30 to ensure events at -1h fall in a
	// different UTC hourly bucket than events at -30m and -15m. This prevents flaky
	// behavior in the windowed_max_storage test case.
	now := time.Now().UTC()
	baseTime := time.Date(now.Year(), now.Month(), now.Day(), now.Hour(), 30, 0, 0, time.UTC)

	// Setup test data with properties for filtering
	testingEvents := []*dto.IngestEventRequest{
		{
			EventID:            "evt-1",
			ExternalCustomerID: "cust-1",
			EventName:          "api_request",
			Timestamp:          baseTime.Add(-1 * time.Hour), // Previous hour bucket (e.g., hour H-1, minute :30)
			Properties: map[string]interface{}{
				"duration_ms": float64(100),
				"status":      "success",
				"region":      "us-east-1",
				"storage_gb":  float64(10), // Added for MAX tests
			},
		},
		{
			EventID:            "evt-2",
			ExternalCustomerID: "cust-1",
			EventName:          "api_request",
			Timestamp:          baseTime.Add(-30 * time.Minute), // Current hour bucket (e.g., hour H, minute :00)
			Properties: map[string]interface{}{
				"duration_ms": float64(150),
				"status":      "error",
				"region":      "us-east-1",
				"storage_gb":  float64(5), // Added for MAX tests
			},
		},
		{
			EventID:            "evt-3",
			ExternalCustomerID: "cust-1",
			EventName:          "api_request",
			Timestamp:          baseTime.Add(-15 * time.Minute), // Current hour bucket (e.g., hour H, minute :15)
			Properties: map[string]interface{}{
				"duration_ms": float64(200),
				"status":      "success",
				"region":      "us-west-2",
				"storage_gb":  float64(15), // Added for MAX tests
			},
		},
	}

	// Insert test events directly into store
	for _, evt := range testingEvents {
		event := events.NewEvent(
			evt.EventName,
			types.GetTenantID(s.ctx),
			evt.ExternalCustomerID,
			evt.Properties,
			evt.Timestamp,
			evt.EventID,
			evt.CustomerID,
			evt.Source,
			types.GetEnvironmentID(s.ctx),
		)
		err := s.eventRepo.InsertEvent(s.ctx, event)
		s.NoError(err)
	}

	testCases := []struct {
		name          string
		request       *dto.GetUsageRequest
		expectedValue decimal.Decimal
		expectedError bool
	}{
		{
			name: "count_all_events",
			request: &dto.GetUsageRequest{
				ExternalCustomerID: "cust-1",
				EventName:          "api_request",
				AggregationType:    types.AggregationCount,
				StartTime:          baseTime.Add(-2 * time.Hour),
				EndTime:            baseTime,
			},
			expectedValue: decimal.NewFromFloat(3),
			expectedError: false,
		},
		{
			name: "sum_duration_with_status_filter",
			request: &dto.GetUsageRequest{
				ExternalCustomerID: "cust-1",
				EventName:          "api_request",
				PropertyName:       "duration_ms",
				AggregationType:    types.AggregationSum,
				StartTime:          baseTime.Add(-2 * time.Hour),
				EndTime:            baseTime,
				Filters: map[string][]string{
					"status": {"success"},
				},
			},
			expectedValue: decimal.NewFromFloat(300.0), // 100 + 200 (only success events)
			expectedError: false,
		},
		{
			name: "sum_duration_with_multiple_status_values",
			request: &dto.GetUsageRequest{
				ExternalCustomerID: "cust-1",
				EventName:          "api_request",
				PropertyName:       "duration_ms",
				AggregationType:    types.AggregationSum,
				StartTime:          baseTime.Add(-2 * time.Hour),
				EndTime:            baseTime,
				Filters: map[string][]string{
					"status": {"success", "error"},
					"region": {"us-east-1"},
				},
			},
			expectedValue: decimal.NewFromFloat(250), // 100 + 150 (us-east-1 events only)
			expectedError: false,
		},
		{
			name: "count_with_region_filter",
			request: &dto.GetUsageRequest{
				ExternalCustomerID: "cust-1",
				EventName:          "api_request",
				AggregationType:    types.AggregationCount,
				StartTime:          baseTime.Add(-2 * time.Hour),
				EndTime:            baseTime,
				Filters: map[string][]string{
					"region": {"us-west-2"},
				},
			},
			expectedValue: decimal.NewFromFloat(1), // Only one event in us-west-2
			expectedError: false,
		},
		{
			name: "simple_max_storage",
			request: &dto.GetUsageRequest{
				ExternalCustomerID: "cust-1",
				EventName:          "api_request",
				PropertyName:       "storage_gb",
				AggregationType:    types.AggregationMax,
				StartTime:          baseTime.Add(-2 * time.Hour),
				EndTime:            baseTime,
			},
			expectedValue: decimal.NewFromFloat(15), // Maximum storage value across all events
			expectedError: false,
		},
		{
			name: "windowed_max_storage",
			request: &dto.GetUsageRequest{
				ExternalCustomerID: "cust-1",
				EventName:          "api_request",
				PropertyName:       "storage_gb",
				AggregationType:    types.AggregationMax,
				StartTime:          baseTime.Add(-2 * time.Hour),
				EndTime:            baseTime,
				BucketSize:         types.WindowSizeHour,
			},
			expectedValue: decimal.NewFromFloat(25), // Sum of per-bucket maxes (bucket A: max=10, bucket B: max=15)
			expectedError: false,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			result, err := s.service.GetUsage(s.ctx, tc.request)
			if tc.expectedError {
				s.Error(err)
			} else {
				s.NoError(err)
				s.Equal(tc.expectedValue.InexactFloat64(), result.Value.InexactFloat64())

				// For windowed MAX, verify we get per-bucket results
				if tc.request.AggregationType == types.AggregationMax && tc.request.BucketSize != "" {
					s.NotEmpty(result.Results, "Windowed MAX should return per-bucket results")

					// Verify each bucket has a timestamp and value
					for _, r := range result.Results {
						s.False(r.WindowSize.IsZero(), "Bucket timestamp should not be zero")
						s.NotNil(r.Value, "Bucket value should not be nil")
					}
				}
			}
		})
	}
}

func (s *EventServiceSuite) TestGetUsageByMeter() {
	// Setup test meter with required fields
	testMeter := &meter.Meter{
		ID:        "meter-1",
		Name:      "Test Meter", // Add a name
		EventName: "api_request",
		Aggregation: meter.Aggregation{
			Type:  types.AggregationSum,
			Field: "duration_ms",
		},
		Filters: []meter.Filter{
			{Key: "status", Values: []string{"error"}, Exclude: true},
			{
				Key:    "status",
				Values: []string{"success", "error"},
			},
			{
				Key:    "region",
				Values: []string{"us-east-1"},
			},
		},
		ResetUsage: types.ResetUsageBillingPeriod, // Ensure ResetUsage is valid
		BaseModel: types.BaseModel{
			TenantID: types.GetTenantID(s.ctx),
		},
	}

	// Add the test meter to the mocked meter repository
	mockedMeterRepo := testutil.NewInMemoryMeterStore()
	err := mockedMeterRepo.CreateMeter(s.ctx, testMeter)
	s.NoError(err)

	// Setup the event service with the mocked meter repository
	s.service = NewEventService(
		s.eventRepo,
		nil, // meter usage repo not needed for a meter without an expression
		mockedMeterRepo,
		s.publisher,
		s.logger,
		s.config,
		nil, // tracing disabled in unit tests
		nil, // no deletion window: these tests run no deletion
	)

	// Setup test events
	testingEvents := []*dto.IngestEventRequest{
		{
			EventID:            "evt-1",
			ExternalCustomerID: "cust-1",
			EventName:          "api_request",
			Timestamp:          time.Now().Add(-1 * time.Hour),
			Properties: map[string]interface{}{
				"duration_ms": float64(100),
				"status":      "success",
				"region":      "us-east-1",
			},
		},
		{
			EventID:            "evt-2",
			ExternalCustomerID: "cust-1",
			EventName:          "api_request",
			Timestamp:          time.Now().Add(-1 * time.Hour),
			Properties: map[string]interface{}{
				"duration_ms": float64(200),
				"status":      "error",
				"region":      "us-east-1",
			},
		},
		{
			EventID:            "evt-3",
			ExternalCustomerID: "cust-1",
			EventName:          "api_request",
			Timestamp:          time.Now().Add(-1 * time.Hour),
			Properties: map[string]interface{}{
				"duration_ms": float64(300),
				"status":      "success",
				"region":      "us-west-2", // Should be filtered out
			},
		},
	}

	// Insert test events
	for _, evt := range testingEvents {
		event := events.NewEvent(
			evt.EventName,
			types.GetTenantID(s.ctx),
			evt.ExternalCustomerID,
			evt.Properties,
			evt.Timestamp,
			evt.EventID,
			evt.CustomerID,
			evt.Source,
			types.GetEnvironmentID(s.ctx),
		)
		err := s.eventRepo.InsertEvent(s.ctx, event)
		s.NoError(err)
	}

	// Test usage calculation with filters
	result, err := s.service.GetUsageByMeter(s.ctx, &dto.GetUsageByMeterRequest{
		MeterID:            testMeter.ID,
		ExternalCustomerID: "cust-1",
		StartTime:          time.Now().Add(-2 * time.Hour),
		EndTime:            time.Now(),
		WindowSize:         types.WindowSizeHour,
		Filters: map[string][]string{
			"region": {"us-east-1"},
		},
	})

	s.NoError(err)
	s.NotNil(result)
	s.True(result.Value.Equal(decimal.NewFromInt(100)))
	s.Equal("api_request", result.EventName)
	s.Equal(types.AggregationSum, result.Type)
}

// Raw events know nothing of a meter's expressions, so its usage must come from meter_usage.
func (s *EventServiceSuite) TestGetUsageByMeter_Expression() {
	day := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
	peak := `event.hour >= 18`
	sumTokens := meter.Aggregation{Type: types.AggregationSum, Field: "tokens"}

	tests := []struct {
		name        string
		meter       meter.Meter
		windowSize  types.WindowSize
		filters     map[string][]string
		want        int64
		wantEvents  uint64
		wantBuckets []int64
	}{
		{
			name:       "filter expression",
			meter:      meter.Meter{Aggregation: sumTokens, FilterExpression: peak},
			want:       7,
			wantEvents: 2,
		},
		{
			name:       "aggregation expression",
			meter:      meter.Meter{Aggregation: meter.Aggregation{Type: types.AggregationSum, Expression: "tokens * 1"}},
			want:       7,
			wantEvents: 2,
		},
		{
			name: "maximum per hour has no total, as for raw events",
			meter: meter.Meter{
				Aggregation:      meter.Aggregation{Type: types.AggregationMax, Field: "tokens"},
				FilterExpression: peak,
			},
			windowSize:  types.WindowSizeHour,
			want:        0,
			wantEvents:  2,
			wantBuckets: []int64{3, 4},
		},
		{
			name: "bucketed maximum",
			meter: meter.Meter{
				Aggregation:      meter.Aggregation{Type: types.AggregationMax, Field: "tokens", BucketSize: types.WindowSizeDay},
				FilterExpression: peak,
			},
			want:        4,
			wantEvents:  2,
			wantBuckets: []int64{4},
		},
		{
			name:       "property filter in the request",
			meter:      meter.Meter{Aggregation: sumTokens, FilterExpression: peak},
			filters:    map[string][]string{"region": {"us"}},
			want:       3,
			wantEvents: 1,
		},
		{
			name: "property filter in the request that the meter has too",
			meter: meter.Meter{
				Aggregation:      sumTokens,
				Filters:          []meter.Filter{{Key: "region", Values: []string{"us"}}},
				FilterExpression: peak,
			},
			filters:    map[string][]string{"region": {"us"}},
			want:       3,
			wantEvents: 1,
		},
		{
			name:       "usage before the period of a meter that never resets",
			meter:      meter.Meter{Aggregation: sumTokens, FilterExpression: peak, ResetUsage: types.ResetUsageNever},
			want:       12,
			wantEvents: 3,
		},
		{
			name:  "no expression reads raw events",
			meter: meter.Meter{Aggregation: sumTokens},
			want:  107,
		},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.eventRepo.Clear()
			meterUsageRepo := testutil.NewInMemoryMeterUsageStore()
			m := tt.meter
			m.ID, m.EventName, m.BaseModel = "mtr_peak", "llm", types.GetDefaultBaseModel(s.ctx)
			ingest := func(id, customer, region string, at time.Time, tokens int64, counted bool) {
				event := events.NewEvent("llm", types.GetTenantID(s.ctx), customer,
					map[string]interface{}{"tokens": float64(tokens), "region": region}, at, id, "", "", types.GetEnvironmentID(s.ctx))
				s.Require().NoError(s.eventRepo.InsertEvent(s.ctx, event))
				if counted {
					s.Require().NoError(meterUsageRepo.BulkInsertMeterUsage(s.ctx, []*events.MeterUsage{
						{Event: *event, MeterID: m.ID, QtyTotal: decimal.NewFromInt(tokens)},
					}))
				}
			}
			ingest("off_peak_before", "cust-1", "us", day.Add(-15*time.Hour), 1000, false)
			ingest("before", "cust-1", "us", day.Add(-5*time.Hour), 5, true)
			ingest("off_peak", "cust-1", "us", day.Add(9*time.Hour), 100, false)
			ingest("peak_us", "cust-1", "us", day.Add(18*time.Hour), 3, true)
			ingest("peak_eu", "cust-1", "eu", day.Add(19*time.Hour), 4, true)
			ingest("other_customer", "cust-2", "us", day.Add(19*time.Hour), 50, true)

			service := NewEventService(s.eventRepo, meterUsageRepo, testutil.NewInMemoryMeterStore(), s.publisher, s.logger, s.config, nil, nil)
			usage, err := service.GetUsageByMeter(s.ctx, &dto.GetUsageByMeterRequest{
				MeterID:            m.ID,
				Meter:              &m,
				ExternalCustomerID: "cust-1",
				StartTime:          day,
				EndTime:            day.AddDate(0, 0, 1),
				WindowSize:         tt.windowSize,
				Filters:            tt.filters,
			})
			s.Require().NoError(err)
			s.Equal(decimal.NewFromInt(tt.want).String(), usage.Value.String())
			s.Equal(tt.wantEvents, usage.EventCount)

			var buckets []int64
			for _, bucket := range usage.Results {
				buckets = append(buckets, bucket.Value.IntPart())
			}
			s.Equal(tt.wantBuckets, buckets)
		})
	}

	_, err := NewEventService(s.eventRepo, testutil.NewInMemoryMeterUsageStore(), nil, s.publisher, s.logger, s.config, nil, nil).
		GetUsageByMeter(s.ctx, &dto.GetUsageByMeterRequest{
			MeterID:            "mtr_peak",
			Meter:              &meter.Meter{ID: "mtr_peak", EventName: "llm", Aggregation: sumTokens, FilterExpression: peak},
			CustomerID:         "cust_internal_1",
			ExternalCustomerID: "cust-2",
			StartTime:          day,
			EndTime:            day.AddDate(0, 0, 1),
		})
	s.True(ierr.IsValidation(err), "meter_usage has no customer_id, so it would be ignored: %v", err)
}

func (s *EventServiceSuite) TestGetEvents() {
	now := time.Now()
	// Setup test data
	testEvents := []*dto.IngestEventRequest{
		{
			EventID:            "evt-1",
			ExternalCustomerID: "cust-1",
			EventName:          "api_request",
			Timestamp:          now.Add(-4 * time.Hour),
			Properties: map[string]interface{}{
				"duration_ms": float64(100),
				"model":       "gpt-3.5",
				"type":        "completion",
				"region":      "us-east-1",
			},
		},
		{
			EventID:            "evt-2",
			ExternalCustomerID: "cust-1",
			EventName:          "api_request",
			Timestamp:          now.Add(-3 * time.Hour),
			Properties: map[string]interface{}{
				"duration_ms": float64(150),
				"model":       "gpt-4",
				"type":        "completion",
				"region":      "us-east-1",
			},
		},
		{
			EventID:            "evt-3",
			ExternalCustomerID: "cust-1",
			EventName:          "api_request",
			Timestamp:          now.Add(-2 * time.Hour),
			Properties: map[string]interface{}{
				"duration_ms": float64(200),
				"model":       "gpt-4o",
				"type":        "embedding",
				"region":      "us-west-2",
			},
		},
		{
			EventID:            "evt-4",
			ExternalCustomerID: "cust-1",
			EventName:          "api_request",
			Timestamp:          now.Add(-1 * time.Hour),
			Properties: map[string]interface{}{
				"duration_ms": float64(250),
				"model":       "gpt-4o",
				"type":        "completion",
				"region":      "eu-west-1",
			},
		},
	}

	// Insert test events
	for _, evt := range testEvents {
		event := events.NewEvent(
			evt.EventName,
			types.GetTenantID(s.ctx),
			evt.ExternalCustomerID,
			evt.Properties,
			evt.Timestamp,
			evt.EventID,
			evt.CustomerID,
			evt.Source,
			types.GetEnvironmentID(s.ctx),
		)
		err := s.eventRepo.InsertEvent(s.ctx, event)
		s.NoError(err)
	}

	s.Run("get_events_with_pagination", func() {
		// First page
		result, err := s.service.GetEvents(s.ctx, &dto.GetEventsRequest{
			ExternalCustomerID: "cust-1",
			PageSize:           2,
		})
		s.NoError(err)
		s.NotNil(result)
		s.Len(result.Events, 2)
		s.True(result.HasMore)
		s.Equal("evt-4", result.Events[0].ID) // Most recent first
		s.Equal("evt-3", result.Events[1].ID)
		s.Equal(uint64(4), result.TotalCount) // Total count should be 4
		s.Equal(2, result.Offset)             // Offset should be incremented by PageSize

		// Second page using last key
		result, err = s.service.GetEvents(s.ctx, &dto.GetEventsRequest{
			ExternalCustomerID: "cust-1",
			PageSize:           2,
			IterLastKey:        result.IterLastKey,
		})
		s.NoError(err)
		s.NotNil(result)
		s.Len(result.Events, 2)
		s.False(result.HasMore)
		s.Equal("evt-2", result.Events[0].ID)
		s.Equal("evt-1", result.Events[1].ID)
		// For cursor-based pagination, we should still have the total count
		s.Equal(uint64(4), result.TotalCount)
	})

	s.Run("exclude before counting and paginating", func() {
		result, err := s.service.GetEvents(s.ctx, &dto.GetEventsRequest{
			ExternalCustomerID:      "cust-1",
			PageSize:                1,
			ExcludedPropertyFilters: map[string][]string{"model": {"gpt-4o"}},
		})
		s.Require().NoError(err)
		s.Equal(uint64(2), result.TotalCount)
		s.Require().Len(result.Events, 1)
		s.Equal("evt-2", result.Events[0].ID)
	})

	s.Run("get_events_with_property_filters", func() {
		// Test single property filter
		result, err := s.service.GetEvents(s.ctx, &dto.GetEventsRequest{
			ExternalCustomerID: "cust-1",
			PropertyFilters: map[string][]string{
				"model": {"gpt-4o"},
			},
		})
		s.NoError(err)
		s.NotNil(result)
		s.Len(result.Events, 2)
		s.Equal("evt-4", result.Events[0].ID)
		s.Equal("evt-3", result.Events[1].ID)

		// Test multiple property filters
		result, err = s.service.GetEvents(s.ctx, &dto.GetEventsRequest{
			ExternalCustomerID: "cust-1",
			PropertyFilters: map[string][]string{
				"model": {"gpt-4o"},
				"type":  {"completion"},
			},
		})
		s.NoError(err)
		s.NotNil(result)
		s.Len(result.Events, 1)
		s.Equal("evt-4", result.Events[0].ID)

		// Test multiple values for a property
		result, err = s.service.GetEvents(s.ctx, &dto.GetEventsRequest{
			ExternalCustomerID: "cust-1",
			PropertyFilters: map[string][]string{
				"model": {"gpt-4", "gpt-3.5"},
			},
		})
		s.NoError(err)
		s.NotNil(result)
		s.Len(result.Events, 2)
		s.Equal("evt-2", result.Events[0].ID)
		s.Equal("evt-1", result.Events[1].ID)

		// Test combination of standard filters and property filters
		result, err = s.service.GetEvents(s.ctx, &dto.GetEventsRequest{
			ExternalCustomerID: "cust-1",
			PropertyFilters: map[string][]string{
				"region": {"us-east-1"},
			},
		})
		s.NoError(err)
		s.NotNil(result)
		s.Len(result.Events, 2)
		s.Equal("evt-2", result.Events[0].ID)
		s.Equal("evt-1", result.Events[1].ID)

		// Test with no matching properties
		result, err = s.service.GetEvents(s.ctx, &dto.GetEventsRequest{
			ExternalCustomerID: "cust-1",
			PropertyFilters: map[string][]string{
				"non_existent_property": {"some_value"},
			},
		})
		s.NoError(err)
		s.NotNil(result)
		s.Len(result.Events, 0)
	})

	s.Run("get_events_with_iter_first_key", func() {
		// Get initial state
		initialResult, err := s.service.GetEvents(s.ctx, &dto.GetEventsRequest{
			ExternalCustomerID: "cust-1",
			PageSize:           2,
		})
		s.NoError(err)
		s.NotNil(initialResult)

		// Add new event with a definitely later timestamp
		newEvent := &dto.IngestEventRequest{
			EventID:            "evt-5",
			ExternalCustomerID: "cust-1",
			EventName:          "api_request",
			Timestamp:          now,
			Properties: map[string]interface{}{
				"duration_ms": float64(300),
				"model":       "gpt-4o",
				"type":        "completion",
			},
		}

		err = s.service.CreateEvent(s.ctx, newEvent)
		s.NoError(err)

		// The event is delivered through an async channel, so poll rather than sleep a fixed time.
		var result *dto.GetEventsResponse
		s.Eventually(func() bool {
			result, err = s.service.GetEvents(s.ctx, &dto.GetEventsRequest{
				ExternalCustomerID: "cust-1",
				PageSize:           2,
				IterFirstKey:       initialResult.IterFirstKey,
			})
			return err == nil && len(result.Events) == 1
		}, 2*time.Second, 20*time.Millisecond)
		s.NoError(err)
		s.NotNil(result)
		s.Len(result.Events, 1)
		s.Equal("evt-5", result.Events[0].ID) // Only the new event
	})
}

type failingPublisher struct{ err error }

func (f failingPublisher) Publish(context.Context, *events.Event) error { return f.err }

func (f failingPublisher) PublishBatch(context.Context, []*events.Event) error { return f.err }

func publishFailureRequest(id string) *dto.IngestEventRequest {
	return &dto.IngestEventRequest{
		EventID:            id,
		ExternalCustomerID: "customer-1",
		EventName:          "api_request",
		Timestamp:          time.Now(),
	}
}

// failOnIDPublisher fails listed IDs, records rest.
type failOnIDPublisher struct {
	failIDs   map[string]error
	published []string
}

func (f *failOnIDPublisher) Publish(_ context.Context, e *events.Event) error {
	if err, ok := f.failIDs[e.ID]; ok {
		return err
	}
	f.published = append(f.published, e.ID)
	return nil
}

func (f *failOnIDPublisher) PublishBatch(context.Context, []*events.Event) error { return nil }

func (s *EventServiceSuite) TestBulkCreateEvents_PublishFailures() {
	unavailable := errors.New("not the leader")
	tooLarge := pkgerrors.Wrap(sarama.ErrMessageSizeTooLarge, "cannot produce message")

	for _, bulkEnabled := range []bool{false, true} {
		cfg := *s.config
		cfg.Event.BulkPublishEnabled = bulkEnabled

		s.Run(fmt.Sprintf("batched_%v_unavailable", bulkEnabled), func() {
			svc := NewEventService(s.eventRepo, nil, nil, failingPublisher{unavailable}, s.logger, &cfg, nil, nil)
			err := svc.BulkCreateEvents(s.ctx, &dto.BulkIngestEventRequest{Events: []*dto.IngestEventRequest{publishFailureRequest("a")}})
			s.Require().Error(err)
			s.True(ierr.IsServiceUnavailable(err))
		})

		s.Run(fmt.Sprintf("batched_%v_oversized", bulkEnabled), func() {
			svc := NewEventService(s.eventRepo, nil, nil, failingPublisher{tooLarge}, s.logger, &cfg, nil, nil)
			err := svc.BulkCreateEvents(s.ctx, &dto.BulkIngestEventRequest{Events: []*dto.IngestEventRequest{publishFailureRequest("a")}})
			s.Require().Error(err)
			s.True(ierr.IsValidation(err))
		})
	}

	cfg := *s.config
	cfg.Event.BulkPublishEnabled = false
	reqs := func() *dto.BulkIngestEventRequest {
		return &dto.BulkIngestEventRequest{Events: []*dto.IngestEventRequest{
			publishFailureRequest("ok-1"), publishFailureRequest("bad"), publishFailureRequest("ok-2"),
		}}
	}

	s.Run("per_event_continues_after_failure", func() {
		pub := &failOnIDPublisher{failIDs: map[string]error{"bad": unavailable}}
		svc := NewEventService(s.eventRepo, nil, nil, pub, s.logger, &cfg, nil, nil)
		err := svc.BulkCreateEvents(s.ctx, reqs())
		s.Require().Error(err)
		s.True(ierr.IsServiceUnavailable(err))
		s.Equal([]string{"ok-1", "ok-2"}, pub.published)
	})

	s.Run("per_event_all_oversized_is_validation", func() {
		pub := &failOnIDPublisher{failIDs: map[string]error{"bad": tooLarge}}
		svc := NewEventService(s.eventRepo, nil, nil, pub, s.logger, &cfg, nil, nil)
		err := svc.BulkCreateEvents(s.ctx, reqs())
		s.Require().Error(err)
		s.True(ierr.IsValidation(err))
		s.Equal([]string{"ok-1", "ok-2"}, pub.published)
	})
}
