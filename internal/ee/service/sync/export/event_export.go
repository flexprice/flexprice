package export

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/price"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/integration"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/gocarina/gocsv"
)

const exportBatchSize = 500

// eventExportPageSize rows per keyset page of an events export.
const eventExportPageSize = 10_000

// exportDays splits [start, end) at UTC midnights, newest first, so each
// query reads one daily partition.
func exportDays(start, end time.Time) [][2]time.Time {
	var days [][2]time.Time
	for dayEnd := end; dayEnd.After(start); {
		dayStart := dayEnd.Add(-time.Nanosecond).UTC().Truncate(24 * time.Hour)
		if dayStart.Before(start) {
			dayStart = start
		}
		days = append(days, [2]time.Time{dayStart, dayEnd})
		dayEnd = dayStart
	}
	return days
}

// csvBatches writes the CSV header with the first batch only.
type csvBatches struct {
	out     *gocsv.SafeCSVWriter
	started bool
}

func (c *csvBatches) write(records interface{}) error {
	var err error
	if c.started {
		err = gocsv.MarshalCSVWithoutHeaders(records, c.out)
	} else {
		err = gocsv.MarshalCSV(records, c.out)
	}
	c.started = true
	if err != nil {
		return ierr.WithError(err).
			WithHint("Failed to marshal data to CSV").
			Mark(ierr.ErrInternal)
	}
	return nil
}

// MeterUsageEventsExporter handles meter usage export operations
type MeterUsageEventsExporter struct {
	meterUsageRepo     events.MeterUsageRepository
	priceRepo          price.Repository
	integrationFactory *integration.Factory
	config             *config.Configuration
	logger             *logger.Logger
	scope              customerScope
}

// FeatureUsageCSV represents the CSV structure for feature usage export
type FeatureUsageCSV struct {
	ID                      string `csv:"id"`
	TenantID                string `csv:"tenant_id"`
	EnvironmentID           string `csv:"environment_id"`
	ExternalCustomerID      string `csv:"external_customer_id"`
	CustomerID              string `csv:"customer_id"`
	SubscriptionID          string `csv:"subscription_id"`
	SubLineItemID           string `csv:"sub_line_item_id"`
	PriceID                 string `csv:"price_id"`
	MeterID                 string `csv:"meter_id"`
	FeatureID               string `csv:"feature_id"`
	EventName               string `csv:"event_name"`
	Source                  string `csv:"source"`
	Timestamp               string `csv:"timestamp"`                 // RFC3339 format
	IngestedAt              string `csv:"ingested_at"`               // RFC3339 format
	PeriodID                string `csv:"period_id"`                 // Billing period ID (uint64 as string)
	QtyTotal                string `csv:"qty_total"`                 // Total quantity (decimal as string)
	ProvisionalUsageCharges string `csv:"provisional_usage_charges"` // price.Amount * quantity (decimal as string)
	Properties              string `csv:"properties"`                // Event properties as JSON string
	UniqueHash              string `csv:"unique_hash"`               // Deduplication hash
}

// NewMeterUsageEventsExporter creates a new meter usage exporter
func NewMeterUsageEventsExporter(
	meterUsageRepo events.MeterUsageRepository,
	priceRepo price.Repository,
	customerRepo customer.Repository,
	integrationFactory *integration.Factory,
	cfg *config.Configuration,
	logger *logger.Logger,
) *MeterUsageEventsExporter {
	return &MeterUsageEventsExporter{
		meterUsageRepo:     meterUsageRepo,
		priceRepo:          priceRepo,
		integrationFactory: integrationFactory,
		config:             cfg,
		logger:             logger,
		scope:              newCustomerScope(customerRepo, types.ScheduledTaskEntityTypeEvents.MaxFilteredCustomers()),
	}
}

// PrepareData fetches meter usage data in batches and converts it to CSV format.
func (e *MeterUsageEventsExporter) PrepareData(ctx context.Context, request *dto.ExportRequest) ([]byte, int, error) {
	var buf bytes.Buffer
	totalRecords, err := e.WriteData(ctx, request, &buf)
	if err != nil {
		return nil, 0, err
	}
	return buf.Bytes(), totalRecords, nil
}

// WriteData writes meter usage as CSV in batches, preserving the FeatureUsageCSV schema.
// Fields unavailable in meter_usage remain empty.
func (e *MeterUsageEventsExporter) WriteData(ctx context.Context, request *dto.ExportRequest, w io.Writer) (int, error) {
	e.logger.Info(ctx, "starting batched meter usage data fetch",
		"tenant_id", request.TenantID,
		"env_id", request.EnvID,
		"start_time", request.StartTime,
		"end_time", request.EndTime,
		"batch_size", eventExportPageSize)

	customerIDs, matchesNone, err := e.scope.externalIDs(ctx, request)
	if err != nil {
		return 0, err
	}
	if matchesNone {
		return 0, gocsv.MarshalCSV([]*FeatureUsageCSV{}, gocsv.DefaultCSVWriter(w))
	}

	rowCount, err := e.meterUsageRepo.CountMeterUsageForExport(ctx, request.StartTime, request.EndTime, customerIDs)
	if err != nil {
		return 0, err
	}
	if err := enforceExportVolume(ctx, e.logger, request.EntityType, request.TenantID, request.StartTime, request.EndTime, rowCount); err != nil {
		return 0, err
	}

	out := &csvBatches{out: gocsv.DefaultCSVWriter(w)}
	totalRecords := 0
	for _, day := range exportDays(request.StartTime, request.EndTime) {
		written, err := e.writeDay(ctx, out, day[0], day[1], customerIDs)
		if err != nil {
			return 0, err
		}
		totalRecords += written
	}

	if totalRecords == 0 {
		if err := out.write([]*FeatureUsageCSV{}); err != nil {
			return 0, err
		}
		e.logger.Info(ctx, "no meter usage data found for export - will upload empty CSV with headers only",
			"tenant_id", request.TenantID,
			"env_id", request.EnvID)
	} else {
		e.logger.Info(ctx, "completed batched meter_usage fetch and CSV conversion",
			"total_records", totalRecords)
	}

	return totalRecords, nil
}

// writeDay pages one day newest first by the export key.
func (e *MeterUsageEventsExporter) writeDay(ctx context.Context, out *csvBatches, start, end time.Time, customerIDs []string) (int, error) {
	written := 0
	var after *events.MeterUsageExportCursor
	for {
		page, err := e.meterUsageRepo.GetMeterUsageForExport(ctx, start, end, customerIDs, eventExportPageSize, after)
		if err != nil {
			return 0, ierr.WithError(err).
				WithHint("Failed to fetch meter usage data batch").
				WithReportableDetails(map[string]interface{}{
					"day_start":  start,
					"batch_size": eventExportPageSize,
				}).
				Mark(ierr.ErrDatabase)
		}
		if len(page) == 0 {
			return written, nil
		}

		records, err := e.convertMeterUsageToCSVRecords(page)
		if err != nil {
			return 0, err
		}
		if err := out.write(records); err != nil {
			return 0, err
		}

		written += len(page)
		if len(page) < eventExportPageSize {
			return written, nil
		}
		last := page[len(page)-1]
		after = &events.MeterUsageExportCursor{Timestamp: last.Timestamp, ID: last.ID, ExternalCustomerID: last.ExternalCustomerID, MeterID: last.MeterID}
	}
}

// convertMeterUsageToCSVRecords maps MeterUsage rows into FeatureUsageCSV with
// feature_usage-only columns left blank.
func (e *MeterUsageEventsExporter) convertMeterUsageToCSVRecords(usageData []*events.MeterUsage) ([]*FeatureUsageCSV, error) {
	records := make([]*FeatureUsageCSV, 0, len(usageData))

	for _, usage := range usageData {
		propertiesJSON, err := json.Marshal(usage.Properties)
		if err != nil {
			e.logger.Info(context.Background(), "failed to marshal properties, using empty object",
				"usage_id", usage.ID,
				"error", err)
			propertiesJSON = []byte("{}")
		}

		records = append(records, &FeatureUsageCSV{
			ID:                 usage.ID,
			TenantID:           usage.TenantID,
			EnvironmentID:      usage.EnvironmentID,
			ExternalCustomerID: usage.ExternalCustomerID,
			MeterID:            usage.MeterID,
			EventName:          usage.EventName,
			Source:             usage.Source,
			Timestamp:          usage.Timestamp.Format(time.RFC3339),
			IngestedAt:         usage.IngestedAt.Format(time.RFC3339),
			QtyTotal:           usage.QtyTotal.String(),
			Properties:         string(propertiesJSON),
			UniqueHash:         usage.UniqueHash,
		})
	}

	return records, nil
}

// GetFilenamePrefix returns the prefix for the exported file
func (e *MeterUsageEventsExporter) GetFilenamePrefix() string {
	return string(types.ScheduledTaskEntityTypeEvents)
}

type EventsExporter struct {
	eventRepo events.Repository
	logger    *logger.Logger
	scope     customerScope
}

func NewEventsExporter(eventRepo events.Repository, customerRepo customer.Repository, logger *logger.Logger) *EventsExporter {
	return &EventsExporter{
		eventRepo: eventRepo,
		logger:    logger,
		scope:     newCustomerScope(customerRepo, types.ScheduledTaskEntityTypeRawEvents.MaxFilteredCustomers()),
	}
}

type EventCSV struct {
	ID                 string `csv:"id"`
	TenantID           string `csv:"tenant_id"`
	EnvironmentID      string `csv:"environment_id"`
	ExternalCustomerID string `csv:"external_customer_id"`
	CustomerID         string `csv:"customer_id"`
	EventName          string `csv:"event_name"`
	Source             string `csv:"source"`
	Timestamp          string `csv:"timestamp"`
	IngestedAt         string `csv:"ingested_at"`
	Properties         string `csv:"properties"`
}

func (e *EventsExporter) PrepareData(ctx context.Context, request *dto.ExportRequest) ([]byte, int, error) {
	var buf bytes.Buffer
	totalRecords, err := e.WriteData(ctx, request, &buf)
	if err != nil {
		return nil, 0, err
	}
	return buf.Bytes(), totalRecords, nil
}

func (e *EventsExporter) WriteData(ctx context.Context, request *dto.ExportRequest, w io.Writer) (int, error) {
	customerIDs, matchesNone, err := e.scope.externalIDs(ctx, request)
	if err != nil {
		return 0, err
	}
	if matchesNone {
		return 0, gocsv.MarshalCSV([]*EventCSV{}, gocsv.DefaultCSVWriter(w))
	}

	params := &events.GetEventsParams{
		ExternalCustomerIDs: customerIDs,
		StartTime:           request.StartTime,
		// GetEvents includes EndTime; export windows exclude it.
		EndTime:    request.EndTime.Add(-time.Millisecond),
		PageSize:   1,
		CountTotal: true,
	}
	_, rowCount, err := e.eventRepo.GetEvents(ctx, params)
	if err != nil {
		return 0, err
	}
	if err := enforceExportVolume(ctx, e.logger, request.EntityType, request.TenantID, request.StartTime, request.EndTime, int(rowCount)); err != nil {
		return 0, err
	}

	out := &csvBatches{out: gocsv.DefaultCSVWriter(w)}
	totalRecords := 0
	for _, day := range exportDays(request.StartTime, request.EndTime) {
		written, err := e.writeDay(ctx, out, day[0], day[1], customerIDs)
		if err != nil {
			return 0, err
		}
		totalRecords += written
	}

	if totalRecords == 0 {
		if err := out.write([]*EventCSV{}); err != nil {
			return 0, err
		}
	}
	return totalRecords, nil
}

// writeDay pages one day newest first by (timestamp, id).
func (e *EventsExporter) writeDay(ctx context.Context, out *csvBatches, start, end time.Time, customerIDs []string) (int, error) {
	params := &events.GetEventsParams{
		ExternalCustomerIDs: customerIDs,
		StartTime:           start,
		// GetEvents includes EndTime; export windows exclude it.
		EndTime:  end.Add(-time.Millisecond),
		PageSize: eventExportPageSize,
	}
	written := 0
	for {
		batch, _, err := e.eventRepo.GetEvents(ctx, params)
		if err != nil {
			return 0, err
		}
		if len(batch) == 0 {
			return written, nil
		}

		records := make([]*EventCSV, 0, len(batch))
		for _, event := range batch {
			propertiesJSON, err := json.Marshal(event.Properties)
			if err != nil {
				propertiesJSON = []byte("{}")
			}
			records = append(records, &EventCSV{
				ID:                 event.ID,
				TenantID:           event.TenantID,
				EnvironmentID:      event.EnvironmentID,
				ExternalCustomerID: event.ExternalCustomerID,
				CustomerID:         event.CustomerID,
				EventName:          event.EventName,
				Source:             event.Source,
				Timestamp:          event.Timestamp.Format(time.RFC3339Nano),
				IngestedAt:         event.IngestedAt.Format(time.RFC3339Nano),
				Properties:         string(propertiesJSON),
			})
		}

		if err := out.write(records); err != nil {
			return 0, err
		}

		written += len(batch)
		if len(batch) < eventExportPageSize {
			return written, nil
		}
		last := batch[len(batch)-1]
		params.IterLast = &events.EventIterator{Timestamp: last.Timestamp, ID: last.ID}
	}
}

func (e *EventsExporter) GetFilenamePrefix() string {
	return string(types.ScheduledTaskEntityTypeRawEvents)
}
