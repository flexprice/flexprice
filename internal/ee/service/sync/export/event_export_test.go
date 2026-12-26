package export

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/gocarina/gocsv"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// MeterUsageEventsExporter reads meter_usage, which has no price, subscription or feature IDs:
// SubscriptionID, SubLineItemID, PriceID, CustomerID, FeatureID, PeriodID and
// ProvisionalUsageCharges are emitted empty, and the CSV header stays unchanged.

func newExporterWithMeterUsage(t *testing.T) (*MeterUsageEventsExporter, *testutil.InMemoryMeterUsageStore) {
	t.Helper()
	muStore := testutil.NewInMemoryMeterUsageStore()
	log := logger.NewNoopLogger()
	return NewMeterUsageEventsExporter(muStore, testutil.NewInMemoryPriceStore(), nil, nil, nil, log), muStore
}

func exportRequest(tenantID, envID string, now time.Time) *dto.ExportRequest {
	return &dto.ExportRequest{
		TenantID:   tenantID,
		EnvID:      envID,
		StartTime:  now.Add(-time.Hour),
		EndTime:    now.Add(time.Hour),
		EntityType: types.ScheduledTaskEntityTypeEvents,
		JobConfig:  &types.S3JobConfig{},
	}
}

func seedMeterUsage(t *testing.T, ctx context.Context, store *testutil.InMemoryMeterUsageStore, tenantID, envID string, now time.Time, id string, qty int64) {
	t.Helper()
	rec := &events.MeterUsage{
		Event: events.Event{
			ID:                 id,
			TenantID:           tenantID,
			EnvironmentID:      envID,
			EventName:          "test_event",
			Source:             "test",
			Timestamp:          now,
			IngestedAt:         now,
			ExternalCustomerID: "cust-1",
			Properties:         map[string]interface{}{"k": "v"},
		},
		MeterID:    "meter-1",
		QtyTotal:   decimal.NewFromInt(qty),
		UniqueHash: fmt.Sprintf("hash-%s", id),
	}
	if err := store.BulkInsertMeterUsage(ctx, []*events.MeterUsage{rec}, 0); err != nil {
		t.Fatalf("seed meter_usage: %v", err)
	}
}

// TestMeterUsageEventsExporter_PrepareData_MapsMeterUsageRow verifies a single meter_usage row
// is converted to one CSV record with the correct field mapping, and that
// feature_usage-only columns are emitted blank (behavior contract above).
func TestMeterUsageEventsExporter_PrepareData_MapsMeterUsageRow(t *testing.T) {
	tenantID := "tenant-1"
	envID := "env-1"
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), tenantID), envID)
	now := time.Now().UTC()

	exporter, store := newExporterWithMeterUsage(t)
	seedMeterUsage(t, ctx, store, tenantID, envID, now, "usage-1", 3)

	csvBytes, count, err := exporter.PrepareData(ctx, exportRequest(tenantID, envID, now))
	if err != nil {
		t.Fatalf("PrepareData: %v", err)
	}
	if count != 1 {
		t.Errorf("expected 1 record, got %d", count)
	}

	var records []*FeatureUsageCSV
	if err := gocsv.UnmarshalBytes(csvBytes, &records); err != nil {
		t.Fatalf("Unmarshal CSV: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("expected 1 CSV record, got %d", len(records))
	}
	got := records[0]
	if got.ID != "usage-1" {
		t.Errorf("ID: want usage-1, got %q", got.ID)
	}
	if got.MeterID != "meter-1" {
		t.Errorf("MeterID: want meter-1, got %q", got.MeterID)
	}
	if got.QtyTotal != "3" {
		t.Errorf("QtyTotal: want 3, got %q", got.QtyTotal)
	}
	if got.ExternalCustomerID != "cust-1" {
		t.Errorf("ExternalCustomerID: want cust-1, got %q", got.ExternalCustomerID)
	}
	if got.EventName != "test_event" {
		t.Errorf("EventName: want test_event, got %q", got.EventName)
	}
	if got.UniqueHash != "hash-usage-1" {
		t.Errorf("UniqueHash: want hash-usage-1, got %q", got.UniqueHash)
	}
}

// TestMeterUsageEventsExporter_PrepareData_LeavesFeatureUsageOnlyColumnsBlank locks in the
// behavior that price/subscription/feature/customer columns are emitted blank
// under the meter_usage pipeline. If cost derivation is re-added later, this
// test must be updated in the same PR.
func TestMeterUsageEventsExporter_PrepareData_LeavesFeatureUsageOnlyColumnsBlank(t *testing.T) {
	tenantID := "tenant-2"
	envID := "env-2"
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), tenantID), envID)
	now := time.Now().UTC()

	exporter, store := newExporterWithMeterUsage(t)
	seedMeterUsage(t, ctx, store, tenantID, envID, now, "usage-2", 5)

	csvBytes, _, err := exporter.PrepareData(ctx, exportRequest(tenantID, envID, now))
	if err != nil {
		t.Fatalf("PrepareData: %v", err)
	}
	var records []*FeatureUsageCSV
	if err := gocsv.UnmarshalBytes(csvBytes, &records); err != nil {
		t.Fatalf("Unmarshal CSV: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("expected 1 CSV record, got %d", len(records))
	}
	blank := map[string]string{
		"SubscriptionID":          records[0].SubscriptionID,
		"SubLineItemID":           records[0].SubLineItemID,
		"PriceID":                 records[0].PriceID,
		"CustomerID":              records[0].CustomerID,
		"FeatureID":               records[0].FeatureID,
		"PeriodID":                records[0].PeriodID,
		"ProvisionalUsageCharges": records[0].ProvisionalUsageCharges,
	}
	for field, v := range blank {
		if v != "" {
			t.Errorf("%s: want empty (not derivable from meter_usage), got %q", field, v)
		}
	}
}

// TestMeterUsageEventsExporter_CSVHeadersStable verifies the CSV schema is stable —
// downstream consumers depend on the header row not changing across releases,
// including the provisional_usage_charges column (kept in the schema even
// though the value is currently blank).
func TestMeterUsageEventsExporter_CSVHeadersStable(t *testing.T) {
	tenantID := "tenant-3"
	envID := "env-3"
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), tenantID), envID)
	now := time.Now().UTC()

	exporter, _ := newExporterWithMeterUsage(t)
	csvBytes, _, err := exporter.PrepareData(ctx, exportRequest(tenantID, envID, now))
	if err != nil {
		t.Fatalf("PrepareData: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(csvBytes)), "\n")
	if len(lines) < 1 {
		t.Fatalf("expected at least a header line")
	}
	headers := lines[0]
	expected := []string{
		"id", "tenant_id", "environment_id", "external_customer_id", "customer_id",
		"subscription_id", "sub_line_item_id", "price_id", "meter_id", "feature_id",
		"event_name", "source", "timestamp", "ingested_at", "period_id",
		"qty_total", "provisional_usage_charges", "properties", "unique_hash",
	}
	for _, col := range expected {
		if !strings.Contains(headers, col) {
			t.Errorf("expected CSV headers to include %q, got: %s", col, headers)
		}
	}
}

// TestMeterUsageEventsExporter_PrepareData_EmptyProducesHeaderOnly verifies that an empty
// data set still produces a header-only CSV with count=0 — downstream jobs
// must not choke on the sentinel empty export.
func TestMeterUsageEventsExporter_PrepareData_EmptyProducesHeaderOnly(t *testing.T) {
	tenantID := "tenant-4"
	envID := "env-4"
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), tenantID), envID)
	now := time.Now().UTC()

	exporter, _ := newExporterWithMeterUsage(t)
	csvBytes, count, err := exporter.PrepareData(ctx, exportRequest(tenantID, envID, now))
	if err != nil {
		t.Fatalf("PrepareData: %v", err)
	}
	if count != 0 {
		t.Errorf("expected 0 records, got %d", count)
	}
	lines := strings.Split(strings.TrimSpace(string(csvBytes)), "\n")
	if len(lines) != 1 {
		t.Errorf("expected exactly 1 line (header), got %d: %q", len(lines), lines)
	}
}

// TestMeterUsageEventsExporter_PrepareData_BatchesAcrossPages seeds more than a
// page of rows sharing id and timestamp, in customer pairs per meter, offset
// so a page boundary splits a pair, plus a row on the previous UTC day. Paging
// must split days and key on both customer and meter.
func TestMeterUsageEventsExporter_PrepareData_BatchesAcrossPages(t *testing.T) {
	tenantID := "tenant-5"
	envID := "env-5"
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), tenantID), envID)
	now := time.Date(2026, 12, 10, 0, 30, 0, 0, time.UTC)

	exporter, store := newExporterWithMeterUsage(t)
	const total = eventExportPageSize + 2
	records := make([]*events.MeterUsage, 0, total)
	for i := 0; i < total; i++ {
		id := "usage-shared"
		ts := now
		if i == 0 {
			id = "usage-prev-day"
			ts = now.Add(-50 * time.Minute)
		}
		records = append(records, &events.MeterUsage{
			Event: events.Event{
				ID:                 id,
				TenantID:           tenantID,
				EnvironmentID:      envID,
				EventName:          "batched_event",
				Timestamp:          ts,
				IngestedAt:         now,
				ExternalCustomerID: fmt.Sprintf("cust-%d", i%2),
				Properties:         map[string]interface{}{},
			},
			MeterID:    fmt.Sprintf("meter-%05d", (i+1)/2),
			QtyTotal:   decimal.NewFromInt(1),
			UniqueHash: fmt.Sprintf("hash-%d", i),
		})
	}
	if err := store.BulkInsertMeterUsage(ctx, records, 0); err != nil {
		t.Fatalf("seed: %v", err)
	}

	csvBytes, count, err := exporter.PrepareData(ctx, exportRequest(tenantID, envID, now))
	if err != nil {
		t.Fatalf("PrepareData: %v", err)
	}
	if count != total {
		t.Errorf("expected %d records across pages, got %d", total, count)
	}
	// Batches are written one at a time; the header must appear once, not per batch.
	var parsed []*FeatureUsageCSV
	if err := gocsv.UnmarshalBytes(csvBytes, &parsed); err != nil {
		t.Fatalf("Unmarshal CSV: %v", err)
	}
	if len(parsed) != total {
		t.Errorf("expected %d CSV rows, got %d", total, len(parsed))
	}
	seen := make(map[string]bool, len(parsed))
	for _, r := range parsed {
		if r.ID == "id" {
			t.Fatalf("header row repeated inside the CSV")
		}
		key := r.ID + "/" + r.ExternalCustomerID + "/" + r.MeterID
		if seen[key] {
			t.Fatalf("row %s exported twice", key)
		}
		seen[key] = true
	}
	if parsed[len(parsed)-1].ID != "usage-prev-day" {
		t.Errorf("expected previous day's row last, got %s", parsed[len(parsed)-1].ID)
	}
}

func TestExportDays(t *testing.T) {
	day := func(d, h int) time.Time { return time.Date(2026, 12, d, h, 0, 0, 0, time.UTC) }
	tests := []struct {
		name       string
		start, end time.Time
		want       [][2]time.Time
	}{
		{"inside one day", day(10, 2), day(10, 5), [][2]time.Time{{day(10, 2), day(10, 5)}}},
		{"whole day", day(10, 0), day(11, 0), [][2]time.Time{{day(10, 0), day(11, 0)}}},
		{"crosses midnight newest first", day(9, 22), day(10, 3), [][2]time.Time{{day(10, 0), day(10, 3)}, {day(9, 22), day(10, 0)}}},
		{"empty window", day(10, 0), day(10, 0), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, exportDays(tt.start, tt.end))
		})
	}
}

type countOverrideMeterUsageRepo struct {
	events.MeterUsageRepository
	count      int
	fetchCalls int
}

func (r *countOverrideMeterUsageRepo) CountMeterUsageForExport(context.Context, time.Time, time.Time, []string) (int, error) {
	return r.count, nil
}

func (r *countOverrideMeterUsageRepo) GetMeterUsageForExport(ctx context.Context, startTime, endTime time.Time, externalCustomerIDs []string, batchSize int, after *events.MeterUsageExportCursor) ([]*events.MeterUsage, error) {
	r.fetchCalls++
	return r.MeterUsageRepository.GetMeterUsageForExport(ctx, startTime, endTime, externalCustomerIDs, batchSize, after)
}

// TestMeterUsageEventsExporter_PrepareData_RejectsOverVolumeLimit verifies the cheap count
// gate fails closed before any paged meter_usage fetch.
func TestMeterUsageEventsExporter_PrepareData_RejectsOverVolumeLimit(t *testing.T) {
	tenantID := "tenant-volume"
	envID := "env-volume"
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), tenantID), envID)
	now := time.Now().UTC()

	store := testutil.NewInMemoryMeterUsageStore()
	repo := &countOverrideMeterUsageRepo{
		MeterUsageRepository: store,
		count:                maxExportRows + 1,
	}
	exporter := NewMeterUsageEventsExporter(repo, testutil.NewInMemoryPriceStore(), nil, nil, nil, logger.NewNoopLogger())

	_, _, err := exporter.PrepareData(ctx, exportRequest(tenantID, envID, now))
	if err == nil {
		t.Fatal("expected volume limit error")
	}
	if repo.fetchCalls != 0 {
		t.Fatalf("expected no paged fetches after volume rejection, got %d", repo.fetchCalls)
	}
}

func TestEventsExporter_WriteData(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant-1"), "env-1")
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	store := testutil.NewInMemoryEventStore()
	exporter := NewEventsExporter(store, nil, logger.NewNoopLogger())
	request := &dto.ExportRequest{TenantID: "tenant-1", EnvID: "env-1", StartTime: start, EndTime: end, EntityType: types.ScheduledTaskEntityTypeRawEvents}

	var buf strings.Builder
	count, err := exporter.WriteData(ctx, request, &buf)
	if err != nil || count != 0 || !strings.HasPrefix(buf.String(), "id,tenant_id,environment_id,external_customer_id,customer_id,event_name,source,timestamp,ingested_at,properties") {
		t.Fatalf("empty export: count=%d err=%v csv=%q", count, err, buf.String())
	}

	// More than a page of events share one timestamp so paging must tie-break on id; one sits on each window edge.
	seeded := make([]*events.Event, 0, eventExportPageSize+3)
	for i := 0; i < eventExportPageSize+1; i++ {
		seeded = append(seeded, &events.Event{ID: fmt.Sprintf("evt-%05d", i), TenantID: "tenant-1", EnvironmentID: "env-1", EventName: "api_call", Source: "sdk", ExternalCustomerID: "cust-1", CustomerID: "cus_1", Timestamp: start.Add(time.Minute + 125*time.Millisecond), IngestedAt: start.Add(time.Minute + 125*time.Millisecond), Properties: map[string]interface{}{"k": "v"}})
	}
	seeded = append(seeded,
		&events.Event{ID: "evt-start", TenantID: "tenant-1", EnvironmentID: "env-1", EventName: "api_call", Timestamp: start},
		&events.Event{ID: "evt-end", TenantID: "tenant-1", EnvironmentID: "env-1", EventName: "api_call", Timestamp: end},
	)
	if err := store.BulkInsertEvents(ctx, seeded); err != nil {
		t.Fatalf("seed events: %v", err)
	}

	csvBytes, count, err := exporter.PrepareData(ctx, request)
	if err != nil {
		t.Fatalf("PrepareData: %v", err)
	}
	var records []*EventCSV
	if err := gocsv.UnmarshalBytes(csvBytes, &records); err != nil {
		t.Fatalf("unmarshal CSV: %v", err)
	}
	ids := make(map[string]*EventCSV, len(records))
	for _, r := range records {
		ids[r.ID] = r
	}
	if want := eventExportPageSize + 2; count != want || len(records) != want || len(ids) != want {
		t.Fatalf("want %d unique rows, got count=%d rows=%d unique=%d", want, count, len(records), len(ids))
	}
	if ids["evt-start"] == nil || ids["evt-end"] != nil {
		t.Errorf("window must include start and exclude end")
	}
	got := ids["evt-00007"]
	if got.CustomerID != "cus_1" || got.ExternalCustomerID != "cust-1" || got.Source != "sdk" || got.Properties != `{"k":"v"}` || got.Timestamp != "2026-12-01T00:01:00.125Z" || got.IngestedAt != "2026-12-01T00:01:00.125Z" {
		t.Errorf("row mapping: %+v", got)
	}
}

func TestEventExporters_CustomerScope(t *testing.T) {
	ts := time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC)
	seed := func(t *testing.T, ctx context.Context) (Exporter, Exporter) {
		t.Helper()
		customers, _ := twoCustomers(t)
		muStore := testutil.NewInMemoryMeterUsageStore()
		eventStore := testutil.NewInMemoryEventStore()
		for i, ext := range []string{"ext-a", "ext-a", "ext-b"} {
			id := fmt.Sprintf("evt-%d", i)
			ev := events.Event{ID: id, TenantID: "t1", EnvironmentID: "e1", EventName: "api_call", ExternalCustomerID: ext, Timestamp: ts, IngestedAt: ts}
			require.NoError(t, muStore.BulkInsertMeterUsage(ctx, []*events.MeterUsage{{Event: ev, MeterID: "m1", QtyTotal: decimal.NewFromInt(1), UniqueHash: id}}))
			require.NoError(t, eventStore.BulkInsertEvents(ctx, []*events.Event{&ev}))
		}
		log := logger.NewNoopLogger()
		return NewMeterUsageEventsExporter(muStore, testutil.NewInMemoryPriceStore(), customers, nil, nil, log),
			NewEventsExporter(eventStore, customers, log)
	}

	tests := []struct {
		name    string
		request func(types.ScheduledTaskEntityType) *dto.ExportRequest
		want    []string
	}{
		{"one customer", func(e types.ScheduledTaskEntityType) *dto.ExportRequest { return scopedRequest(e, "a") }, []string{"ext-a", "ext-a"}},
		{"filter matches no one", func(e types.ScheduledTaskEntityType) *dto.ExportRequest { return scopedRequest(e, "zz") }, nil},
		{"unfiltered", unscopedRequest, []string{"ext-a", "ext-a", "ext-b"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "t1"), "e1")
			usage, raw := seed(t, ctx)
			for entity, exporter := range map[types.ScheduledTaskEntityType]Exporter{
				types.ScheduledTaskEntityTypeEvents:    usage,
				types.ScheduledTaskEntityTypeRawEvents: raw,
			} {
				out, count, err := exporter.PrepareData(ctx, tc.request(entity))
				require.NoError(t, err, entity)
				require.Equal(t, len(tc.want), count, entity)
				_, rows := parseCSVOutput(t, out)
				var got []string
				for _, row := range rows {
					got = append(got, row[3])
				}
				sort.Strings(got)
				require.Equal(t, tc.want, got, entity)
			}
		})
	}
}

func TestMeterUsageEventsExporter_VolumeCountsFilteredCustomers(t *testing.T) {
	customers, ctx := twoCustomers(t)
	repo := &customerCapturingMeterUsageRepo{MeterUsageRepository: testutil.NewInMemoryMeterUsageStore()}
	exporter := NewMeterUsageEventsExporter(repo, testutil.NewInMemoryPriceStore(), customers, nil, nil, logger.NewNoopLogger())

	_, _, err := exporter.PrepareData(ctx, scopedRequest(types.ScheduledTaskEntityTypeEvents, "b"))
	require.NoError(t, err)
	require.Equal(t, []string{"ext-b"}, repo.countedCustomers)
}

type customerCapturingMeterUsageRepo struct {
	events.MeterUsageRepository
	countedCustomers []string
}

func (r *customerCapturingMeterUsageRepo) CountMeterUsageForExport(ctx context.Context, startTime, endTime time.Time, externalCustomerIDs []string) (int, error) {
	r.countedCustomers = externalCustomerIDs
	return r.MeterUsageRepository.CountMeterUsageForExport(ctx, startTime, endTime, externalCustomerIDs)
}
