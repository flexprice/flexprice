package export

import (
	"bytes"
	"context"
	"encoding/csv"
	"maps"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/commitment"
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
	GetDetailedAnalytics(ctx context.Context, req *events.MeterUsageDetailedAnalyticsParams) (*dto.GetUsageAnalyticsResponse, error)
}

// UsageAnalyticsExporter handles customer usage analytics export
type UsageAnalyticsExporter struct {
	customerRepo         customer.Repository
	eventRepo            events.Repository
	commitmentRepo       commitment.Repository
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
	commitmentRepo commitment.Repository,
	usageAnalyticsGetter UsageAnalyticsGetter,
	logger *logger.Logger,
) *UsageAnalyticsExporter {
	return &UsageAnalyticsExporter{
		customerRepo:         customerRepo,
		eventRepo:            eventRepo,
		lineItemRepo:         lineItemRepo,
		commitmentRepo:       commitmentRepo,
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

	// Selection and analytics for committed customers must agree on the external ID.
	writerCtx := types.WithForceWriter(ctx)
	selection, err := e.resolveExportCustomers(writerCtx, request)
	if err != nil {
		return nil, 0, err
	}

	customers := selection.customers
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
	refs := make(map[customer.Ref]struct{})
	var verifyScope bool
	for _, c := range customers {
		_, hasTrueUp := selection.commitmentCustomers[c.ID]
		_, commitmentOnly := selection.commitmentOnly[c.ID]
		verifyScope = verifyScope || hasTrueUp
		var owner *customer.Ref
		if hasTrueUp {
			owner = &customer.Ref{ID: c.ID, ExternalID: c.ExternalID, UpdatedAt: c.UpdatedAt.UTC(), Status: c.Status}
		}

		analyticsCtx := ctx
		if hasTrueUp || selection.refsByID != nil {
			analyticsCtx = writerCtx
		}
		response, err := e.usageAnalyticsGetter.GetDetailedAnalytics(analyticsCtx, &events.MeterUsageDetailedAnalyticsParams{
			TenantID:              types.GetTenantID(ctx),
			EnvironmentID:         types.GetEnvironmentID(ctx),
			ExportCommitmentOwner: owner,
			ExportCommitmentOnly:  commitmentOnly,
			ExportRefs:            refs,
			ExportCustomers:       selection.refsByID,
			ExternalCustomerID:    c.ExternalID,
			CustomerID:            c.ID,
			StartTime:             request.StartTime,
			EndTime:               request.EndTime,
			// No "source": fanning by source applied the line item's
			// commitment once per row, multi-counting the true-up.
			GroupBy: []string{"feature_id"}, // TODO: remove feature_id from group by, we groupBy meter_id by default
			// ForceApplyCommitment: true,
		})
		if err != nil {
			if hasTrueUp {
				// A partial file would silently drop a committed minimum.
				return nil, 0, err
			}
			failedCount++
			e.logger.Info(ctx, "failed to fetch usage analytics for customer, skipping",
				"customer_id", c.ID,
				"external_id", c.ExternalID,
				"error", err)
			continue
		}

		if selection.refsByID != nil && (hasTrueUp || len(response.Items) > 0) {
			refs[selection.refsByID[c.ID]] = struct{}{}
		} else if owner != nil {
			refs[*owner] = struct{}{}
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

			if err := csvWriter.Write(e.buildRow(record, metadataFields)); err != nil {
				return nil, 0, ierr.WithError(err).
					WithHint("Failed to write CSV row").
					Mark(ierr.ErrInternal)
			}
			recordCount++
		}
	}

	if verifyScope {
		if err := verifyCustomerRefs(ctx, e.customerRepo, slices.Collect(maps.Keys(refs)), request.SourceConfig.GetCustomerFilter()); err != nil {
			return nil, 0, err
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

// verifyCustomerRefs checks the writer after usage reads. An external ID can change
// hands and return to its original owner, so the row version must also match.
func verifyCustomerRefs(ctx context.Context, repo customer.Repository, refs []customer.Ref, filter *types.CustomerFilter) error {
	ctx = types.WithForceWriter(ctx)
	for batch := range slices.Chunk(refs, exportBatchSize) {
		current, err := repo.ListRefsByFilter(ctx, idListFilter(filter, refIDs(batch)), exportBatchSize)
		if err != nil {
			return err
		}
		if !maps.Equal(lo.Keyify(batch), lo.Keyify(current)) {
			return ierr.NewError("customer selection changed during usage export").
				WithHint("A selected customer changed while reading usage. Retry the export.").
				Mark(ierr.ErrInvalidOperation)
		}
	}
	return nil
}

type usageExportSelection struct {
	customers           []*customer.Customer
	commitmentCustomers map[string]struct{}
	commitmentOnly      map[string]struct{}
	refsByID            map[string]customer.Ref
}

// resolveExportCustomers returns the union of customers that had events in the export window
// and customers who may owe a line-item or first-class commitment true-up.
func (e *UsageAnalyticsExporter) resolveExportCustomers(ctx context.Context, request *dto.ExportRequest) (*usageExportSelection, error) {
	selection := &usageExportSelection{}
	refs, scoped, err := e.scope.resolve(ctx, request)
	if err != nil || (scoped && len(refs) == 0) {
		return selection, err
	}

	startTime, endTime := request.StartTime, request.EndTime
	externalCustomerIDs, err := e.eventRepo.GetDistinctExternalCustomerIDs(ctx, startTime, endTime)
	if err != nil {
		return nil, err
	}

	lineItemCustomerIDs, err := e.lineItemRepo.GetDistinctCustomerIDsWithCommitmentTrueUp(ctx)
	if err != nil {
		return nil, err
	}

	commitmentCustomerIDs, err := e.commitmentRepo.ListTrueUpCustomerIDs(ctx, startTime, endTime)
	if err != nil {
		return nil, err
	}
	selection.commitmentCustomers = lo.Keyify(commitmentCustomerIDs)
	selection.commitmentOnly = lo.Keyify(lo.Without(commitmentCustomerIDs, lineItemCustomerIDs...))
	trueUpCustomerIDs := lo.Union(lineItemCustomerIDs, commitmentCustomerIDs)

	if scoped {
		withEvents := lo.Keyify(externalCustomerIDs)
		withTrueUp := lo.Keyify(trueUpCustomerIDs)
		var ids []string
		selection.refsByID = make(map[string]customer.Ref, len(refs))
		for _, ref := range refs {
			selection.refsByID[ref.ID] = ref
			_, hasEvents := withEvents[ref.ExternalID]
			if hasEvents {
				delete(selection.commitmentOnly, ref.ID)
			}
			_, hasTrueUp := withTrueUp[ref.ID]
			if hasEvents || hasTrueUp {
				ids = append(ids, ref.ID)
			}
		}
		if len(ids) > 0 {
			selection.customers, err = e.customerRepo.ListAll(ctx, idListFilter(request.SourceConfig.GetCustomerFilter(), ids))
		}
		return selection, err
	}

	// ListAll pages the result rows, but every ID in the predicate consumes a PostgreSQL parameter.
	var customers []*customer.Customer
	for batch := range slices.Chunk(externalCustomerIDs, exportBatchSize) {
		filter := types.NewCustomerFilter()
		filter.ExternalIDs = batch
		page, err := e.customerRepo.ListAll(ctx, filter)
		if err != nil {
			return nil, err
		}
		customers = append(customers, page...)
	}

	fetchedIDs := lo.Map(customers, func(c *customer.Customer, _ int) string { return c.ID })
	for _, id := range fetchedIDs {
		delete(selection.commitmentOnly, id)
	}
	remaining := lo.Without(trueUpCustomerIDs, fetchedIDs...)
	for batch := range slices.Chunk(remaining, exportBatchSize) {
		filter := types.NewCustomerFilter()
		filter.CustomerIDs = batch
		page, err := e.customerRepo.ListAll(ctx, filter)
		if err != nil {
			return nil, err
		}
		customers = append(customers, page...)
	}

	selection.customers = lo.UniqBy(customers, func(c *customer.Customer) string {
		return c.ID
	})
	return selection, nil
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
