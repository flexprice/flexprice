package service

import (
	"context"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/suite"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
)

type MeterServiceSuite struct {
	suite.Suite
	ctx     context.Context
	service MeterService
	store   *testutil.InMemoryMeterStore
}

func TestMeterService(t *testing.T) {
	suite.Run(t, new(MeterServiceSuite))
}

func (s *MeterServiceSuite) SetupTest() {
	s.ctx = testutil.SetupContext()
	s.store = testutil.NewInMemoryMeterStore()
	s.service = NewMeterService(testutil.NewMockPostgresClient(logger.NewNoopLogger()), s.store)
}

func (s *MeterServiceSuite) TestCreateMeter() {
	testCases := []struct {
		name          string
		input         *dto.CreateMeterRequest
		expectedError bool
	}{
		{
			name: "successful_meter_creation",
			input: &dto.CreateMeterRequest{
				Name:      "API Usage Counter",
				EventName: "api_request",
				Aggregation: meter.Aggregation{
					Type:  types.AggregationSum,
					Field: "duration_ms",
				},
				Filters:    []meter.Filter{},
				ResetUsage: types.ResetUsageBillingPeriod,
			},
			expectedError: false,
		},
		{
			// Bucketing moved to the price, but the meter field is deprecated,
			// not disabled: it still persists and still bills. Dropping it would
			// silently change what an existing integration is charged for. The
			// round-trip assertion below is what proves it survives.
			name: "bucket_size_honoured_on_new_meter",
			input: &dto.CreateMeterRequest{
				Name:      "Peak Storage Usage",
				EventName: "storage_usage",
				Aggregation: meter.Aggregation{
					Type:       types.AggregationMax,
					Field:      "storage_gb",
					BucketSize: types.WindowSizeHour,
				},
				Filters:    []meter.Filter{},
				ResetUsage: types.ResetUsageBillingPeriod,
			},
			expectedError: false,
		},
		{
			name: "time filter, stored with the full timezone name",
			input: &dto.CreateMeterRequest{
				Name:        "Peak tokens",
				EventName:   "tokens",
				Aggregation: meter.Aggregation{Type: types.AggregationCount},
				TimeFilter:  &types.MeterTimeFilter{Timezone: "IST", Windows: []types.TimeWindow{{Start: "08:00", End: "20:00"}}},
				ResetUsage:  types.ResetUsageBillingPeriod,
			},
		},
		{
			name: "time filter with effective_from",
			input: &dto.CreateMeterRequest{
				Name:        "Peak tokens",
				EventName:   "tokens",
				Aggregation: meter.Aggregation{Type: types.AggregationCount},
				TimeFilter:  dayWindow("08:00", "20:00", lo.ToPtr(clock.Now().Add(time.Hour))),
				ResetUsage:  types.ResetUsageBillingPeriod,
			},
			expectedError: true,
		},
		{
			name: "time filter without windows",
			input: &dto.CreateMeterRequest{
				Name:        "Peak tokens",
				EventName:   "tokens",
				Aggregation: meter.Aggregation{Type: types.AggregationCount},
				TimeFilter:  &types.MeterTimeFilter{Timezone: "Asia/Kolkata", Windows: []types.TimeWindow{}},
				ResetUsage:  types.ResetUsageBillingPeriod,
			},
			expectedError: true,
		},
		{
			name: "time filter on a weighted sum",
			input: &dto.CreateMeterRequest{
				Name:        "Peak storage",
				EventName:   "storage",
				Aggregation: meter.Aggregation{Type: types.AggregationWeightedSum, Field: "gb"},
				TimeFilter:  dayWindow("08:00", "20:00", nil),
				ResetUsage:  types.ResetUsageBillingPeriod,
			},
			expectedError: true,
		},
		{
			name:          "nil_meter",
			input:         nil,
			expectedError: true,
		},
		{
			name: "invalid_meter_missing_name",
			input: &dto.CreateMeterRequest{
				EventName: "api_request",
				Aggregation: meter.Aggregation{
					Type: types.AggregationSum,
				},
			},
			expectedError: true,
		},
		{
			name: "invalid_meter_missing_event_name",
			input: &dto.CreateMeterRequest{
				Name: "Test Meter",
				Aggregation: meter.Aggregation{
					Type: types.AggregationSum,
				},
			},
			expectedError: true,
		},
		{
			// Deprecated does not mean unvalidated: a honoured field still has to
			// be coherent. Bucketing a COUNT is meaningless, so meter.Validate
			// rejects it exactly as it did before the deprecation.
			name: "bucket_size_rejected_on_count_aggregation",
			input: &dto.CreateMeterRequest{
				Name:      "Invalid Bucket Usage",
				EventName: "usage",
				Aggregation: meter.Aggregation{
					Type:       types.AggregationCount,
					Field:      "value",
					BucketSize: types.WindowSizeHour,
				},
				Filters:    []meter.Filter{},
				ResetUsage: types.ResetUsageBillingPeriod,
			},
			expectedError: true,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			meter, err := s.service.CreateMeter(s.ctx, tc.input)
			if tc.expectedError {
				s.Error(err)
				return
			}
			s.NoError(err)

			if tc.input != nil {
				stored, err := s.store.GetMeter(s.ctx, meter.ID)
				s.NoError(err)
				s.Equal(tc.input.Name, stored.Name)
				s.Equal(tc.input.EventName, stored.EventName)
				s.Equal(tc.input.Aggregation, stored.Aggregation)
				if tc.input.TimeFilter != nil {
					s.Equal(types.MeterTimeFilters{*dayWindow("08:00", "20:00", nil)}, stored.TimeFilters)
				}
			}
		})
	}
}

func (s *MeterServiceSuite) TestGetMeter() {
	// Create test meter
	testMeter := meter.NewMeter("Test API Meter", "tenant-1", "test-user")
	testMeter.EventName = "api_request"
	testMeter.Aggregation = meter.Aggregation{
		Type:  types.AggregationSum,
		Field: "duration_ms",
	}
	testMeter.Filters = []meter.Filter{
		{
			Key:    "status",
			Values: []string{"success", "error"},
		},
		{
			Key:    "region",
			Values: []string{"us-east-1"},
		},
	}
	testMeter.BaseModel.Status = types.StatusPublished
	testMeter.ResetUsage = types.ResetUsageBillingPeriod

	err := s.store.CreateMeter(s.ctx, testMeter)
	s.NoError(err)

	result, err := s.service.GetMeter(s.ctx, testMeter.ID)
	s.NoError(err)
	s.Equal(testMeter.ID, result.ID)
	s.Equal(testMeter.Name, result.Name)
	s.Equal(testMeter.EventName, result.EventName)
	s.Equal(testMeter.Aggregation, result.Aggregation)
	s.Equal(testMeter.Filters, result.Filters)
}

func (s *MeterServiceSuite) TestGetAllMeters() {
	// Create test meters
	meters := []*meter.Meter{
		meter.NewMeter("First API Meter", "tenant-1", "test-user-1"),
		meter.NewMeter("Second API Meter", "tenant-1", "test-user-2"),
	}

	// Set required fields
	for _, m := range meters {
		m.EventName = "api_request"
		m.Aggregation = meter.Aggregation{
			Type:  types.AggregationSum,
			Field: "duration_ms",
		}
		m.Filters = []meter.Filter{
			{
				Key:    "status",
				Values: []string{"success"},
			},
		}
		m.BaseModel.Status = types.StatusPublished
		m.ResetUsage = types.ResetUsageBillingPeriod
		m.BaseModel = types.GetDefaultBaseModel(s.ctx)

		err := s.store.CreateMeter(s.ctx, m)
		s.NoError(err)
	}

	result, err := s.service.GetAllMeters(s.ctx)
	s.NoError(err)

	// Sort both expected and actual results by Name for comparison
	sortMetersByName(meters)
	sortMeterResponseByName(result.Items)

	s.Len(result.Items, 2)
	for i, m := range result.Items {
		s.Equal(meters[i].Name, m.Name)
		s.Equal("api_request", m.EventName)
		s.NotEmpty(m.Filters)
		s.Equal("status", m.Filters[0].Key)
	}
}

// TestListIncludesArchivedMeters ensures empty-status List returns published+archived
// (billing looks up meters by ID without an explicit status) and excludes deleted.
func (s *MeterServiceSuite) TestListIncludesArchivedMeters() {
	seed := func(name string, status types.Status) *meter.Meter {
		m := meter.NewMeter(name, types.GetTenantID(s.ctx), "test-user")
		m.EventName = "api_request"
		m.Aggregation = meter.Aggregation{Type: types.AggregationCount}
		m.Filters = []meter.Filter{}
		m.ResetUsage = types.ResetUsageBillingPeriod
		m.BaseModel = types.GetDefaultBaseModel(s.ctx)
		m.Status = status
		s.NoError(s.store.CreateMeter(s.ctx, m))
		return m
	}

	published := seed("Published Meter", types.StatusPublished)
	archived := seed("Archived Meter", types.StatusArchived)
	deleted := seed("Deleted Meter", types.StatusDeleted)

	filter := types.NewNoLimitMeterFilter()
	filter.MeterIDs = []string{published.ID, archived.ID, deleted.ID}

	got, err := s.store.List(s.ctx, filter)
	s.NoError(err)

	ids := make(map[string]types.Status, len(got))
	for _, m := range got {
		ids[m.ID] = m.Status
	}

	s.Equal(types.StatusPublished, ids[published.ID])
	s.Equal(types.StatusArchived, ids[archived.ID])
	_, hasDeleted := ids[deleted.ID]
	s.False(hasDeleted, "deleted meters must not appear in default List")
	s.Len(got, 2)
}

// Helper function to sort meters by Name
func sortMetersByName(meters []*meter.Meter) {
	sort.Slice(meters, func(i, j int) bool {
		return meters[i].Name < meters[j].Name
	})
}

func sortMeterResponseByName(meters []*dto.MeterResponse) {
	sort.Slice(meters, func(i, j int) bool {
		return meters[i].Name < meters[j].Name
	})
}

func (s *MeterServiceSuite) TestDisableMeter() {
	// Create test meter with a name
	testMeter := meter.NewMeter("Test Disable Meter", "tenant-1", "test-user") // Added name
	testMeter.EventName = "api_request"
	testMeter.BaseModel = types.BaseModel{
		Status: types.StatusPublished,
	}
	testMeter.Aggregation = meter.Aggregation{ // Add required fields
		Type:  types.AggregationSum,
		Field: "duration_ms",
	}
	testMeter.Filters = []meter.Filter{} // Initialize empty filters
	testMeter.ResetUsage = types.ResetUsageBillingPeriod

	err := s.store.CreateMeter(s.ctx, testMeter)
	s.NoError(err)

	testCases := []struct {
		name          string
		id            string
		expectedError bool
	}{
		{
			name:          "successful_disable",
			id:            testMeter.ID,
			expectedError: false,
		},
		{
			name:          "empty_id",
			id:            "",
			expectedError: true,
		},
		{
			name:          "non_existent_meter",
			id:            "non-existent",
			expectedError: true,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			err := s.service.DisableMeter(s.ctx, tc.id)
			if tc.expectedError {
				s.Error(err)
				return
			}
			s.NoError(err)

			// Verify meter is disabled
			meter, err := s.store.GetMeter(s.ctx, tc.id)
			s.NoError(err)
			s.Equal(types.StatusDeleted, meter.BaseModel.Status)
		})
	}
}

func dayWindow(start, end string, effectiveFrom *time.Time) *types.MeterTimeFilter {
	return &types.MeterTimeFilter{
		Timezone:      "Asia/Kolkata",
		Windows:       []types.TimeWindow{{Start: start, End: end}},
		EffectiveFrom: effectiveFrom,
	}
}

func (s *MeterServiceSuite) TestUpdateMeterTimeFilter() {
	model := []meter.Filter{{Key: "model", Values: []string{"large"}}}
	soon := clock.Now().Add(time.Minute)
	tomorrow := clock.Now().Add(24 * time.Hour).Truncate(time.Minute)
	first := *dayWindow("08:00", "20:00", nil)

	testCases := []struct {
		name        string
		aggregation types.AggregationType
		req         dto.UpdateMeterRequest
		wantErr     bool
		want        types.MeterTimeFilters
		wantFilters []meter.Filter
	}{
		{
			name:        "keeps the old window as history",
			req:         dto.UpdateMeterRequest{TimeFilter: dayWindow("09:00", "21:00", &tomorrow)},
			want:        types.MeterTimeFilters{first, *dayWindow("09:00", "21:00", &tomorrow)},
			wantFilters: model,
		},
		{
			name: "saves property and time filters together",
			req: dto.UpdateMeterRequest{
				Filters:    []meter.Filter{{Key: "region", Values: []string{"in"}}},
				TimeFilter: dayWindow("09:00", "21:00", &tomorrow),
			},
			want:        types.MeterTimeFilters{first, *dayWindow("09:00", "21:00", &tomorrow)},
			wantFilters: append(slices.Clone(model), meter.Filter{Key: "region", Values: []string{"in"}}),
		},
		{
			name:        "property filters leave the window alone",
			req:         dto.UpdateMeterRequest{Filters: []meter.Filter{{Key: "model", Values: []string{"small"}}}},
			want:        types.MeterTimeFilters{first},
			wantFilters: []meter.Filter{{Key: "model", Values: []string{"large", "small"}}},
		},
		{
			name: "a rejected window leaves the property filters alone",
			req: dto.UpdateMeterRequest{
				Filters:    []meter.Filter{{Key: "region", Values: []string{"in"}}},
				TimeFilter: dayWindow("09:00", "21:00", &soon),
			},
			wantErr:     true,
			want:        types.MeterTimeFilters{first},
			wantFilters: model,
		},
		{
			name:        "rejected on a weighted sum",
			aggregation: types.AggregationWeightedSum,
			req:         dto.UpdateMeterRequest{TimeFilter: dayWindow("09:00", "21:00", &tomorrow)},
			wantErr:     true,
			want:        types.MeterTimeFilters{first},
			wantFilters: model,
		},
	}
	for _, tc := range testCases {
		s.Run(tc.name, func() {
			id := types.GenerateUUIDWithPrefix(types.UUID_PREFIX_METER)
			s.Require().NoError(s.store.CreateMeter(s.ctx, &meter.Meter{
				ID:          id,
				Aggregation: meter.Aggregation{Type: tc.aggregation},
				Filters:     slices.Clone(model),
				TimeFilters: types.MeterTimeFilters{first},
			}))

			updated, err := s.service.UpdateMeter(s.ctx, id, tc.req)
			s.Require().Equal(tc.wantErr, err != nil, "error: %v", err)
			if !tc.wantErr {
				s.Equal(tc.want, updated.TimeFilters)
			}

			stored, err := s.store.GetMeter(s.ctx, id)
			s.Require().NoError(err)
			s.Equal(tc.want, stored.TimeFilters)
			s.Equal(tc.wantFilters, stored.Filters)
		})
	}
}

func (s *MeterServiceSuite) TestUpdateMeter() {
	testMeter := &meter.Meter{
		ID:      "test-meter-id",
		Name:    "Test Meter",
		Filters: []meter.Filter{{Key: "status", Values: []string{"active"}}},
	}
	err := s.store.CreateMeter(s.ctx, testMeter)
	s.Require().NoError(err)
	s.Require().NoError(s.store.CreateMeter(s.ctx, &meter.Meter{
		ID: "repeated",
		Filters: []meter.Filter{
			{Key: "region", Values: []string{"us", "eu"}},
			{Key: "region", Values: []string{"us"}},
			{Key: "region", Values: []string{"test"}, Exclude: true},
		},
	}))

	testCases := []struct {
		name            string
		id              string
		filters         []meter.Filter
		expectedError   bool
		expectedFilters []meter.Filter
	}{
		{
			name:    "extend every matching inclusion",
			id:      "repeated",
			filters: []meter.Filter{{Key: "region", Values: []string{"ca"}}},
			expectedFilters: []meter.Filter{
				{Key: "region", Values: []string{"us", "eu", "ca"}},
				{Key: "region", Values: []string{"us", "ca"}},
				{Key: "region", Values: []string{"test"}, Exclude: true},
			},
		},
		{
			name:          "add_new_filter",
			id:            "test-meter-id",
			filters:       []meter.Filter{{Key: "region", Values: []string{"us-east-1"}}},
			expectedError: false,
			expectedFilters: []meter.Filter{
				{Key: "status", Values: []string{"active"}},
				{Key: "region", Values: []string{"us-east-1"}},
			},
		},
		{
			name:          "add_existing_filter_value",
			id:            "test-meter-id",
			filters:       []meter.Filter{{Key: "status", Values: []string{"inactive"}}},
			expectedError: false,
			expectedFilters: []meter.Filter{
				{Key: "status", Values: []string{"active", "inactive"}},
				{Key: "region", Values: []string{"us-east-1"}},
			},
		},
		{
			name:          "add_duplicate_filter_value",
			id:            "test-meter-id",
			filters:       []meter.Filter{{Key: "status", Values: []string{"active"}}},
			expectedError: false,
			expectedFilters: []meter.Filter{
				{Key: "status", Values: []string{"active", "inactive"}}, // Ensure no duplicates
				{Key: "region", Values: []string{"us-east-1"}},
			},
		},
		{
			name:          "reject exclusion without values",
			id:            "test-meter-id",
			filters:       []meter.Filter{{Key: "status", Exclude: true}},
			expectedError: true,
		},
		{
			name:    "keep exclusion separate on the same key",
			id:      "test-meter-id",
			filters: []meter.Filter{{Key: "status", Values: []string{"inactive"}, Exclude: true}},
			expectedFilters: []meter.Filter{
				{Key: "status", Values: []string{"active", "inactive"}},
				{Key: "region", Values: []string{"us-east-1"}},
				{Key: "status", Values: []string{"inactive"}, Exclude: true},
			},
		},
		{
			name:          "empty_id",
			id:            "",
			filters:       []meter.Filter{{Key: "status", Values: []string{"inactive"}}},
			expectedError: true,
		},
		{
			name:          "non_existent_meter",
			id:            "non-existent-id",
			filters:       []meter.Filter{{Key: "status", Values: []string{"inactive"}}},
			expectedError: true,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			meter, err := s.service.UpdateMeter(s.ctx, tc.id, dto.UpdateMeterRequest{Filters: tc.filters})
			if tc.expectedError {
				s.Error(err)
				return
			}
			s.Require().NoError(err)
			s.Equal(tc.expectedFilters, meter.Filters)

			updatedMeter, err := s.store.GetMeter(s.ctx, tc.id)
			s.NoError(err)

			s.Equal(tc.expectedFilters, updatedMeter.Filters)
		})
	}
}
