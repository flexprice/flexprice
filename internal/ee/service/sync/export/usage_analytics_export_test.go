package export

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/commitment"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/group"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// inMemoryUsageAnalyticsGetter is a test double for UsageAnalyticsGetter.
type inMemoryUsageAnalyticsGetter struct {
	responses map[string]*dto.GetUsageAnalyticsResponse
	failures  map[string]error
	requests  []*dto.GetUsageAnalyticsRequest
}

func newInMemoryUsageAnalyticsGetter() *inMemoryUsageAnalyticsGetter {
	return &inMemoryUsageAnalyticsGetter{responses: make(map[string]*dto.GetUsageAnalyticsResponse)}
}

func (m *inMemoryUsageAnalyticsGetter) set(externalCustomerID string, resp *dto.GetUsageAnalyticsResponse) {
	m.responses[externalCustomerID] = resp
}

func (m *inMemoryUsageAnalyticsGetter) GetDetailedUsageAnalytics(_ context.Context, req *dto.GetUsageAnalyticsRequest) (*dto.GetUsageAnalyticsResponse, error) {
	m.requests = append(m.requests, req)
	if err := m.failures[req.CustomerID]; err != nil {
		return nil, err
	}
	if resp, ok := m.responses[req.ExternalCustomerID]; ok {
		return resp, nil
	}
	return &dto.GetUsageAnalyticsResponse{}, nil
}

// usageAnalyticsTestEnv bundles everything needed for a usage analytics export test.
type usageAnalyticsTestEnv struct {
	exporter        *UsageAnalyticsExporter
	customerStore   *testutil.InMemoryCustomerStore
	eventRepo       *testutil.InMemoryEventStore
	commitmentStore *testutil.InMemoryCommitmentStore
	lineItemStore   *testutil.InMemorySubscriptionLineItemStore
	analyticsGetter *inMemoryUsageAnalyticsGetter
	req             *dto.ExportRequest
	ctx             context.Context
	tenantID        string
	envID           string
	now             time.Time
	eventSeq        int
	lineItemSeq     int
}

func newUsageAnalyticsTestEnv(t *testing.T) *usageAnalyticsTestEnv {
	t.Helper()

	tenantID := "tenant-ua-1"
	envID := "env-ua-1"
	ctx := context.Background()
	ctx = types.SetTenantID(ctx, tenantID)
	ctx = types.SetEnvironmentID(ctx, envID)

	customerStore := testutil.NewInMemoryCustomerStore()
	eventRepo := testutil.NewInMemoryEventStore()
	lineItemStore := testutil.NewInMemorySubscriptionLineItemStore()
	analyticsGetter := newInMemoryUsageAnalyticsGetter()
	log := logger.NewNoopLogger()

	commitmentStore := testutil.NewInMemoryCommitmentStore()
	exporter := NewUsageAnalyticsExporter(customerStore, eventRepo, lineItemStore, commitmentStore, analyticsGetter, log)

	now := time.Now().UTC()
	req := &dto.ExportRequest{
		TenantID:   tenantID,
		EnvID:      envID,
		StartTime:  now.Add(-24 * time.Hour),
		EndTime:    now,
		EntityType: types.ScheduledTaskEntityTypeUsageAnalytics,
		JobConfig:  &types.S3JobConfig{},
	}

	return &usageAnalyticsTestEnv{
		exporter:        exporter,
		customerStore:   customerStore,
		eventRepo:       eventRepo,
		lineItemStore:   lineItemStore,
		commitmentStore: commitmentStore,
		analyticsGetter: analyticsGetter,
		req:             req,
		ctx:             ctx,
		tenantID:        tenantID,
		envID:           envID,
		now:             now,
	}
}

func (e *usageAnalyticsTestEnv) addCustomer(t *testing.T, id, externalID, name string, metadata map[string]string) *customer.Customer {
	t.Helper()
	c := &customer.Customer{
		ID:            id,
		ExternalID:    externalID,
		Name:          name,
		Metadata:      metadata,
		EnvironmentID: e.envID,
		BaseModel:     types.BaseModel{TenantID: e.tenantID, Status: types.StatusPublished, CreatedAt: e.now, UpdatedAt: e.now},
	}
	if err := e.customerStore.Create(e.ctx, c); err != nil {
		t.Fatalf("create customer %s: %v", id, err)
	}
	return c
}

func (e *usageAnalyticsTestEnv) setAnalytics(externalID string, items []dto.UsageAnalyticItem) {
	e.analyticsGetter.set(externalID, &dto.GetUsageAnalyticsResponse{Items: items})
}

func (e *usageAnalyticsTestEnv) addEvent(t *testing.T, externalCustomerID string, ts time.Time) {
	t.Helper()
	e.eventSeq++
	event := &events.Event{
		ID:                 fmt.Sprintf("evt-%s-%d", externalCustomerID, e.eventSeq),
		TenantID:           e.tenantID,
		EnvironmentID:      e.envID,
		ExternalCustomerID: externalCustomerID,
		EventName:          "usage_analytics_seed",
		Timestamp:          ts.UTC(),
		Properties:         map[string]any{},
	}
	if err := e.eventRepo.InsertEvent(e.ctx, event); err != nil {
		t.Fatalf("insert event for external customer %s: %v", externalCustomerID, err)
	}
}

func (e *usageAnalyticsTestEnv) addCommitmentTrueUpLineItem(t *testing.T, customerID string) {
	t.Helper()
	e.lineItemSeq++
	item := &subscription.SubscriptionLineItem{
		ID:                      fmt.Sprintf("sli-%s-%d", customerID, e.lineItemSeq),
		SubscriptionID:          fmt.Sprintf("sub-%s", customerID),
		CustomerID:              customerID,
		PriceID:                 "price-1",
		Currency:                "USD",
		BillingPeriod:           types.BILLING_PERIOD_MONTHLY,
		EnvironmentID:           e.envID,
		CommitmentTrueUpEnabled: true,
		BaseModel: types.BaseModel{
			TenantID:  e.tenantID,
			Status:    types.StatusPublished,
			CreatedAt: e.now,
			UpdatedAt: e.now,
		},
	}
	if err := e.lineItemStore.Create(e.ctx, item); err != nil {
		t.Fatalf("create commitment true-up line item for customer %s: %v", customerID, err)
	}
}

func (e *usageAnalyticsTestEnv) addPerPeriodCommitment(t *testing.T, customerID string) {
	t.Helper()
	method := types.CommitmentCollectionPerPeriod
	e.addCommitment(t, &commitment.Commitment{
		ID:               "cmt-" + customerID,
		CustomerID:       customerID,
		SubscriptionID:   "sub-" + customerID,
		Binding:          true,
		CollectionMethod: &method,
		StartDate:        e.req.StartTime,
		CommitmentStatus: types.CommitmentStatusActive,
	})
}

func (e *usageAnalyticsTestEnv) addCommitment(t *testing.T, c *commitment.Commitment) {
	t.Helper()
	c.BaseModel = types.GetDefaultBaseModel(e.ctx)
	c.EnvironmentID = e.envID
	if _, err := e.commitmentStore.Create(e.ctx, c); err != nil {
		t.Fatal(err)
	}
}

func TestUsageAnalyticsExporter_PrepareData(t *testing.T) {
	staticCols := []string{
		string(UsageAnalyticsCSVHeadersCustomerName),
		string(UsageAnalyticsCSVHeadersCustomerID),
		string(UsageAnalyticsCSVHeadersCustomerExternalID),
		string(UsageAnalyticsCSVHeadersStartTime),
		string(UsageAnalyticsCSVHeadersEndTime),
		string(UsageAnalyticsCSVHeadersFeatureName),
		string(UsageAnalyticsCSVHeadersFeatureID),
		string(UsageAnalyticsCSVHeadersFeatureGroupName),
		string(UsageAnalyticsCSVHeadersEventName),
		string(UsageAnalyticsCSVHeadersEventCount),
		string(UsageAnalyticsCSVHeadersAggregationField),
		string(UsageAnalyticsCSVHeadersTotalUsage),
		string(UsageAnalyticsCSVHeadersTotalCost),
		string(UsageAnalyticsCSVHeadersCurrency),
		string(UsageAnalyticsCSVHeadersSource),
	}

	tests := []struct {
		name      string
		setup     func(t *testing.T, env *usageAnalyticsTestEnv)
		wantCount int
		wantRows  int
		assertRow func(t *testing.T, headers []string, rows [][]string, env *usageAnalyticsTestEnv)
	}{
		{
			name:      "empty customers produces headers only",
			setup:     func(t *testing.T, env *usageAnalyticsTestEnv) {},
			wantCount: 0,
			wantRows:  0,
			assertRow: func(t *testing.T, headers []string, _ [][]string, _ *usageAnalyticsTestEnv) {
				for _, want := range staticCols {
					found := false
					for _, h := range headers {
						if h == want {
							found = true
							break
						}
					}
					if !found {
						t.Errorf("static header %q missing; got %v", want, headers)
					}
				}
			},
		},
		{
			name: "customer with events in window but no commitment true-up line item",
			setup: func(t *testing.T, env *usageAnalyticsTestEnv) {
				c := env.addCustomer(t, "cust-1", "ext-1", "Event Only Corp", nil)
				env.addEvent(t, c.ExternalID, env.req.StartTime.Add(1*time.Minute))
				env.setAnalytics(c.ExternalID, []dto.UsageAnalyticItem{
					{FeatureID: "feat-1", FeatureName: "API Calls", EventName: "api_call", EventCount: 3, TotalUsage: decimal.NewFromInt(3), TotalCost: decimal.NewFromInt(1), Currency: "USD"},
				})
			},
			wantCount: 1,
			wantRows:  1,
		},
		{
			name: "binding per-period commitment exports a true-up without events",
			setup: func(t *testing.T, env *usageAnalyticsTestEnv) {
				c := env.addCustomer(t, "cust-v2", "ext-v2", "Idle", nil)
				env.addPerPeriodCommitment(t, c.ID)
				env.setAnalytics(c.ExternalID, []dto.UsageAnalyticItem{
					{FeatureID: "gpu", TotalCost: decimal.NewFromInt(100), Currency: "USD"},
				})
			},
			wantCount: 1,
			wantRows:  1,
			assertRow: func(t *testing.T, headers []string, rows [][]string, _ *usageAnalyticsTestEnv) {
				if got := colVal(t, headers, rows[0], "total_cost"); got != "100" {
					t.Errorf("true-up cost = %s, want 100", got)
				}
			},
		},
		{
			name: "customer without events or commitment true-up produces no rows",
			setup: func(t *testing.T, env *usageAnalyticsTestEnv) {
				env.addCustomer(t, "cust-idle", "ext-idle", "Idle Corp", nil)
			},
			wantCount: 0,
			wantRows:  0,
		},
		{
			name: "customer with commitment true-up but empty analytics produces no rows",
			setup: func(t *testing.T, env *usageAnalyticsTestEnv) {
				c := env.addCustomer(t, "cust-ghost", "ext-ghost", "Ghost Corp", nil)
				env.addCommitmentTrueUpLineItem(t, c.ID)
				// No explicit setAnalytics call: getter returns empty Items by default.
			},
			wantCount: 0,
			wantRows:  0,
		},
		{
			name: "events and both commitment versions produce one customer row per feature",
			setup: func(t *testing.T, env *usageAnalyticsTestEnv) {
				c := env.addCustomer(t, "cust-2", "ext-2", "Acme Corp", nil)
				env.addEvent(t, c.ExternalID, env.req.StartTime.Add(1*time.Minute))
				env.addCommitmentTrueUpLineItem(t, c.ID)
				env.addPerPeriodCommitment(t, c.ID)
				env.setAnalytics(c.ExternalID, []dto.UsageAnalyticItem{
					{
						FeatureID:       "feat-1",
						FeatureName:     "API Calls",
						EventName:       "api_call",
						EventCount:      42,
						TotalUsage:      decimal.NewFromInt(42),
						TotalCost:       decimal.NewFromFloat(4.20),
						Currency:        "USD",
						AggregationType: types.AggregationCount,
					},
				})
			},
			wantCount: 1,
			wantRows:  1,
			assertRow: func(t *testing.T, headers []string, rows [][]string, env *usageAnalyticsTestEnv) {
				col := func(name string) string { return colVal(t, headers, rows[0], name) }
				if got := col(string(UsageAnalyticsCSVHeadersCustomerName)); got != "Acme Corp" {
					t.Errorf("customer_name: want Acme Corp got %q", got)
				}
				if got := col(string(UsageAnalyticsCSVHeadersCustomerID)); got != "cust-2" {
					t.Errorf("customer_id: want cust-2 got %q", got)
				}
				if got := col(string(UsageAnalyticsCSVHeadersCustomerExternalID)); got != "ext-2" {
					t.Errorf("customer_external_id: want ext-2 got %q", got)
				}
				if got := col(string(UsageAnalyticsCSVHeadersFeatureName)); got != "API Calls" {
					t.Errorf("feature_name: want 'API Calls' got %q", got)
				}
				if got := col(string(UsageAnalyticsCSVHeadersFeatureID)); got != "feat-1" {
					t.Errorf("feature_id: want feat-1 got %q", got)
				}
				if got := col(string(UsageAnalyticsCSVHeadersEventName)); got != "api_call" {
					t.Errorf("event_name: want api_call got %q", got)
				}
				if got := col(string(UsageAnalyticsCSVHeadersEventCount)); got != "42" {
					t.Errorf("event_count: want 42 got %q", got)
				}
				if got := col(string(UsageAnalyticsCSVHeadersTotalUsage)); got != "42" {
					t.Errorf("total_usage: want 42 got %q", got)
				}
				if got := col(string(UsageAnalyticsCSVHeadersTotalCost)); got != "4.2" {
					t.Errorf("total_cost: want 4.2 got %q", got)
				}
				if got := col(string(UsageAnalyticsCSVHeadersCurrency)); got != "USD" {
					t.Errorf("currency: want USD got %q", got)
				}
				if got := col(string(UsageAnalyticsCSVHeadersFeatureGroupName)); got != "" {
					t.Errorf("feature_group_name: want empty got %q", got)
				}
				if got := col(string(UsageAnalyticsCSVHeadersAggregationField)); got != string(types.AggregationCount) {
					t.Errorf("aggregation_field: want %q got %q", types.AggregationCount, got)
				}
			},
		},
		{
			name: "feature group name and aggregation field populated",
			setup: func(t *testing.T, env *usageAnalyticsTestEnv) {
				c := env.addCustomer(t, "cust-grp", "ext-grp", "Group Corp", nil)
				env.addCommitmentTrueUpLineItem(t, c.ID)
				env.setAnalytics(c.ExternalID, []dto.UsageAnalyticItem{
					{
						FeatureID:       "feat-grp",
						FeatureName:     "LLM Calls",
						EventName:       "llm_call",
						EventCount:      10,
						TotalUsage:      decimal.NewFromInt(10),
						TotalCost:       decimal.NewFromInt(1),
						Currency:        "USD",
						AggregationType: types.AggregationSum,
						Group:           &group.Group{ID: "grp-1", Name: "AI Features"},
					},
				})
			},
			wantCount: 1,
			wantRows:  1,
			assertRow: func(t *testing.T, headers []string, rows [][]string, _ *usageAnalyticsTestEnv) {
				col := func(name string) string { return colVal(t, headers, rows[0], name) }
				if got := col(string(UsageAnalyticsCSVHeadersFeatureGroupName)); got != "AI Features" {
					t.Errorf("feature_group_name: want 'AI Features' got %q", got)
				}
				if got := col(string(UsageAnalyticsCSVHeadersAggregationField)); got != string(types.AggregationSum) {
					t.Errorf("aggregation_field: want %q got %q", types.AggregationSum, got)
				}
			},
		},
		{
			name: "multiple customers multiple features produce one row each",
			setup: func(t *testing.T, env *usageAnalyticsTestEnv) {
				c1 := env.addCustomer(t, "cust-3", "ext-3", "Alpha Inc", nil)
				c2 := env.addCustomer(t, "cust-4", "ext-4", "Beta Ltd", nil)
				env.addCommitmentTrueUpLineItem(t, c1.ID)
				env.addCommitmentTrueUpLineItem(t, c2.ID)
				env.setAnalytics(c1.ExternalID, []dto.UsageAnalyticItem{
					{FeatureID: "feat-a", FeatureName: "Storage", EventName: "storage_write", EventCount: 10, TotalUsage: decimal.NewFromInt(10), TotalCost: decimal.NewFromInt(1), Currency: "USD"},
					{FeatureID: "feat-b", FeatureName: "Compute", EventName: "compute_run", EventCount: 5, TotalUsage: decimal.NewFromInt(5), TotalCost: decimal.NewFromFloat(0.5), Currency: "USD"},
				})
				env.setAnalytics(c2.ExternalID, []dto.UsageAnalyticItem{
					{FeatureID: "feat-a", FeatureName: "Storage", EventName: "storage_write", EventCount: 20, TotalUsage: decimal.NewFromInt(20), TotalCost: decimal.NewFromInt(2), Currency: "USD"},
				})
			},
			wantCount: 3,
			wantRows:  3,
		},
		{
			name: "customer metadata dynamic columns",
			setup: func(t *testing.T, env *usageAnalyticsTestEnv) {
				c := env.addCustomer(t, "cust-5", "ext-5", "Meta Corp", map[string]string{"plan_tier": "enterprise", "region": "us-east"})
				env.addCommitmentTrueUpLineItem(t, c.ID)
				env.setAnalytics(c.ExternalID, []dto.UsageAnalyticItem{
					{FeatureID: "feat-1", FeatureName: "API Calls", EventName: "api_call", EventCount: 100, TotalUsage: decimal.NewFromInt(100), TotalCost: decimal.NewFromInt(10), Currency: "USD"},
				})
				env.req.JobConfig = &types.S3JobConfig{
					ExportMetadataFields: types.ExportMetadataFields{
						{EntityType: types.ExportMetadataEntityTypeCustomer, FieldKey: "plan_tier", ColumnName: "Plan Tier"},
						{EntityType: types.ExportMetadataEntityTypeCustomer, FieldKey: "region", ColumnName: "Region"},
					},
				}
				if err := env.req.JobConfig.ExportMetadataFields.ValidateAndDefault(types.ScheduledTaskEntityTypeUsageAnalytics); err != nil {
					t.Fatalf("ValidateAndDefault: %v", err)
				}
			},
			wantCount: 1,
			wantRows:  1,
			assertRow: func(t *testing.T, headers []string, rows [][]string, _ *usageAnalyticsTestEnv) {
				col := func(name string) string { return colVal(t, headers, rows[0], name) }
				if got := col("Plan Tier"); got != "enterprise" {
					t.Errorf("Plan Tier: want enterprise got %q", got)
				}
				if got := col("Region"); got != "us-east" {
					t.Errorf("Region: want us-east got %q", got)
				}
			},
		},
		{
			name: "wallet metadata entity type rejected for usage analytics",
			setup: func(t *testing.T, env *usageAnalyticsTestEnv) {
				env.req.JobConfig = &types.S3JobConfig{
					ExportMetadataFields: types.ExportMetadataFields{
						{EntityType: types.ExportMetadataEntityTypeWallet, FieldKey: "tier", ColumnName: "Tier"},
					},
				}
			},
			wantCount: 0,
			wantRows:  0,
			assertRow: func(t *testing.T, headers []string, rows [][]string, env *usageAnalyticsTestEnv) {
				err := env.req.JobConfig.ExportMetadataFields.ValidateAndDefault(types.ScheduledTaskEntityTypeUsageAnalytics)
				if err == nil {
					t.Error("expected validation error for wallet entity_type on usage_analytics export, got nil")
				}
			},
		},
		{
			name: "source column populated when analytics returns source",
			setup: func(t *testing.T, env *usageAnalyticsTestEnv) {
				c := env.addCustomer(t, "cust-src", "ext-src", "Source Corp", nil)
				env.addCommitmentTrueUpLineItem(t, c.ID)
				env.setAnalytics(c.ExternalID, []dto.UsageAnalyticItem{
					{FeatureID: "feat-1", FeatureName: "LLM Calls", EventName: "llm_call", Source: "gemma4_389f6963-c14f-44d0-afc3-d7e89c6a5ab8", EventCount: 10, TotalUsage: decimal.NewFromInt(10), TotalCost: decimal.NewFromInt(1), Currency: "USD"},
					{FeatureID: "feat-1", FeatureName: "LLM Calls", EventName: "llm_call", Source: "gpt4o_7a2b1c3d-beef-cafe-dead-000000000001", EventCount: 5, TotalUsage: decimal.NewFromInt(5), TotalCost: decimal.NewFromFloat(0.5), Currency: "USD"},
				})
			},
			wantCount: 2,
			wantRows:  2,
			assertRow: func(t *testing.T, headers []string, rows [][]string, _ *usageAnalyticsTestEnv) {
				sources := make(map[string]bool)
				for _, row := range rows {
					sources[colVal(t, headers, row, string(UsageAnalyticsCSVHeadersSource))] = true
				}
				for _, want := range []string{"gemma4_389f6963-c14f-44d0-afc3-d7e89c6a5ab8", "gpt4o_7a2b1c3d-beef-cafe-dead-000000000001"} {
					if !sources[want] {
						t.Errorf("source %q not found in rows", want)
					}
				}
			},
		},
		{
			name: "missing metadata key produces empty cell",
			setup: func(t *testing.T, env *usageAnalyticsTestEnv) {
				c := env.addCustomer(t, "cust-6", "ext-6", "Sparse Corp", map[string]string{"plan_tier": "starter"})
				env.addCommitmentTrueUpLineItem(t, c.ID)
				env.setAnalytics(c.ExternalID, []dto.UsageAnalyticItem{
					{FeatureID: "feat-1", FeatureName: "API Calls", EventName: "api_call", EventCount: 1, TotalUsage: decimal.NewFromInt(1), TotalCost: decimal.NewFromFloat(0.1), Currency: "USD"},
				})
				env.req.JobConfig = &types.S3JobConfig{
					ExportMetadataFields: types.ExportMetadataFields{
						{EntityType: types.ExportMetadataEntityTypeCustomer, FieldKey: "plan_tier", ColumnName: "Plan Tier"},
						{EntityType: types.ExportMetadataEntityTypeCustomer, FieldKey: "nonexistent_key", ColumnName: "Missing"},
					},
				}
				if err := env.req.JobConfig.ExportMetadataFields.ValidateAndDefault(types.ScheduledTaskEntityTypeUsageAnalytics); err != nil {
					t.Fatalf("ValidateAndDefault: %v", err)
				}
			},
			wantCount: 1,
			wantRows:  1,
			assertRow: func(t *testing.T, headers []string, rows [][]string, _ *usageAnalyticsTestEnv) {
				col := func(name string) string { return colVal(t, headers, rows[0], name) }
				if got := col("Plan Tier"); got != "starter" {
					t.Errorf("Plan Tier: want starter got %q", got)
				}
				if got := col("Missing"); got != "" {
					t.Errorf("Missing: want empty string got %q", got)
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := newUsageAnalyticsTestEnv(t)
			tc.setup(t, env)

			// Skip PrepareData for the validation-only test case
			if tc.name == "wallet metadata entity type rejected for usage analytics" {
				if tc.assertRow != nil {
					tc.assertRow(t, nil, nil, env)
				}
				return
			}

			csvBytes, count, err := env.exporter.PrepareData(env.ctx, env.req)
			if err != nil {
				t.Fatalf("PrepareData: %v", err)
			}
			if count != tc.wantCount {
				t.Errorf("record count: want %d got %d", tc.wantCount, count)
			}

			headers, rows := parseCSVOutput(t, csvBytes)
			if len(rows) != tc.wantRows {
				t.Fatalf("row count: want %d got %d", tc.wantRows, len(rows))
			}

			if tc.assertRow != nil {
				tc.assertRow(t, headers, rows, env)
			}
		})
	}
}

func TestUsageAnalyticsExporter_AnalyticsFailure(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failID   string
		filtered bool
		wantIDs  []string
	}{
		{name: "v2 timeout keeps other rows", failID: "v2", wantIDs: []string{"v1", "usage"}},
		{name: "v1 timeout keeps other rows", failID: "v1", wantIDs: []string{"v2", "usage"}},
		{name: "usage timeout keeps both commitments", failID: "usage", wantIDs: []string{"v1", "v2"}},
		{name: "only selected customer times out leaving headers", failID: "v2", filtered: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newUsageAnalyticsTestEnv(t)
			for _, id := range []string{"usage", "v1", "v2"} {
				c := env.addCustomer(t, id, "ext-"+id, id, nil)
				env.setAnalytics(c.ExternalID, []dto.UsageAnalyticItem{{FeatureID: "api"}})
			}
			env.addEvent(t, "ext-usage", env.req.StartTime.Add(time.Minute))
			env.addCommitmentTrueUpLineItem(t, "v1")
			env.addPerPeriodCommitment(t, "v2")
			env.analyticsGetter.failures = map[string]error{tc.failID: context.DeadlineExceeded}
			if tc.filtered {
				env.req.SourceConfig = &types.ExportSourceConfig{CustomerFilter: &types.CustomerFilter{CustomerIDs: []string{tc.failID}}}
			}

			data, count, err := env.exporter.PrepareData(env.ctx, env.req)
			require.NoError(t, err)
			require.Equal(t, len(tc.wantIDs), count)
			header, rows := parseCSVOutput(t, data)
			require.Contains(t, header, "customer_id")
			var ids []string
			for _, row := range rows {
				ids = append(ids, colVal(t, header, row, "customer_id"))
			}
			require.ElementsMatch(t, tc.wantIDs, ids)
		})
	}
}

func TestUsageAnalyticsExporter_CommitmentWindow(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 1)
	before := start.Add(-time.Hour)
	during := start.Add(time.Hour)
	perPeriod := types.CommitmentCollectionPerPeriod
	billingTerms := types.CommitmentCollectionBillingTerms

	tests := []struct {
		name       string
		from       time.Time
		until      *time.Time
		terminated *time.Time
		method     *types.CommitmentCollectionMethod
		want       bool
	}{
		{name: "ended at start", from: before, until: &start, method: &perPeriod},
		{name: "starts at end", from: end, method: &perPeriod},
		{name: "terminated at start", from: before, terminated: &start, method: &perPeriod},
		{name: "terminated before taking effect", from: during, terminated: &during, method: &perPeriod},
		{name: "terminated during window", from: before, terminated: &during, method: &perPeriod, want: true},
		{name: "nonbinding", from: before},
		{name: "billing terms", from: before, method: &billingTerms},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newUsageAnalyticsTestEnv(t)
			c := e.addCustomer(t, "cust-1", "ext-1", "Idle", nil)
			status := types.CommitmentStatusActive
			if tc.terminated != nil {
				status = types.CommitmentStatusTerminated
			}
			e.addCommitment(t, &commitment.Commitment{
				ID:               "cmt-1",
				CustomerID:       c.ID,
				SubscriptionID:   "sub-1",
				Binding:          tc.method != nil,
				CollectionMethod: tc.method,
				StartDate:        tc.from,
				EndDate:          tc.until,
				TerminatedAt:     tc.terminated,
				CommitmentStatus: status,
			})

			e.req.StartTime, e.req.EndTime = start, end
			customers, _, err := e.exporter.resolveExportCustomers(e.ctx, e.req)
			if err != nil {
				t.Fatal(err)
			}
			if (len(customers) > 0) != tc.want {
				t.Errorf("got %d customers, want inclusion = %t", len(customers), tc.want)
			}
		})
	}
}

// TestGetDistinctCustomerIDsWithCommitmentTrueUp_BucketLevel verifies the customer
// sweep that drives the export (so zero-event true-up customers are still billed)
// keys off true-up enabled at EITHER the line-item level or on any commitment time
// bucket — not just the top-level commitment_true_up_enabled flag.
func TestGetDistinctCustomerIDsWithCommitmentTrueUp_BucketLevel(t *testing.T) {
	tests := []struct {
		name        string
		topTrueUp   bool
		buckets     types.TimeOfDayBuckets
		wantInclude bool
	}{
		{
			name:        "top-level true-up is included",
			topTrueUp:   true,
			wantInclude: true,
		},
		{
			name:      "bucket-level-only true-up is included",
			topTrueUp: false,
			buckets: types.TimeOfDayBuckets{
				{ID: "b1", Start: types.Bucket{Hour: 9}, End: types.Bucket{Hour: 12}, TrueUpEnabled: true},
			},
			wantInclude: true,
		},
		{
			name:      "no true-up anywhere is excluded",
			topTrueUp: false,
			buckets: types.TimeOfDayBuckets{
				{ID: "b1", Start: types.Bucket{Hour: 9}, End: types.Bucket{Hour: 12}, TrueUpEnabled: false},
			},
			wantInclude: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			ctx = types.SetTenantID(ctx, "tenant-x")
			ctx = types.SetEnvironmentID(ctx, "env-x")
			store := testutil.NewInMemorySubscriptionLineItemStore()

			err := store.Create(ctx, &subscription.SubscriptionLineItem{
				ID: "li-1", CustomerID: "cust-1", SubscriptionID: "sub-1", PriceID: "p1",
				EnvironmentID: "env-x", BillingPeriod: types.BILLING_PERIOD_MONTHLY,
				CommitmentTrueUpEnabled: tc.topTrueUp, CommitmentTimeBuckets: tc.buckets,
				BaseModel: types.BaseModel{TenantID: "tenant-x", Status: types.StatusPublished},
			})
			if err != nil {
				t.Fatalf("create line item: %v", err)
			}

			ids, err := store.GetDistinctCustomerIDsWithCommitmentTrueUp(ctx)
			if err != nil {
				t.Fatalf("GetDistinctCustomerIDsWithCommitmentTrueUp: %v", err)
			}

			included := slices.Contains(ids, "cust-1")
			if included != tc.wantInclude {
				t.Errorf("customer included = %v, want %v (ids=%v)", included, tc.wantInclude, ids)
			}
		})
	}
}

// TestUsageAnalyticsExport_DoesNotGroupBySource guards the export's cost
// correctness: analytics skips commitment on source-fanned rows, and forcing it
// on multi-counts the true-up once per source.
func TestUsageAnalyticsExport_DoesNotGroupBySource(t *testing.T) {
	env := newUsageAnalyticsTestEnv(t)
	c := env.addCustomer(t, "cust-gb", "ext-gb", "GroupBy Corp", nil)
	env.addCommitmentTrueUpLineItem(t, c.ID)

	if _, _, err := env.exporter.PrepareData(env.ctx, env.req); err != nil {
		t.Fatalf("PrepareData: %v", err)
	}

	if len(env.analyticsGetter.requests) == 0 {
		t.Fatal("expected at least one analytics request")
	}
	for _, req := range env.analyticsGetter.requests {
		if req.ForceApplyCommitment {
			t.Error("export must not set ForceApplyCommitment")
		}
		if req.CustomerID != c.ID {
			t.Errorf("export must resolve by customer id, got %q", req.CustomerID)
		}
		for _, g := range req.GroupBy {
			if g == "source" || strings.HasPrefix(g, "properties.") {
				t.Fatalf("export must not group by %q; group_by=%v", g, req.GroupBy)
			}
		}
	}
}
