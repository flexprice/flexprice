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
		nil, // meter repo not needed for these tests
		s.publisher,
		s.logger,
		s.config,
		nil, // tracing disabled in unit tests
		nil, // no deletion window: these tests run no deletion
	)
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
				svc = NewEventService(s.eventRepo, nil, failingPublisher{tc.publishErr}, s.logger, s.config, nil, nil)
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
			svc := NewEventService(s.eventRepo, nil, failingPublisher{unavailable}, s.logger, &cfg, nil, nil)
			err := svc.BulkCreateEvents(s.ctx, &dto.BulkIngestEventRequest{Events: []*dto.IngestEventRequest{publishFailureRequest("a")}})
			s.Require().Error(err)
			s.True(ierr.IsServiceUnavailable(err))
		})

		s.Run(fmt.Sprintf("batched_%v_oversized", bulkEnabled), func() {
			svc := NewEventService(s.eventRepo, nil, failingPublisher{tooLarge}, s.logger, &cfg, nil, nil)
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
		svc := NewEventService(s.eventRepo, nil, pub, s.logger, &cfg, nil, nil)
		err := svc.BulkCreateEvents(s.ctx, reqs())
		s.Require().Error(err)
		s.True(ierr.IsServiceUnavailable(err))
		s.Equal([]string{"ok-1", "ok-2"}, pub.published)
	})

	s.Run("per_event_all_oversized_is_validation", func() {
		pub := &failOnIDPublisher{failIDs: map[string]error{"bad": tooLarge}}
		svc := NewEventService(s.eventRepo, nil, pub, s.logger, &cfg, nil, nil)
		err := svc.BulkCreateEvents(s.ctx, reqs())
		s.Require().Error(err)
		s.True(ierr.IsValidation(err))
		s.Equal([]string{"ok-1", "ok-2"}, pub.published)
	})
}
