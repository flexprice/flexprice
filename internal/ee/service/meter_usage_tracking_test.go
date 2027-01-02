package service

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/domain/usagerollup"
	"github.com/flexprice/flexprice/internal/expression"
	"github.com/flexprice/flexprice/internal/logger"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

type MeterUsageTrackingSuite struct {
	testutil.BaseServiceTestSuite
	svc *meterUsageTrackingService
}

func TestMeterUsageTracking(t *testing.T) {
	suite.Run(t, new(MeterUsageTrackingSuite))
}

func (s *MeterUsageTrackingSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.svc = &meterUsageTrackingService{}
}

// newRejectedService builds a meter-usage service wired to the suite's in-memory
// webhook publisher and the given locker. Assert on published events via
// s.GetPublishedWebhooks().
func (s *MeterUsageTrackingSuite) newRejectedService(enabled bool, window time.Duration, locker cache.Locker) *meterUsageTrackingService {
	return &meterUsageTrackingService{
		ServiceParams: ServiceParams{
			Logger: logger.NewNoopLogger(),
			Config: &config.Configuration{
				MeterUsageTracking: config.MeterUsageTrackingConfig{
					RejectedEventWebhookEnabled: enabled,
					RejectedEventWebhookWindow:  window,
				},
			},
			WebhookPublisher: s.GetWebhookPublisher(),
			Locker:           locker,
		},
	}
}

func rejectedTestEvent(name string) *events.Event {
	return &events.Event{
		ID:                 "evt_" + name,
		TenantID:           types.DefaultTenantID,
		EnvironmentID:      "env_1",
		EventName:          name,
		ExternalCustomerID: "cust_ext_1",
		Timestamp:          time.Now().UTC(),
	}
}

func (s *MeterUsageTrackingSuite) TestPublishRejectedWebhook_DisabledNoop() {
	svc := s.newRejectedService(false, 10*time.Minute, s.GetLocker())
	svc.publishRejectedEventWebhook(context.Background(), rejectedTestEvent("api_call"), types.RejectedEventReasonNoMatchingMeter)
	assert.Empty(s.T(), s.GetPublishedWebhooks())
}

func (s *MeterUsageTrackingSuite) TestPublishRejectedWebhook_EnabledPublishes() {
	svc := s.newRejectedService(true, 10*time.Minute, s.GetLocker())
	svc.publishRejectedEventWebhook(context.Background(), rejectedTestEvent("api_call"), types.RejectedEventReasonNoMatchingMeter)

	published := s.GetPublishedWebhooks()
	assert.Len(s.T(), published, 1)
	got := published[0]
	assert.Equal(s.T(), types.WebhookEventEventRejected, got.EventName)
	assert.Equal(s.T(), types.SystemEntityTypeEvent, got.EntityType)
	assert.Equal(s.T(), "evt_api_call", got.EntityID)
}

func (s *MeterUsageTrackingSuite) TestPublishRejectedWebhook_ThrottledPerEventName() {
	svc := s.newRejectedService(true, 10*time.Minute, s.GetLocker())

	// Same event name three times within the window -> only the first fires.
	for i := 0; i < 3; i++ {
		svc.publishRejectedEventWebhook(context.Background(), rejectedTestEvent("api_call"), types.RejectedEventReasonNoMatchingMeter)
	}
	assert.Len(s.T(), s.GetPublishedWebhooks(), 1)

	// A different event name is throttled independently -> fires once more.
	svc.publishRejectedEventWebhook(context.Background(), rejectedTestEvent("other_event"), types.RejectedEventReasonNoMatchingMeter)
	assert.Len(s.T(), s.GetPublishedWebhooks(), 2)
}

func (s *MeterUsageTrackingSuite) TestPublishRejectedWebhook_NoLockerFiresEveryTime() {
	svc := s.newRejectedService(true, 10*time.Minute, nil) // no Locker -> fail-open
	for i := 0; i < 3; i++ {
		svc.publishRejectedEventWebhook(context.Background(), rejectedTestEvent("api_call"), types.RejectedEventReasonNoMatchingMeter)
	}
	assert.Len(s.T(), s.GetPublishedWebhooks(), 3)
}

type recordingMeterUsageRepo struct {
	events.MeterUsageRepository
	err      error
	inserted []*events.MeterUsage
}

func (r *recordingMeterUsageRepo) BulkInsertMeterUsage(_ context.Context, records []*events.MeterUsage, _ int) error {
	if r.err != nil {
		return r.err
	}
	r.inserted = append(r.inserted, records...)
	return nil
}

func (s *MeterUsageTrackingSuite) TestProcessBulkMessage_RejectedEventWebhook() {
	s.WithEnvironment("env_bulk")
	ctx := s.GetContext()
	s.Require().NoError(s.GetStores().MeterRepo.CreateMeter(ctx, &meter.Meter{
		ID:          "mtr_gpt4",
		EventName:   "api_call",
		Aggregation: meter.Aggregation{Type: types.AggregationCount},
		Filters:     []meter.Filter{{Key: "model", Values: []string{"gpt-4"}}},
		BaseModel:   types.GetDefaultBaseModel(ctx),
	}))

	s.Require().NoError(s.GetStores().MeterRepo.CreateMeter(ctx, &meter.Meter{
		ID:          "mtr_other",
		EventName:   "api_call",
		Aggregation: meter.Aggregation{Type: types.AggregationCount},
		Filters:     []meter.Filter{{Key: "model", Values: []string{"gpt-4", "claude"}, Exclude: true}},
		BaseModel:   types.GetDefaultBaseModel(ctx),
	}))

	mkEvent := func(id, name, model string) *events.Event {
		return &events.Event{
			ID:            id,
			TenantID:      types.GetTenantID(ctx),
			EnvironmentID: types.GetEnvironmentID(ctx),
			EventName:     name,
			Timestamp:     time.Now().UTC(),
			Properties:    map[string]interface{}{"model": model},
		}
	}
	batch := events.EventBatch{
		TenantID:      types.GetTenantID(ctx),
		EnvironmentID: types.GetEnvironmentID(ctx),
		Events: []*events.Event{
			mkEvent("evt_match", "api_call", "gpt-4"),
			mkEvent("evt_other", "api_call", "new-model"),
			mkEvent("evt_filtered", "api_call", "claude"),
			mkEvent("evt_unknown", "unknown_event", "gpt-4"),
		},
	}
	payload, err := json.Marshal(batch)
	s.Require().NoError(err)

	tests := []struct {
		name        string
		insertErr   error
		wantErr     bool
		wantRecords int
		wantReasons map[string]types.RejectedEventReason
	}{
		{
			name:        "rejected events fire after insert",
			wantRecords: 2,
			wantReasons: map[string]types.RejectedEventReason{
				"evt_filtered": types.RejectedEventReasonNoMatchingMeter,
				"evt_unknown":  types.RejectedEventReasonNoMeterForName,
			},
		},
		{
			name:        "failed insert fires none",
			insertErr:   errors.New("clickhouse down"),
			wantErr:     true,
			wantReasons: map[string]types.RejectedEventReason{},
		},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			before := len(s.GetPublishedWebhooks())
			repo := &recordingMeterUsageRepo{err: tt.insertErr}
			svc := s.newRejectedService(true, 0, nil)
			svc.MeterRepo = s.GetStores().MeterRepo
			svc.meterUsageRepo = repo

			err := svc.processBulkMessage(ctx, message.NewMessage("msg_1", payload))
			if tt.wantErr {
				s.Error(err)
			} else {
				s.NoError(err)
			}
			s.Len(repo.inserted, tt.wantRecords)
			if !tt.wantErr {
				byEvent := make(map[string]string)
				for _, record := range repo.inserted {
					byEvent[record.Event.ID] = record.MeterID
				}
				s.Equal(map[string]string{"evt_match": "mtr_gpt4", "evt_other": "mtr_other"}, byEvent)
			}

			got := map[string]types.RejectedEventReason{}
			for _, w := range s.GetPublishedWebhooks()[before:] {
				var rejected webhookDto.InternalRejectedEvent
				s.Require().NoError(json.Unmarshal(w.Payload, &rejected))
				got[rejected.Event.ID] = rejected.Reason
			}
			s.Equal(tt.wantReasons, got)
		})
	}
}

// --- checkMeterFilters tests ---

func (s *MeterUsageTrackingSuite) TestCheckMeterFilters_NoFilters() {
	event := &events.Event{Properties: map[string]interface{}{"key": "val"}}
	assert.True(s.T(), checkMeterFilters(event, nil))
	assert.True(s.T(), checkMeterFilters(event, []meter.Filter{}))
}

func (s *MeterUsageTrackingSuite) TestCheckMeterFilters_Match() {
	event := &events.Event{
		Properties: map[string]interface{}{
			"region": "us-east-1",
			"tier":   "premium",
		},
	}
	filters := []meter.Filter{
		{Key: "region", Values: []string{"us-east-1", "us-west-2"}},
		{Key: "tier", Values: []string{"premium"}},
	}
	assert.True(s.T(), checkMeterFilters(event, filters))
}

func (s *MeterUsageTrackingSuite) TestCheckMeterFilters_NoMatch_MissingKey() {
	event := &events.Event{Properties: map[string]interface{}{"region": "us-east-1"}}
	filters := []meter.Filter{
		{Key: "tier", Values: []string{"premium"}},
	}
	assert.False(s.T(), checkMeterFilters(event, filters))
}

func (s *MeterUsageTrackingSuite) TestCheckMeterFilters_NoMatch_WrongValue() {
	event := &events.Event{Properties: map[string]interface{}{"region": "eu-west-1"}}
	filters := []meter.Filter{
		{Key: "region", Values: []string{"us-east-1", "us-west-2"}},
	}
	assert.False(s.T(), checkMeterFilters(event, filters))
}

func (s *MeterUsageTrackingSuite) TestCheckMeterFilters_Exclusions() {
	event := &events.Event{Properties: map[string]any{"region": "us", "staff": true, "n": float64(1000000), "empty": nil}}
	include := meter.Filter{Key: "region", Values: []string{"us", "eu"}}
	exclude := meter.Filter{Key: "region", Values: []string{"ca", "us"}, Exclude: true}
	missing := meter.Filter{Key: "test", Values: []string{"true"}, Exclude: true}
	for _, tc := range []struct {
		name    string
		filters []meter.Filter
		want    bool
	}{
		{"stored numeric spelling excludes", []meter.Filter{{Key: "n", Values: []string{"1000000"}, Exclude: true}}, false},
		{"Go exponent spelling does not exclude", []meter.Filter{{Key: "n", Values: []string{"1e+06"}, Exclude: true}}, true},
		{"explicit null differs from missing", []meter.Filter{{Key: "empty", Values: []string{"null"}, Exclude: true}}, false},
		{"any value excludes", []meter.Filter{exclude}, false},
		{"missing exclusion passes", []meter.Filter{include, missing}, true},
		{"exclusion overrides inclusion", []meter.Filter{include, exclude}, false},
		{"one matching exclusion suffices", []meter.Filter{missing, {Key: "staff", Values: []string{"true"}, Exclude: true}}, false},
		{"nonmatching exclusion passes", []meter.Filter{{Key: "region", Values: []string{"eu"}, Exclude: true}}, true},
	} {
		s.Run(tc.name, func() {
			s.Equal(tc.want, checkMeterFilters(event, tc.filters))
		})
	}
}

// --- generateUniqueHash tests ---

func (s *MeterUsageTrackingSuite) TestGenerateUniqueHash_NonCountUnique() {
	event := &events.Event{ID: "evt_123", EventName: "api_call"}
	m := &meter.Meter{Aggregation: meter.Aggregation{Type: types.AggregationSum, Field: "duration"}}

	hash := s.svc.generateUniqueHash(event, m)
	assert.Empty(s.T(), hash)

	// Same input produces same hash
	hash2 := s.svc.generateUniqueHash(event, m)
	assert.Equal(s.T(), hash, hash2)
}

func (s *MeterUsageTrackingSuite) TestGenerateUniqueHash_CountUnique() {
	event := &events.Event{
		ID:        "evt_123",
		EventName: "api_call",
		Properties: map[string]interface{}{
			"user_id": "user_456",
		},
	}
	m := &meter.Meter{Aggregation: meter.Aggregation{Type: types.AggregationCountUnique, Field: "user_id"}}

	hash := s.svc.generateUniqueHash(event, m)

	// Different event with same user_id should produce same hash (field-based)
	event2 := &events.Event{
		ID:         "evt_789",
		EventName:  "api_call",
		Properties: map[string]interface{}{"user_id": "user_456"},
	}
	hash2 := s.svc.generateUniqueHash(event2, m)
	assert.Equal(s.T(), hash, hash2)

	// Different user_id should produce different hash
	event3 := &events.Event{
		ID:         "evt_789",
		EventName:  "api_call",
		Properties: map[string]interface{}{"user_id": "user_000"},
	}
	hash3 := s.svc.generateUniqueHash(event3, m)
	assert.NotEqual(s.T(), hash, hash3)
}

// --- extractQuantity tests ---

func (s *MeterUsageTrackingSuite) TestExtractQuantity_Count() {
	event := &events.Event{}
	m := &meter.Meter{Aggregation: meter.Aggregation{Type: types.AggregationCount}}

	qty, err := s.svc.extractQuantity(event, m)
	assert.NoError(s.T(), err)
	assert.True(s.T(), decimal.NewFromInt(1).Equal(qty))
}

func (s *MeterUsageTrackingSuite) TestExtractQuantity_Sum_Float() {
	event := &events.Event{
		Properties: map[string]interface{}{"tokens": float64(42.5)},
	}
	m := &meter.Meter{Aggregation: meter.Aggregation{Type: types.AggregationSum, Field: "tokens"}}

	qty, err := s.svc.extractQuantity(event, m)
	assert.NoError(s.T(), err)
	assert.True(s.T(), decimal.NewFromFloat(42.5).Equal(qty))
}

func (s *MeterUsageTrackingSuite) TestExtractQuantity_Sum_String() {
	event := &events.Event{
		Properties: map[string]interface{}{"tokens": "100.25"},
	}
	m := &meter.Meter{Aggregation: meter.Aggregation{Type: types.AggregationSum, Field: "tokens"}}

	qty, err := s.svc.extractQuantity(event, m)
	assert.NoError(s.T(), err)
	expected, _ := decimal.NewFromString("100.25")
	assert.True(s.T(), expected.Equal(qty))
}

func (s *MeterUsageTrackingSuite) TestExtractQuantity_Sum_MissingField() {
	event := &events.Event{Properties: map[string]interface{}{}}
	m := &meter.Meter{Aggregation: meter.Aggregation{Type: types.AggregationSum, Field: "tokens"}}

	qty, err := s.svc.extractQuantity(event, m)
	assert.NoError(s.T(), err)
	assert.True(s.T(), decimal.Zero.Equal(qty))
}

func (s *MeterUsageTrackingSuite) TestExtractQuantity_Sum_EmptyField() {
	event := &events.Event{Properties: map[string]interface{}{"tokens": float64(5)}}
	m := &meter.Meter{Aggregation: meter.Aggregation{Type: types.AggregationSum, Field: ""}}

	qty, err := s.svc.extractQuantity(event, m)
	assert.NoError(s.T(), err)
	assert.True(s.T(), decimal.Zero.Equal(qty))
}

func (s *MeterUsageTrackingSuite) TestExtractQuantity_CountUnique() {
	event := &events.Event{
		Properties: map[string]interface{}{"user_id": "u_1"},
	}
	m := &meter.Meter{Aggregation: meter.Aggregation{Type: types.AggregationCountUnique, Field: "user_id"}}

	qty, err := s.svc.extractQuantity(event, m)
	assert.NoError(s.T(), err)
	assert.True(s.T(), decimal.NewFromInt(1).Equal(qty))
}

func (s *MeterUsageTrackingSuite) TestExtractQuantity_CountUnique_MissingField() {
	event := &events.Event{Properties: map[string]interface{}{}}
	m := &meter.Meter{Aggregation: meter.Aggregation{Type: types.AggregationCountUnique, Field: "user_id"}}

	qty, err := s.svc.extractQuantity(event, m)
	assert.NoError(s.T(), err)
	assert.True(s.T(), decimal.Zero.Equal(qty))
}

func (s *MeterUsageTrackingSuite) TestExtractQuantity_Max() {
	event := &events.Event{
		Properties: map[string]interface{}{"memory_gb": float64(16.5)},
	}
	m := &meter.Meter{Aggregation: meter.Aggregation{Type: types.AggregationMax, Field: "memory_gb"}}

	qty, err := s.svc.extractQuantity(event, m)
	assert.NoError(s.T(), err)
	assert.True(s.T(), decimal.NewFromFloat(16.5).Equal(qty))
}

func (s *MeterUsageTrackingSuite) TestExtractQuantity_Avg() {
	event := &events.Event{
		Properties: map[string]interface{}{"latency_ms": float64(250)},
	}
	m := &meter.Meter{Aggregation: meter.Aggregation{Type: types.AggregationAvg, Field: "latency_ms"}}

	qty, err := s.svc.extractQuantity(event, m)
	assert.NoError(s.T(), err)
	assert.True(s.T(), decimal.NewFromFloat(250).Equal(qty))
}

func (s *MeterUsageTrackingSuite) TestExtractQuantity_SumWithMultiplier() {
	multiplier := decimal.NewFromFloat(1.5)
	event := &events.Event{
		Properties: map[string]interface{}{"tokens": float64(100)},
	}
	m := &meter.Meter{Aggregation: meter.Aggregation{
		Type:       types.AggregationSumWithMultiplier,
		Field:      "tokens",
		Multiplier: &multiplier,
	}}

	qty, err := s.svc.extractQuantity(event, m)
	assert.NoError(s.T(), err)
	assert.True(s.T(), decimal.NewFromFloat(150).Equal(qty))
}

func (s *MeterUsageTrackingSuite) TestExtractQuantity_SumWithMultiplier_NilMultiplier() {
	event := &events.Event{
		Properties: map[string]interface{}{"tokens": float64(100)},
	}
	m := &meter.Meter{Aggregation: meter.Aggregation{
		Type:  types.AggregationSumWithMultiplier,
		Field: "tokens",
	}}

	qty, err := s.svc.extractQuantity(event, m)
	assert.NoError(s.T(), err)
	assert.True(s.T(), decimal.Zero.Equal(qty))
}

// --- convertToDecimal tests ---

func (s *MeterUsageTrackingSuite) TestConvertToDecimal_AllTypes() {
	tests := []struct {
		name     string
		input    interface{}
		expected decimal.Decimal
	}{
		{"float64", float64(3.14), decimal.NewFromFloat(3.14)},
		{"float32", float32(2.5), decimal.NewFromFloat32(2.5)},
		{"int", int(42), decimal.NewFromInt(42)},
		{"int64", int64(100), decimal.NewFromInt(100)},
		{"int32", int32(50), decimal.NewFromInt(50)},
		{"uint", uint(7), decimal.NewFromInt(7)},
		{"uint64", uint64(999), decimal.NewFromInt(999)},
		{"uint_above_maxint64", uint(math.MaxUint64), decimal.RequireFromString("18446744073709551615")},
		{"string", "123.456", decimal.RequireFromString("123.456")},
		{"invalid_string", "not_a_number", decimal.Zero},
		{"bool", true, decimal.Zero},
		{"nil", nil, decimal.Zero},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			result := s.svc.convertToDecimal(tt.input)
			assert.True(s.T(), tt.expected.Equal(result), "expected %s, got %s", tt.expected, result)
		})
	}
}

// --- processEvent integration test ---

func (s *MeterUsageTrackingSuite) TestProcessEvent_MatchesMeters() {
	// This test verifies the MeterUsage record building logic
	// by testing the helper methods work together correctly

	event := &events.Event{
		ID:                 "evt_test_001",
		TenantID:           types.DefaultTenantID,
		EnvironmentID:      "env_sandbox",
		ExternalCustomerID: "cust_ext_1",
		EventName:          "api_call",
		Timestamp:          time.Now().UTC(),
		Source:             "sdk",
		Properties: map[string]interface{}{
			"tokens":  float64(500),
			"model":   "gpt-4",
			"user_id": "usr_abc",
		},
	}

	// Meter 1: SUM of tokens
	m1 := &meter.Meter{
		ID:        "mtr_sum",
		EventName: "api_call",
		Aggregation: meter.Aggregation{
			Type:  types.AggregationSum,
			Field: "tokens",
		},
	}

	// Meter 2: COUNT_UNIQUE of user_id (with filter on model)
	m2 := &meter.Meter{
		ID:        "mtr_unique",
		EventName: "api_call",
		Aggregation: meter.Aggregation{
			Type:  types.AggregationCountUnique,
			Field: "user_id",
		},
		Filters: []meter.Filter{
			{Key: "model", Values: []string{"gpt-4", "gpt-3.5"}},
		},
	}

	// Meter 3: SUM but filter doesn't match
	m3 := &meter.Meter{
		ID:        "mtr_no_match",
		EventName: "api_call",
		Aggregation: meter.Aggregation{
			Type:  types.AggregationSum,
			Field: "tokens",
		},
		Filters: []meter.Filter{
			{Key: "model", Values: []string{"claude-3"}},
		},
	}

	// Verify m1 matches
	assert.True(s.T(), checkMeterFilters(event, m1.Filters))
	qty1, err := s.svc.extractQuantity(event, m1)
	assert.NoError(s.T(), err)
	assert.True(s.T(), decimal.NewFromFloat(500).Equal(qty1))

	// Verify m2 matches (filter passes)
	assert.True(s.T(), checkMeterFilters(event, m2.Filters))
	qty2, err := s.svc.extractQuantity(event, m2)
	assert.NoError(s.T(), err)
	assert.True(s.T(), decimal.NewFromInt(1).Equal(qty2))

	// Verify m3 does NOT match (filter fails)
	assert.False(s.T(), checkMeterFilters(event, m3.Filters))

	// Verify unique hash is field-based for COUNT_UNIQUE
	hash2 := s.svc.generateUniqueHash(event, m2)
	assert.NotEmpty(s.T(), hash2)

	// Verify unique hash is event-based for SUM
	hash1 := s.svc.generateUniqueHash(event, m1)
	assert.Empty(s.T(), hash1)
	assert.NotEqual(s.T(), hash1, hash2)
}

func TestResolveCustomerForUsageEvent(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	ctx = types.SetTenantID(ctx, types.DefaultTenantID)
	ctx = types.SetEnvironmentID(ctx, "env_test")

	customerStore := testutil.NewInMemoryCustomerStore()
	params := ServiceParams{
		Logger:       logger.NewNoopLogger(),
		CustomerRepo: customerStore,
	}

	t.Run("returns nil when external customer id is empty", func(t *testing.T) {
		cust, err := ResolveCustomerForUsageEvent(ctx, params, &events.Event{ID: "evt_1"})
		require.NoError(t, err)
		assert.Nil(t, cust)
	})

	t.Run("returns existing customer", func(t *testing.T) {
		existing := &customer.Customer{
			ID:            "cust_int_1",
			ExternalID:    "ext_1",
			EnvironmentID: "env_test",
			BaseModel:     types.BaseModel{TenantID: types.DefaultTenantID, Status: types.StatusPublished},
		}
		require.NoError(t, customerStore.Create(ctx, existing))

		cust, err := ResolveCustomerForUsageEvent(ctx, params, &events.Event{
			ID:                 "evt_2",
			ExternalCustomerID: "ext_1",
		})
		require.NoError(t, err)
		require.NotNil(t, cust)
		assert.Equal(t, existing.ID, cust.ID)
	})
}

func TestRunMeterUsagePostInsertSideEffects(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	ctx = types.SetTenantID(ctx, types.DefaultTenantID)
	ctx = types.SetEnvironmentID(ctx, "env_test")

	customerStore := testutil.NewInMemoryCustomerStore()
	existing := &customer.Customer{
		ID:            "cust_int_1",
		ExternalID:    "ext_1",
		EnvironmentID: "env_test",
		BaseModel:     types.BaseModel{TenantID: types.DefaultTenantID, Status: types.StatusPublished},
	}
	require.NoError(t, customerStore.Create(ctx, existing))

	svc := &meterUsageTrackingService{
		ServiceParams: ServiceParams{
			Logger:       logger.NewNoopLogger(),
			CustomerRepo: customerStore,
			Config: &config.Configuration{
				MeterUsageTracking: config.MeterUsageTrackingConfig{},
			},
		},
	}

	event := &events.Event{
		ID:                 "evt_1",
		ExternalCustomerID: "ext_1",
	}

	svc.runMeterUsagePostInsertSideEffects(ctx, event, []*events.MeterUsage{})
	assert.Equal(t, existing.ID, event.CustomerID)

	// Resolves even with usage alerts off, from the earliest event.
	now := time.Now().UTC()
	bulk := []*events.Event{
		{ID: "evt_2", ExternalCustomerID: "ext_1", Timestamp: now},
		{ID: "evt_3", ExternalCustomerID: "ext_1", Timestamp: now.Add(-time.Hour)},
	}
	svc.runBulkMeterUsagePostInsertSideEffects(ctx, bulk)
	assert.Empty(t, bulk[0].CustomerID)
	assert.Equal(t, existing.ID, bulk[1].CustomerID)

	// An expired batch ctx still resolves customers.
	svc.CustomerRepo = ctxAwareCustomerRepo{customerStore}
	expired, cancel := context.WithCancel(ctx)
	cancel()
	late := []*events.Event{{ID: "evt_4", ExternalCustomerID: "ext_1", Timestamp: now}}
	svc.runBulkMeterUsagePostInsertSideEffects(expired, late)
	assert.Equal(t, existing.ID, late[0].CustomerID)
}

type ctxAwareCustomerRepo struct {
	*testutil.InMemoryCustomerStore
}

func (r ctxAwareCustomerRepo) GetByLookupKey(ctx context.Context, key string) (*customer.Customer, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return r.InMemoryCustomerStore.GetByLookupKey(ctx, key)
}

func (s *MeterUsageTrackingSuite) TestEffectiveUsageAlertTiming() {
	const globalDelay, globalStale = 5*time.Minute + 30*time.Second, time.Hour

	tests := []struct {
		name      string
		stored    map[string]interface{}
		wantDelay time.Duration
		wantStale time.Duration
	}{
		{name: "no setting uses deployment config", wantDelay: globalDelay, wantStale: globalStale},
		{
			name:      "zero fields use deployment config",
			stored:    map[string]interface{}{"schedule_delay_seconds": 0, "stale_after_seconds": 0},
			wantDelay: globalDelay, wantStale: globalStale,
		},
		{
			name:      "delay only overrides delay",
			stored:    map[string]interface{}{"schedule_delay_seconds": 60},
			wantDelay: time.Minute, wantStale: globalStale,
		},
		{
			name:      "both override",
			stored:    map[string]interface{}{"schedule_delay_seconds": 120, "stale_after_seconds": 900},
			wantDelay: 2 * time.Minute, wantStale: 15 * time.Minute,
		},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.SetupTest()
			s.WithEnvironment("env_usage_alert")
			ctx := s.GetContext()
			if tt.stored != nil {
				s.Require().NoError(s.GetStores().SettingsRepo.Create(ctx, &settings.Setting{
					ID:            "setting_usage_alert",
					Key:           types.SettingKeyUsageAlertConfig,
					Value:         tt.stored,
					EnvironmentID: types.GetEnvironmentID(ctx),
					BaseModel:     types.GetDefaultBaseModel(ctx),
				}))
			}
			svc := &meterUsageTrackingService{ServiceParams: ServiceParams{
				Logger:       logger.NewNoopLogger(),
				SettingsRepo: s.GetStores().SettingsRepo,
				Config: &config.Configuration{UsageAlerts: config.UsageAlertsConfig{
					ScheduleDelay: globalDelay,
					StaleAfter:    globalStale,
				}},
			}}

			delay, stale := svc.effectiveUsageAlertTiming(ctx)
			s.Equal(tt.wantDelay, delay)
			s.Equal(tt.wantStale, stale)
		})
	}
}

type fakeHourlyUsageRepository struct {
	calls  int
	usage  []usagerollup.HourlyUsage
	err    error
	hourly map[time.Time][]usagerollup.HourlyUsage
}

func (f *fakeHourlyUsageRepository) ListCustomerHourlyUsage(_ context.Context, _ string, hours []time.Time) ([]usagerollup.HourlyUsage, error) {
	var usage []usagerollup.HourlyUsage
	for _, hour := range hours {
		// Stamped with their hour, as the Redis repository returns them.
		for _, u := range f.hourly[hour] {
			u.Hour = hour
			usage = append(usage, u)
		}
	}
	return usage, f.err
}

func (f *fakeHourlyUsageRepository) Increment(_ context.Context, usage []usagerollup.HourlyUsage) error {
	f.calls++
	f.usage = append(f.usage, usage...)
	return f.err
}

// total is the summed quantity across usage for one meter.
func (f *fakeHourlyUsageRepository) total(meterID string) decimal.Decimal {
	total := decimal.Zero
	for _, b := range f.usage {
		if b.MeterID == meterID {
			total = total.Add(b.Quantity)
		}
	}
	return total
}

func usageRollupCtx() context.Context {
	return types.SetEnvironmentID(context.WithValue(context.Background(), types.CtxTenantID, "tenant_on"), "env_1")
}

func TestRecordUsageRollup(t *testing.T) {
	now := time.Now().UTC()
	cutoff := config.UsageRollupConfig{}.Cutoff(now)
	sumMeter := &meter.Meter{ID: "mtr_sum", Aggregation: meter.Aggregation{Type: types.AggregationSum}}
	countMeter := &meter.Meter{ID: "mtr_count", Aggregation: meter.Aggregation{Type: types.AggregationCount}}
	uniqueMeter := &meter.Meter{ID: "mtr_unique", Aggregation: meter.Aggregation{Type: types.AggregationCountUnique}}
	windowedMaxMeter := &meter.Meter{ID: "mtr_windowed_max", Aggregation: meter.Aggregation{Type: types.AggregationMax, BucketSize: types.WindowSizeMinute}}
	metersByID := map[string]*meter.Meter{sumMeter.ID: sumMeter, countMeter.ID: countMeter, uniqueMeter.ID: uniqueMeter, windowedMaxMeter.ID: windowedMaxMeter}

	usage := func(meterID string, ts time.Time, qty int64) *events.MeterUsage {
		return &events.MeterUsage{
			Event:    events.Event{ExternalCustomerID: "cust_1", Timestamp: ts},
			MeterID:  meterID,
			QtyTotal: decimal.NewFromInt(qty),
		}
	}

	tests := []struct {
		name        string
		usageRollup config.UsageRollupConfig
		records     []*events.MeterUsage
		storeErr    error
		wantCalls   int
		wantSum     string
		wantCount   string
	}{
		{
			name:        "enabled tenant writes supported meters only",
			usageRollup: config.UsageRollupConfig{Enabled: true, EnabledTenants: []string{"tenant_on"}},
			records:     []*events.MeterUsage{usage("mtr_sum", now, 2), usage("mtr_sum", now, 3), usage("mtr_unique", now, 1)},
			wantCalls:   1,
			wantSum:     "5",
		},
		{
			name:        "shadow tenant writes like an enabled one",
			usageRollup: config.UsageRollupConfig{Enabled: true, ShadowTenants: []string{"tenant_on"}},
			records:     []*events.MeterUsage{usage("mtr_sum", now, 2)},
			wantCalls:   1,
			wantSum:     "2",
		},
		{
			name:        "windowed meters are skipped",
			usageRollup: config.UsageRollupConfig{Enabled: true, EnabledTenants: []string{"tenant_on"}},
			records:     []*events.MeterUsage{usage("mtr_windowed_max", now, 5), usage("mtr_windowed_max", now, 7)},
			wantSum:     "0",
		},
		{
			name:        "tenant not enabled writes nothing",
			usageRollup: config.UsageRollupConfig{Enabled: true, EnabledTenants: []string{"tenant_other"}},
			records:     []*events.MeterUsage{usage("mtr_sum", now, 2)},
			wantSum:     "0",
		},
		{
			name:        "usage older than the cutoff skips Redis",
			usageRollup: config.UsageRollupConfig{Enabled: true, EnabledTenants: []string{"tenant_on"}},
			records:     []*events.MeterUsage{usage("mtr_sum", now.Add(-5*time.Hour), 2)},
			wantSum:     "0",
		},
		{
			name:        "count is one per event, whatever the quantity",
			usageRollup: config.UsageRollupConfig{Enabled: true, EnabledTenants: []string{"tenant_on"}},
			records:     []*events.MeterUsage{usage("mtr_count", now, 7), usage("mtr_count", now, 0)},
			wantCalls:   1,
			wantSum:     "0",
			wantCount:   "2",
		},
		{
			name:        "the cutoff hour is kept, usage just before it is dropped",
			usageRollup: config.UsageRollupConfig{Enabled: true, EnabledTenants: []string{"tenant_on"}},
			records:     []*events.MeterUsage{usage("mtr_sum", cutoff, 2), usage("mtr_sum", cutoff.Add(-time.Second), 3)},
			wantCalls:   1,
			wantSum:     "2",
		},
		{
			name:        "rows without a customer are skipped",
			usageRollup: config.UsageRollupConfig{Enabled: true, EnabledTenants: []string{"tenant_on"}},
			records: []*events.MeterUsage{{
				Event: events.Event{Timestamp: now}, MeterID: "mtr_sum", QtyTotal: decimal.NewFromInt(2),
			}},
			wantSum: "0",
		},
		{
			name:        "store error is swallowed",
			usageRollup: config.UsageRollupConfig{Enabled: true, EnabledTenants: []string{"tenant_on"}},
			records:     []*events.MeterUsage{usage("mtr_sum", now, 2)},
			storeErr:    errors.New("redis down"),
			wantCalls:   1,
			wantSum:     "2",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &fakeHourlyUsageRepository{err: tt.storeErr}
			svc := &meterUsageTrackingService{
				ServiceParams: ServiceParams{
					Logger:          logger.NewNoopLogger(),
					Config:          &config.Configuration{UsageRollup: tt.usageRollup},
					HourlyUsageRepo: store,
				},
			}

			svc.recordUsageRollup(usageRollupCtx(), tt.records, metersByID)

			require.Equal(t, tt.wantCalls, store.calls)
			require.True(t, decimal.RequireFromString(tt.wantSum).Equal(store.total("mtr_sum")), "got %s", store.total("mtr_sum"))
			wantCount := tt.wantCount
			if wantCount == "" {
				wantCount = "0"
			}
			require.True(t, decimal.RequireFromString(wantCount).Equal(store.total("mtr_count")), "got %s", store.total("mtr_count"))
		})
	}
}

type recordingLock struct {
	acquired bool
	locker   *recordingLocker
}

func (l *recordingLock) AcquiredSuccessfully() bool { return l.acquired }
func (l *recordingLock) Release(_ context.Context) error {
	l.locker.mu.Lock()
	defer l.locker.mu.Unlock()
	l.locker.releases++
	return nil
}

type recordingLocker struct {
	mu       sync.Mutex
	acquire  bool
	ttls     []time.Duration
	releases int
}

func (r *recordingLocker) AcquireLock(_ context.Context, _ string, ttl time.Duration) (cache.Lock, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ttls = append(r.ttls, ttl)
	return &recordingLock{acquired: r.acquire, locker: r}, nil
}

func (r *recordingLocker) KeysExist(_ context.Context, keys ...string) ([]bool, error) {
	return make([]bool, len(keys)), nil
}

func (r *recordingLocker) MarkKeys(_ context.Context, ttl time.Duration, keys ...string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for range keys {
		r.ttls = append(r.ttls, ttl)
	}
	return nil
}

func TestDedupLockTTL(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), types.DefaultTenantID), "env_test")

	tests := []struct {
		name string
		ttl  time.Duration
		want time.Duration
	}{
		{"default when unset", 0, 24 * time.Hour},
		{"default when negative", -time.Minute, config.DefaultRedisDeduplicationTTL},
		{"override", 20 * time.Minute, 20 * time.Minute},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			locker := &recordingLocker{}
			svc := &meterUsageTrackingService{ServiceParams: ServiceParams{
				Logger:    logger.NewNoopLogger(),
				Locker:    locker,
				MeterRepo: testutil.NewInMemoryMeterStore(),
				Config: &config.Configuration{
					MeterUsageTracking: config.MeterUsageTrackingConfig{
						RedisDeduplicationEnabled: true,
						RedisDeduplicationTTL:     tt.ttl,
					},
					BulkMeterUsageTracking: config.BulkMeterUsageTrackingConfig{
						RedisDeduplicationEnabled: true,
						RedisDeduplicationTTL:     tt.ttl,
					},
				},
			}}

			require.NoError(t, svc.processEvent(ctx, &events.Event{ID: "evt_single", EventName: "api_call"}))

			payload, err := json.Marshal(events.EventBatch{
				TenantID:      types.DefaultTenantID,
				EnvironmentID: "env_test",
				Events:        []*events.Event{{ID: "evt_bulk", EventName: "api_call"}},
			})
			require.NoError(t, err)
			require.NoError(t, svc.processBulkMessage(ctx, message.NewMessage("msg_1", payload)))

			assert.Equal(t, []time.Duration{tt.want, tt.want}, locker.ttls)
		})
	}
}

func TestRecordUsageRollupWithoutStore(t *testing.T) {
	svc := &meterUsageTrackingService{ServiceParams: ServiceParams{
		Logger: logger.NewNoopLogger(),
		Config: &config.Configuration{UsageRollup: config.UsageRollupConfig{Enabled: true, EnabledTenants: []string{"tenant_on"}}},
	}}
	require.NotPanics(t, func() {
		svc.recordUsageRollup(usageRollupCtx(), []*events.MeterUsage{{MeterID: "mtr_sum"}}, nil)
	})
}

// newUsageRollupConsumer wires a meter usage consumer with one SUM meter on "api_call",
// in-memory stores and locker, and a fake usage rollup store.
func newUsageRollupConsumer(t *testing.T, dedupEnabled bool) (*meterUsageTrackingService, *fakeHourlyUsageRepository) {
	t.Helper()
	meters := testutil.NewInMemoryMeterStore()
	require.NoError(t, meters.CreateMeter(usageRollupCtx(), &meter.Meter{
		ID:          "mtr_sum",
		EventName:   "api_call",
		Aggregation: meter.Aggregation{Type: types.AggregationSum, Field: "tokens"},
		BaseModel:   types.BaseModel{TenantID: "tenant_on", Status: types.StatusPublished},
	}))
	store := &fakeHourlyUsageRepository{}
	svc := &meterUsageTrackingService{
		ServiceParams: ServiceParams{
			Logger:       logger.NewNoopLogger(),
			MeterRepo:    meters,
			CustomerRepo: testutil.NewInMemoryCustomerStore(),
			SettingsRepo: testutil.NewInMemorySettingsStore(),
			Locker:       testutil.NewInMemoryRedisLocker(testutil.NewInMemoryRedis().(*testutil.InMemoryRedis)),
			Config: &config.Configuration{
				UsageRollup:            config.UsageRollupConfig{Enabled: true, EnabledTenants: []string{"tenant_on"}},
				MeterUsageTracking:     config.MeterUsageTrackingConfig{RedisDeduplicationEnabled: dedupEnabled},
				BulkMeterUsageTracking: config.BulkMeterUsageTrackingConfig{RedisDeduplicationEnabled: dedupEnabled},
			},
			HourlyUsageRepo: store,
		},
		meterUsageRepo:       testutil.NewInMemoryMeterUsageStore(),
		eventFilterEvaluator: expression.NewEventFilterEvaluator(),
	}
	return svc, store
}

func usageRollupEvent(id string, tokens float64, forceReprocess bool) *events.Event {
	return &events.Event{
		ID:                 id,
		TenantID:           "tenant_on",
		EnvironmentID:      "env_1",
		EventName:          "api_call",
		ExternalCustomerID: "cust_1",
		Timestamp:          time.Now().UTC(),
		Properties:         map[string]interface{}{"tokens": tokens},
		ForceReprocess:     forceReprocess,
	}
}

func TestBulkConsumerUsageRollup(t *testing.T) {
	tests := []struct {
		name         string
		dedupEnabled bool
		batches      [][]*events.Event
		wantTotal    string
	}{
		{
			name:         "a redelivery the dedup lock catches is not counted again",
			dedupEnabled: true,
			batches: [][]*events.Event{
				{usageRollupEvent("e1", 2, false), usageRollupEvent("e2", 3, false)},
				{usageRollupEvent("e1", 2, false), usageRollupEvent("e2", 3, false)},
			},
			wantTotal: "5",
		},
		{
			name:         "the same ID twice in one batch is counted once",
			dedupEnabled: true,
			batches:      [][]*events.Event{{usageRollupEvent("e1", 7, false), usageRollupEvent("e1", 7, false)}},
			wantTotal:    "7",
		},
		{
			name:         "dedup off still rolls up",
			dedupEnabled: false,
			batches:      [][]*events.Event{{usageRollupEvent("e1", 2, false)}},
			wantTotal:    "2",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc, store := newUsageRollupConsumer(t, tt.dedupEnabled)
			for _, batch := range tt.batches {
				msg := scopedMsg(t, events.EventBatch{TenantID: "tenant_on", EnvironmentID: "env_1", Events: batch})
				require.NoError(t, svc.processBulkMessage(usageRollupCtx(), msg))
			}
			require.True(t, decimal.RequireFromString(tt.wantTotal).Equal(store.total("mtr_sum")), "got %s", store.total("mtr_sum"))
		})
	}
}

// Both consumers must record an event only for the meters whose filters and expression let it through,
// and an expression that fails must not cost the other meters the event.
func TestConsumersApplyFilterExpression(t *testing.T) {
	const peak = `event.hour >= 18 || event.hour < 5`
	const offPeak = `event.hour >= 5 && event.hour < 18`
	at := func(hour, minute int) time.Time { return time.Date(2026, 3, 10, hour, minute, 0, 0, time.UTC) }

	tests := []struct {
		name       string
		timestamp  time.Time
		properties map[string]interface{}
		want       []string
	}{
		{name: "minute before the first hour", timestamp: at(17, 59), want: []string{"mtr_off_peak"}},
		{name: "first hour", timestamp: at(18, 0), want: []string{"mtr_peak"}},
		{name: "past midnight", timestamp: at(2, 0), want: []string{"mtr_peak"}},
		{
			name:       "filters and expression must both match",
			timestamp:  at(18, 0),
			properties: map[string]interface{}{"model": "large"},
			want:       []string{"mtr_peak", "mtr_peak_large"},
		},
		{
			name:       "filter matches outside the hours",
			timestamp:  at(6, 0),
			properties: map[string]interface{}{"model": "large"},
			want:       []string{"mtr_off_peak"},
		},
		{
			name:       "property the failing expression needs",
			timestamp:  at(6, 0),
			properties: map[string]interface{}{"minutes": 6.5},
			want:       []string{"mtr_long_call", "mtr_off_peak"},
		},
	}
	for _, consumer := range []string{"single", "bulk"} {
		for _, tt := range tests {
			t.Run(consumer+"/"+tt.name, func(t *testing.T) {
				svc, _ := newUsageRollupConsumer(t, false)
				repo := &recordingMeterUsageRepo{}
				svc.meterUsageRepo = repo
				meters := testutil.NewInMemoryMeterStore()
				svc.MeterRepo = meters
				for _, m := range []*meter.Meter{
					{ID: "mtr_peak", FilterExpression: peak},
					{ID: "mtr_off_peak", FilterExpression: offPeak},
					{ID: "mtr_peak_large", FilterExpression: peak, Filters: []meter.Filter{{Key: "model", Values: []string{"large"}}}},
					{ID: "mtr_long_call", FilterExpression: `event.property("minutes") > 5`},
				} {
					m.EventName = "api_call"
					m.Aggregation = meter.Aggregation{Type: types.AggregationCount}
					m.BaseModel = types.BaseModel{TenantID: "tenant_on", Status: types.StatusPublished}
					require.NoError(t, meters.CreateMeter(usageRollupCtx(), m))
				}
				event := usageRollupEvent("e1", 1, false)
				event.Timestamp = tt.timestamp
				event.Properties = tt.properties

				if consumer == "single" {
					require.NoError(t, svc.processEvent(usageRollupCtx(), event))
				} else {
					batch := events.EventBatch{TenantID: "tenant_on", EnvironmentID: "env_1", Events: []*events.Event{event}}
					require.NoError(t, svc.processBulkMessage(usageRollupCtx(), scopedMsg(t, batch)))
				}

				var counted []string
				for _, record := range repo.inserted {
					counted = append(counted, record.MeterID)
				}
				require.ElementsMatch(t, tt.want, counted)
			})
		}
	}
}

func TestSingleConsumerUsageRollup(t *testing.T) {
	tests := []struct {
		name         string
		dedupEnabled bool
		events       []*events.Event
		wantTotal    string
	}{
		{
			name:         "a redelivery the dedup lock catches is not counted again",
			dedupEnabled: true,
			events:       []*events.Event{usageRollupEvent("e1", 2, false), usageRollupEvent("e1", 2, false)},
			wantTotal:    "2",
		},
		{
			name:         "force reprocess takes no lock and is still rolled up",
			dedupEnabled: true,
			events:       []*events.Event{usageRollupEvent("e1", 2, true)},
			wantTotal:    "2",
		},
		{
			name:         "dedup off still rolls up",
			dedupEnabled: false,
			events:       []*events.Event{usageRollupEvent("e1", 2, false)},
			wantTotal:    "2",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc, store := newUsageRollupConsumer(t, tt.dedupEnabled)
			for _, evt := range tt.events {
				require.NoError(t, svc.processEvent(usageRollupCtx(), evt))
			}
			require.True(t, decimal.RequireFromString(tt.wantTotal).Equal(store.total("mtr_sum")), "got %s", store.total("mtr_sum"))
		})
	}
}

type flakyMeterUsageRepo struct {
	events.MeterUsageRepository
	fail    bool
	records int
}

func (r *flakyMeterUsageRepo) BulkInsertMeterUsage(_ context.Context, records []*events.MeterUsage, _ int) error {
	if r.fail {
		return errors.New("insert failed")
	}
	r.records += len(records)
	return nil
}

func (s *MeterUsageTrackingSuite) TestDedupMarkerSetOnlyAfterWrite() {
	s.WithEnvironment("env_dedup")
	ctx := s.GetContext()
	s.Require().NoError(s.GetStores().MeterRepo.CreateMeter(ctx, &meter.Meter{
		ID:          "mtr_dedup",
		EventName:   "api_call",
		Aggregation: meter.Aggregation{Type: types.AggregationCount},
		BaseModel:   types.GetDefaultBaseModel(ctx),
	}))

	bulkMessage := func(id string) *message.Message {
		payload, err := json.Marshal(events.EventBatch{
			TenantID:      types.GetTenantID(ctx),
			EnvironmentID: "env_dedup",
			Events:        []*events.Event{{ID: id, EventName: "api_call"}, {ID: id, EventName: "api_call"}},
		})
		s.Require().NoError(err)
		return message.NewMessage("msg_"+id, payload)
	}

	tests := []struct {
		name    string
		process func(svc *meterUsageTrackingService, id string) error
	}{
		{"single", func(svc *meterUsageTrackingService, id string) error {
			return svc.processEvent(ctx, &events.Event{ID: id, EventName: "api_call"})
		}},
		{"bulk", func(svc *meterUsageTrackingService, id string) error {
			return svc.processBulkMessage(ctx, bulkMessage(id))
		}},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			id := "evt_dedup_" + tt.name
			key := cache.GenerateKey(ctx, cache.PrefixEvent, id)
			checker := s.GetLocker().(cache.KeyMarker)
			repo := &flakyMeterUsageRepo{fail: true}
			svc := &meterUsageTrackingService{
				ServiceParams: ServiceParams{
					Logger:    logger.NewNoopLogger(),
					Locker:    s.GetLocker(),
					MeterRepo: s.GetStores().MeterRepo,
					Config: &config.Configuration{
						MeterUsageTracking:     config.MeterUsageTrackingConfig{RedisDeduplicationEnabled: true},
						BulkMeterUsageTracking: config.BulkMeterUsageTrackingConfig{RedisDeduplicationEnabled: true},
					},
				},
				meterUsageRepo: repo,
			}

			s.Require().Error(tt.process(svc, id))
			held, err := checker.KeysExist(ctx, key)
			s.Require().NoError(err)
			s.False(held[0], "failed write must leave no marker")

			repo.fail = false
			s.Require().NoError(tt.process(svc, id))
			s.Equal(1, repo.records, "redelivery writes once")
			held, err = checker.KeysExist(ctx, key)
			s.Require().NoError(err)
			s.True(held[0])

			s.Require().NoError(tt.process(svc, id))
			s.Equal(1, repo.records, "marked event is skipped")
		})
	}
}

type stubTemporalService struct {
	temporalservice.TemporalService
}

func (s *MeterUsageTrackingSuite) TestScheduleUsageAlert_NonPositiveDelayThrottleTTL() {
	orig := usageAlertTemporalService
	usageAlertTemporalService = func() temporalservice.TemporalService { return stubTemporalService{} }
	defer func() { usageAlertTemporalService = orig }()

	s.WithEnvironment("env_usage_alert_ttl")
	ctx := s.GetContext()
	for name, delay := range map[string]time.Duration{"zero": 0, "negative": -time.Second} {
		s.Run(name, func() {
			locker := &recordingLocker{acquire: true}
			svc := &meterUsageTrackingService{ServiceParams: ServiceParams{
				Logger:       logger.NewNoopLogger(),
				SettingsRepo: s.GetStores().SettingsRepo,
				Locker:       locker,
				Config: &config.Configuration{UsageAlerts: config.UsageAlertsConfig{
					WalletAlertsEnabled: true,
					ScheduleDelay:       delay,
				}},
			}}
			svc.scheduleUsageAlertWorkflow(ctx, &customer.Customer{ID: "cust_ttl"})
			s.Equal([]time.Duration{defaultUsageAlertThrottleTTL}, locker.ttls)
		})
	}
}

type failingSettingsRepo struct {
	settings.Repository
}

func (failingSettingsRepo) GetByKey(context.Context, types.SettingKey) (*settings.Setting, error) {
	return nil, errors.New("settings unavailable")
}

func (s *MeterUsageTrackingSuite) TestScheduleUsageAlert_SettingsReadErrorKeepsThrottleLock() {
	orig := usageAlertTemporalService
	usageAlertTemporalService = func() temporalservice.TemporalService { return stubTemporalService{} }
	defer func() { usageAlertTemporalService = orig }()

	s.WithEnvironment("env_usage_alert_err")
	ctx := s.GetContext()
	locker := &recordingLocker{acquire: true}
	svc := &meterUsageTrackingService{ServiceParams: ServiceParams{
		Logger:       logger.NewNoopLogger(),
		SettingsRepo: failingSettingsRepo{},
		Locker:       locker,
		Config: &config.Configuration{UsageAlerts: config.UsageAlertsConfig{
			WalletAlertsEnabled: true,
			ScheduleDelay:       time.Minute,
		}},
	}}

	svc.scheduleUsageAlertWorkflow(ctx, &customer.Customer{ID: "cust_err"})

	s.Equal([]time.Duration{time.Minute}, locker.ttls)
	s.Equal(0, locker.releases, "read error must keep throttle lock")
}

func (s *MeterUsageTrackingSuite) TestScheduleUsageAlert_TenantFlagsOffKeepsThrottleLock() {
	orig := usageAlertTemporalService
	usageAlertTemporalService = func() temporalservice.TemporalService { return stubTemporalService{} }
	defer func() { usageAlertTemporalService = orig }()

	s.WithEnvironment("env_usage_alert")
	ctx := s.GetContext()
	locker := &recordingLocker{acquire: true}
	const delay = 5*time.Minute + 30*time.Second
	svc := &meterUsageTrackingService{ServiceParams: ServiceParams{
		Logger:       logger.NewNoopLogger(),
		SettingsRepo: s.GetStores().SettingsRepo,
		Locker:       locker,
		Config: &config.Configuration{UsageAlerts: config.UsageAlertsConfig{
			WalletAlertsEnabled:      true,
			SpendAlertsEnabled:       true,
			EntitlementAlertsEnabled: true,
			ScheduleDelay:            delay,
			StaleAfter:               time.Hour,
		}},
	}}

	svc.scheduleUsageAlertWorkflow(ctx, &customer.Customer{ID: "cust_1"})

	s.Equal([]time.Duration{delay}, locker.ttls)
	s.Equal(0, locker.releases, "throttle lock must not be released")

	svc.scheduleUsageAlertWorkflow(ctx, &customer.Customer{ID: "cust_2"})
	s.Equal([]time.Duration{delay, delay}, locker.ttls)
	s.Equal(0, locker.releases)
}

type markerLookupLocker struct {
	recordingLocker
	marked     map[string]bool
	lookupErr  error
	partial    bool
	lookups    [][]string
	markedKeys []string
}

func (m *markerLookupLocker) KeysExist(_ context.Context, keys ...string) ([]bool, error) {
	m.lookups = append(m.lookups, keys)
	if m.lookupErr != nil && !m.partial {
		return nil, m.lookupErr
	}
	exists := make([]bool, len(keys))
	for i, key := range keys {
		exists[i] = m.marked[key]
	}
	return exists, m.lookupErr
}

func (m *markerLookupLocker) MarkKeys(_ context.Context, _ time.Duration, keys ...string) error {
	m.markedKeys = append(m.markedKeys, keys...)
	return nil
}

type chunkRecordingRepo struct {
	events.MeterUsageRepository
	chunks  []int
	records int
}

func (r *chunkRecordingRepo) BulkInsertMeterUsage(_ context.Context, records []*events.MeterUsage, chunkSize int) error {
	r.chunks = append(r.chunks, chunkSize)
	r.records += len(records)
	return nil
}

func TestProcessBulkMessage_BatchedDedupLookup(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), types.DefaultTenantID), "env_test")
	key := func(id string) string { return cache.GenerateKey(ctx, cache.PrefixEvent, id) }

	tests := []struct {
		name         string
		ids          []string
		marked       []string
		lookupErr    error
		partial      bool
		wantInserted int
	}{
		{"repeat and marked ids skipped", []string{"e1", "e2", "e1", "e3"}, []string{"e2"}, nil, false, 2},
		{"lookup error fails open but drops repeats", []string{"e1", "e2", "e1"}, []string{"e2"}, errors.New("redis down"), false, 2},
		{"partial lookup error keeps markers read", []string{"e1", "e2", "e3"}, []string{"e2"}, errors.New("one master down"), true, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			meters := testutil.NewInMemoryMeterStore()
			require.NoError(t, meters.CreateMeter(ctx, &meter.Meter{
				ID:          "meter_api",
				EventName:   "api_call",
				Aggregation: meter.Aggregation{Type: types.AggregationCount},
				BaseModel:   types.GetDefaultBaseModel(ctx),
			}))
			locker := &markerLookupLocker{marked: map[string]bool{}, lookupErr: tt.lookupErr, partial: tt.partial}
			for _, id := range tt.marked {
				locker.marked[key(id)] = true
			}
			repo := &chunkRecordingRepo{}
			svc := &meterUsageTrackingService{
				ServiceParams: ServiceParams{
					Logger:    logger.NewNoopLogger(),
					Locker:    locker,
					MeterRepo: meters,
					Config: &config.Configuration{BulkMeterUsageTracking: config.BulkMeterUsageTrackingConfig{
						RedisDeduplicationEnabled: true,
						InsertChunkSize:           5000,
					}},
				},
				meterUsageRepo: repo,
			}

			batchEvents := make([]*events.Event, 0, len(tt.ids))
			wantKeys := make([]string, 0, len(tt.ids))
			for _, id := range tt.ids {
				batchEvents = append(batchEvents, &events.Event{ID: id, EventName: "api_call"})
				wantKeys = append(wantKeys, key(id))
			}
			payload, err := json.Marshal(events.EventBatch{TenantID: types.DefaultTenantID, EnvironmentID: "env_test", Events: batchEvents})
			require.NoError(t, err)

			require.NoError(t, svc.processBulkMessage(ctx, message.NewMessage("msg_batch", payload)))

			require.Len(t, locker.lookups, 1, "one marker lookup per batch")
			assert.ElementsMatch(t, lo.Uniq(wantKeys), locker.lookups[0])
			assert.Equal(t, tt.wantInserted, repo.records)
			assert.Equal(t, []int{5000}, repo.chunks)
		})
	}
}
