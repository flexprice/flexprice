package export

import (
	"bytes"
	"context"
	"encoding/csv"
	"math"
	"strconv"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// UsageAnalyticsGetter avoids an import cycle with the service package
type UsageAnalyticsGetter interface {
	GetDetailedUsageAnalytics(ctx context.Context, req *dto.GetUsageAnalyticsRequest) (*dto.GetUsageAnalyticsResponse, error)
}

// UsageAnalyticsExporter handles customer usage analytics export
type UsageAnalyticsExporter struct {
	customerRepo         customer.Repository
	eventRepo            events.Repository
	lineItemRepo         subscription.LineItemRepository
	usageAnalyticsGetter UsageAnalyticsGetter
	logger               *logger.Logger
	scope                customerScope
}

// NewUsageAnalyticsExporter creates a new usage analytics exporter
func NewUsageAnalyticsExporter(
	customerRepo customer.Repository,
	eventRepo events.Repository,
	lineItemRepo subscription.LineItemRepository,
	usageAnalyticsGetter UsageAnalyticsGetter,
	logger *logger.Logger,
) *UsageAnalyticsExporter {
	return &UsageAnalyticsExporter{
		customerRepo:         customerRepo,
		eventRepo:            eventRepo,
		lineItemRepo:         lineItemRepo,
		usageAnalyticsGetter: usageAnalyticsGetter,
		logger:               logger,
		scope:                newCustomerScope(customerRepo, types.MaxExportFilteredCustomers),
	}
}

// UsageAnalyticsCSVHeaders represents the column header strings for the usage analytics CSV export
type UsageAnalyticsCSVHeaders string

const (
	UsageAnalyticsCSVHeadersCustomerName       UsageAnalyticsCSVHeaders = "customer_name"
	UsageAnalyticsCSVHeadersCustomerID         UsageAnalyticsCSVHeaders = "customer_id"
	UsageAnalyticsCSVHeadersCustomerExternalID UsageAnalyticsCSVHeaders = "customer_external_id"
	UsageAnalyticsCSVHeadersStartTime          UsageAnalyticsCSVHeaders = "start_time"
	UsageAnalyticsCSVHeadersEndTime            UsageAnalyticsCSVHeaders = "end_time"
	UsageAnalyticsCSVHeadersFeatureName        UsageAnalyticsCSVHeaders = "feature_name"
	UsageAnalyticsCSVHeadersFeatureID          UsageAnalyticsCSVHeaders = "feature_id"
	UsageAnalyticsCSVHeadersEventName          UsageAnalyticsCSVHeaders = "event_name"
	UsageAnalyticsCSVHeadersEventCount         UsageAnalyticsCSVHeaders = "event_count"
	UsageAnalyticsCSVHeadersTotalUsage         UsageAnalyticsCSVHeaders = "total_usage"
	UsageAnalyticsCSVHeadersTotalCost          UsageAnalyticsCSVHeaders = "total_cost"
	UsageAnalyticsCSVHeadersCurrency           UsageAnalyticsCSVHeaders = "currency"
	UsageAnalyticsCSVHeadersPriceUnit          UsageAnalyticsCSVHeaders = "price_unit"
	UsageAnalyticsCSVHeadersPriceUnitCost      UsageAnalyticsCSVHeaders = "price_unit_cost"
	UsageAnalyticsCSVHeadersSource             UsageAnalyticsCSVHeaders = "source"
	UsageAnalyticsCSVHeadersFeatureGroupName   UsageAnalyticsCSVHeaders = "feature_group_name"
	UsageAnalyticsCSVHeadersAggregationField   UsageAnalyticsCSVHeaders = "aggregation_field"
)

// usageAnalyticsStaticHeaders is the fixed set of base CSV columns.
var usageAnalyticsStaticHeaders = []string{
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
	string(UsageAnalyticsCSVHeadersPriceUnit),
	string(UsageAnalyticsCSVHeadersPriceUnitCost),
}

// usageAnalyticsRecord is one row per (customer × feature × source) before CSV serialisation.
type usageAnalyticsRecord struct {
	CustomerName       string
	CustomerID         string
	CustomerExternalID string
	StartTime          time.Time
	EndTime            time.Time
	FeatureName        string
	FeatureID          string
	EventName          string
	EventCount         int64
	TotalUsage         decimal.Decimal
	TotalCost          decimal.Decimal
	Currency           string
	Source             string
	PriceUnit          string
	PriceUnitCost      string
	FeatureGroupName   string
	AggregationField   string
	// CustomerMetadata holds the customer's raw metadata for dynamic column lookup.
	CustomerMetadata types.Metadata
}

// PrepareData lists all customers, fetches analytics per customer, and returns CSV bytes.
// Dynamic metadata columns (customer entity only) are appended after the static columns
// when the caller includes export_metadata_fields in the job config.
func (e *UsageAnalyticsExporter) PrepareData(ctx context.Context, request *dto.ExportRequest) ([]byte, int, error) {
	e.logger.Info(ctx, "starting usage analytics data fetch",
		"tenant_id", request.TenantID,
		"env_id", request.EnvID,
		"start_time", request.StartTime,
		"end_time", request.EndTime)

	ctx = types.SetTenantID(ctx, request.TenantID)
	ctx = types.SetEnvironmentID(ctx, request.EnvID)

	metadataFields := request.JobConfig.GetExportMetadataFields()

	var buf bytes.Buffer
	csvWriter := csv.NewWriter(&buf)

	if err := csvWriter.Write(e.resolveHeaders(metadataFields)); err != nil {
		return nil, 0, ierr.WithError(err).
			WithHint("Failed to write CSV headers").
			Mark(ierr.ErrInternal)
	}

	refs, scoped, err := e.scope.resolve(ctx, request)
	if err != nil {
		return nil, 0, err
	}
	var customers []*customer.Customer
	if !scoped || len(refs) > 0 {
		var scope *types.CustomerFilter
		if scoped {
			scope = request.SourceConfig.GetCustomerFilter()
		}
		customers, err = e.resolveExportCustomers(ctx, request.StartTime, request.EndTime, scope)
		if err != nil {
			return nil, 0, err
		}
	}
	if scoped {
		allowed := lo.SliceToMap(refs, func(r customer.Ref) (string, struct{}) { return r.ID, struct{}{} })
		customers = lo.Filter(customers, func(c *customer.Customer, _ int) bool {
			_, ok := allowed[c.ID]
			return ok
		})
	}

	if len(customers) == 0 {
		e.logger.Info(ctx, "no customers found for usage analytics export, uploading empty CSV with headers only",
			"tenant_id", request.TenantID,
			"env_id", request.EnvID,
			"start_time", request.StartTime,
			"end_time", request.EndTime)
		csvWriter.Flush()
		if err := csvWriter.Error(); err != nil {
			return nil, 0, ierr.WithError(err).
				WithHint("Failed to flush CSV writer").
				Mark(ierr.ErrInternal)
		}
		return buf.Bytes(), 0, nil
	}

	e.logger.Info(ctx, "found customers to process",
		"customer_count", len(customers),
		"tenant_id", request.TenantID,
		"env_id", request.EnvID)

	recordCount := 0
	failedCount := 0
	for _, c := range customers {
		response, err := e.usageAnalyticsGetter.GetDetailedUsageAnalytics(ctx, &dto.GetUsageAnalyticsRequest{
			ExternalCustomerID: c.ExternalID,
			CustomerID:         c.ID,
			StartTime:          request.StartTime,
			EndTime:            request.EndTime,
			// No "source": fanning by source applied the line item's
			// commitment once per row, multi-counting the true-up.
			GroupBy: []string{"feature_id"}, // TODO: remove feature_id from group by, we groupBy meter_id by default
			Expand:  []string{"price"},
			// ForceApplyCommitment: true,
		})
		if err != nil {
			failedCount++
			e.logger.Info(ctx, "failed to fetch usage analytics for customer, skipping",
				"customer_id", c.ID,
				"external_id", c.ExternalID,
				"error", err)
			continue
		}

		for _, item := range response.Items {
			eventCount := item.EventCount
			if eventCount > math.MaxInt64 {
				e.logger.Info(ctx, "event count exceeds int64 range, clamping",
					"customer_id", c.ID,
					"external_id", c.ExternalID,
					"feature_id", item.FeatureID,
					"event_count", eventCount)
				eventCount = math.MaxInt64
			}
			record := &usageAnalyticsRecord{
				CustomerName:       c.Name,
				CustomerID:         c.ID,
				CustomerExternalID: c.ExternalID,
				StartTime:          request.StartTime,
				EndTime:            request.EndTime,
				FeatureName:        item.FeatureName,
				FeatureID:          item.FeatureID,
				EventName:          item.EventName,
				EventCount:         int64(eventCount), // #nosec G115 -- bounded above before cast
				TotalUsage:         item.TotalUsage,
				TotalCost:          item.TotalCost,
				Currency:           item.Currency,
				Source:             item.Source,
				AggregationField:   string(item.AggregationType),
				CustomerMetadata:   c.Metadata,
			}
			if item.Group != nil {
				record.FeatureGroupName = item.Group.Name
			}
			if p := item.Price; p != nil && p.Price != nil && p.PriceUnitType == types.PRICE_UNIT_TYPE_CUSTOM &&
				p.PriceUnit != nil && p.ConversionRate != nil && p.ConversionRate.IsPositive() {
				record.PriceUnit = *p.PriceUnit
				record.PriceUnitCost = item.TotalCost.Div(*p.ConversionRate).String()
			}

			if err := csvWriter.Write(e.buildRow(record, metadataFields)); err != nil {
				return nil, 0, ierr.WithError(err).
					WithHint("Failed to write CSV row").
					Mark(ierr.ErrInternal)
			}
			recordCount++
		}
	}

	csvWriter.Flush()
	if err := csvWriter.Error(); err != nil {
		return nil, 0, ierr.WithError(err).
			WithHint("Failed to flush CSV writer").
			Mark(ierr.ErrInternal)
	}

	csvBytes := buf.Bytes()

	if recordCount == 0 {
		e.logger.Info(ctx, "no usage analytics data found for export - uploading empty CSV with headers only",
			"tenant_id", request.TenantID,
			"env_id", request.EnvID,
			"csv_size_bytes", len(csvBytes))
	} else if failedCount > 0 {
		e.logger.Info(ctx, "usage analytics export completed with partial data",
			"total_customers", len(customers),
			"failed_customers", failedCount,
			"exported_records", recordCount,
			"tenant_id", request.TenantID,
			"env_id", request.EnvID)
	} else {
		e.logger.Info(ctx, "completed usage analytics export",
			"total_records", recordCount,
			"csv_size_bytes", len(csvBytes))
	}

	return csvBytes, recordCount, nil
}

// resolveExportCustomers returns the union of customers that had events in the export window
// and customers with published commitment true-up subscription line items.
func (e *UsageAnalyticsExporter) resolveExportCustomers(ctx context.Context, startTime, endTime time.Time, scope *types.CustomerFilter) ([]*customer.Customer, error) {
	newFilter := types.NewCustomerFilter
	if scope != nil {
		newFilter = func() *types.CustomerFilter { return statusFilter(scope) }
	}

	externalCustomerIDs, err := e.eventRepo.GetDistinctExternalCustomerIDs(ctx, startTime, endTime)
	if err != nil {
		return nil, err
	}

	trueUpCustomerIDs, err := e.lineItemRepo.GetDistinctCustomerIDsWithCommitmentTrueUp(ctx)
	if err != nil {
		return nil, err
	}

	var customers []*customer.Customer

	if len(externalCustomerIDs) > 0 {
		eventFilter := newFilter()
		eventFilter.ExternalIDs = externalCustomerIDs
		eventCustomers, err := e.customerRepo.ListAll(ctx, eventFilter)
		if err != nil {
			return nil, err
		}
		customers = append(customers, eventCustomers...)
	}

	remainingTrueUpCustomerIDs := trueUpCustomerIDs
	if len(customers) > 0 {
		fetchedCustomerIDs := lo.Map(customers, func(c *customer.Customer, _ int) string {
			return c.ID
		})
		remainingTrueUpCustomerIDs = lo.Without(trueUpCustomerIDs, fetchedCustomerIDs...)
	}

	if len(remainingTrueUpCustomerIDs) > 0 {
		trueUpFilter := newFilter()
		trueUpFilter.CustomerIDs = remainingTrueUpCustomerIDs
		trueUpCustomers, err := e.customerRepo.ListAll(ctx, trueUpFilter)
		if err != nil {
			return nil, err
		}
		customers = append(customers, trueUpCustomers...)
	}

	return lo.UniqBy(customers, func(c *customer.Customer) string {
		return c.ID
	}), nil
}

// resolveHeaders returns the full CSV header row: static columns followed by one column per
// requested metadata field. f.ColumnName is the user-defined display label.
func (e *UsageAnalyticsExporter) resolveHeaders(metadataFields types.ExportMetadataFields) []string {
	headers := make([]string, len(usageAnalyticsStaticHeaders), len(usageAnalyticsStaticHeaders)+len(metadataFields))
	copy(headers, usageAnalyticsStaticHeaders)
	for _, f := range metadataFields {
		colName := f.ColumnName
		if colName == "" {
			colName = f.FieldKey
		}
		headers = append(headers, colName)
	}
	return headers
}

// buildRow converts one usageAnalyticsRecord into a CSV row aligned with resolveHeaders.
// Only customer metadata is supported as a dynamic column source.
// Absent keys produce an empty string cell.
func (e *UsageAnalyticsExporter) buildRow(record *usageAnalyticsRecord, metadataFields types.ExportMetadataFields) []string {
	row := make([]string, 0, len(usageAnalyticsStaticHeaders)+len(metadataFields))
	row = append(row,
		record.CustomerName,
		record.CustomerID,
		record.CustomerExternalID,
		record.StartTime.Format(time.RFC3339),
		record.EndTime.Format(time.RFC3339),
		record.FeatureName,
		record.FeatureID,
		record.FeatureGroupName,
		record.EventName,
		strconv.FormatInt(record.EventCount, 10),
		record.AggregationField,
		record.TotalUsage.String(),
		record.TotalCost.String(),
		record.Currency,
		record.Source,
		record.PriceUnit,
		record.PriceUnitCost,
	)
	for _, f := range metadataFields {
		var val string
		if f.EntityType == types.ExportMetadataEntityTypeCustomer {
			val = record.CustomerMetadata[f.FieldKey]
		}
		row = append(row, val)
	}
	return row
}

// GetFilenamePrefix returns the S3 filename prefix for this export type
func (e *UsageAnalyticsExporter) GetFilenamePrefix() string {
	return string(types.ScheduledTaskEntityTypeUsageAnalytics)
}
