package service

import (
	"context"
	"sort"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/suite"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/meter"
	ierr "github.com/flexprice/flexprice/internal/errors"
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
	s.service = NewMeterService(s.store)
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
		{
			name: "filter_expression_saved",
			input: &dto.CreateMeterRequest{
				Name:             "Peak API Usage",
				EventName:        "api_request",
				Aggregation:      meter.Aggregation{Type: types.AggregationCount},
				FilterExpression: `event.timestamp.getHours("Asia/Kolkata") >= 18`,
				ResetUsage:       types.ResetUsageBillingPeriod,
			},
		},
		{
			name: "invalid_filter_expression",
			input: &dto.CreateMeterRequest{
				Name:             "Peak API Usage",
				EventName:        "api_request",
				Aggregation:      meter.Aggregation{Type: types.AggregationCount},
				FilterExpression: `event.timestamp.getHours("Asia/Kolkata")`,
				ResetUsage:       types.ResetUsageBillingPeriod,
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
				s.Equal(tc.input.FilterExpression, stored.FilterExpression)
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

func (s *MeterServiceSuite) TestUpdateMeter_FilterExpression() {
	const peak = `event.timestamp.getHours("Asia/Kolkata") >= 18`
	region := []meter.Filter{{Key: "region", Values: []string{"us"}}}
	regions := []meter.Filter{{Key: "region", Values: []string{"us", "eu"}}}

	tests := []struct {
		name           string
		req            dto.UpdateMeterRequest
		wantFilters    []meter.Filter
		wantExpression string
		wantErr        bool
	}{
		{
			name:           "replaces the expression and keeps the filters",
			req:            dto.UpdateMeterRequest{FilterExpression: lo.ToPtr(" is_peak == true\n")},
			wantFilters:    region,
			wantExpression: "is_peak == true",
		},
		{
			name:           "filters alone keep the expression",
			req:            dto.UpdateMeterRequest{Filters: []meter.Filter{{Key: "region", Values: []string{"eu"}}}},
			wantFilters:    regions,
			wantExpression: peak,
		},
		{
			name:        "an empty expression removes it",
			req:         dto.UpdateMeterRequest{FilterExpression: lo.ToPtr("")},
			wantFilters: region,
		},
		{
			name: "an invalid expression changes nothing",
			req: dto.UpdateMeterRequest{
				Filters:          []meter.Filter{{Key: "region", Values: []string{"eu"}}},
				FilterExpression: lo.ToPtr("event.timestamp.getHours("),
			},
			wantFilters:    region,
			wantExpression: peak,
			wantErr:        true,
		},
		{
			name:           "an empty update is refused",
			wantFilters:    region,
			wantExpression: peak,
			wantErr:        true,
		},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.store.Clear()
			s.Require().NoError(s.store.CreateMeter(s.ctx, &meter.Meter{
				ID:               "mtr_1",
				EventName:        "api_request",
				Aggregation:      meter.Aggregation{Type: types.AggregationCount},
				Filters:          region,
				FilterExpression: peak,
				BaseModel:        types.GetDefaultBaseModel(s.ctx),
			}))

			updated, err := s.service.UpdateMeter(s.ctx, "mtr_1", tt.req)
			if tt.wantErr {
				s.True(ierr.IsValidation(err), "got %v", err)
			} else {
				s.Require().NoError(err)
				s.Equal(tt.wantExpression, updated.FilterExpression)
				s.Equal(tt.wantFilters, updated.Filters)
			}

			stored, err := s.store.GetMeter(s.ctx, "mtr_1")
			s.Require().NoError(err)
			s.Equal(tt.wantExpression, stored.FilterExpression)
			s.Equal(tt.wantFilters, stored.Filters)
		})
	}
}
