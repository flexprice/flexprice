package export

import (
	"context"
	"errors"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/proto"
	cockroachErrors "github.com/cockroachdb/errors"
	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/analytics"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/revenuefact"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/wallet"
	syncExport "github.com/flexprice/flexprice/internal/ee/service/sync/export"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/integration"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/storage"
	"github.com/flexprice/flexprice/internal/types"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
)

// ExportActivity handles the actual export operations
type ExportActivity struct {
	meterUsageRepo           events.MeterUsageRepository
	priceRepo                price.Repository
	invoiceRepo              invoice.Repository
	walletRepo               wallet.Repository
	walletBalanceGetter      syncExport.WalletBalanceGetter
	customerRepo             customer.Repository
	connectionRepo           connection.Repository
	integrationFactory       *integration.Factory
	storageResolver          storage.Resolver
	config                   *config.Configuration
	logger                   *logger.Logger
	usageAnalyticsGetter     syncExport.UsageAnalyticsGetter
	eventRepo                events.Repository
	subscriptionLineItemRepo subscription.LineItemRepository
	revenueFactRepo          revenuefact.Repository
	reportRunner             syncExport.ReportRunner
	billingEntityService     interfaces.BillingEntityScope
}

// NewExportActivity creates a new export activity
func NewExportActivity(
	meterUsageRepo events.MeterUsageRepository,
	priceRepo price.Repository,
	invoiceRepo invoice.Repository,
	walletRepo wallet.Repository,
	walletBalanceGetter syncExport.WalletBalanceGetter,
	customerRepo customer.Repository,
	connectionRepo connection.Repository,
	integrationFactory *integration.Factory,
	storageResolver storage.Resolver,
	cfg *config.Configuration,
	logger *logger.Logger,
	usageAnalyticsGetter syncExport.UsageAnalyticsGetter,
	eventRepo events.Repository,
	subscriptionLineItemRepo subscription.LineItemRepository,
	revenueFactRepo revenuefact.Repository,
	reportRunner syncExport.ReportRunner,
	billingEntityService interfaces.BillingEntityScope,
) *ExportActivity {
	return &ExportActivity{
		meterUsageRepo:           meterUsageRepo,
		priceRepo:                priceRepo,
		invoiceRepo:              invoiceRepo,
		walletRepo:               walletRepo,
		walletBalanceGetter:      walletBalanceGetter,
		customerRepo:             customerRepo,
		connectionRepo:           connectionRepo,
		integrationFactory:       integrationFactory,
		storageResolver:          storageResolver,
		config:                   cfg,
		logger:                   logger,
		usageAnalyticsGetter:     usageAnalyticsGetter,
		eventRepo:                eventRepo,
		subscriptionLineItemRepo: subscriptionLineItemRepo,
		revenueFactRepo:          revenueFactRepo,
		reportRunner:             reportRunner,
		billingEntityService:     billingEntityService,
	}
}

// ExportDataInput represents input for exporting data
type ExportDataInput struct {
	EntityType          types.ScheduledTaskEntityType
	ConnectionID        string
	TenantID            string
	EnvID               string
	StartTime           time.Time
	EndTime             time.Time
	JobConfig           *types.S3JobConfig
	CustomerExternalIDs []string
	ManagedCopy         bool
	TaskID              string
	SourceConfig        *types.ExportSourceConfig
}

// ExportDataOutput represents output from export
type ExportDataOutput struct {
	FileURL       string
	RecordCount   int
	FileSizeBytes int64
	Metadata      map[string]string
}

// ErrTypeViewDeleted tags failures whose saved view is gone.
const ErrTypeViewDeleted = "ViewDeleted"

// ErrTypeDestinationWrite tags failed customer destination writes.
const ErrTypeDestinationWrite = "DestinationWrite"

// ErrTypeTimedOut tags query or deadline timeouts.
const ErrTypeTimedOut = "TimedOut"

// ErrTypeValidation tags rejected export settings; message is the user hint.
const ErrTypeValidation = "ValidationError"

const (
	chCodeTimeoutExceeded  = 159
	invalidSettingsMessage = "The export settings are invalid"
)

func validationHint(err error) string {
	if hints := cockroachErrors.GetAllHints(err); len(hints) > 0 {
		return hints[0]
	}
	return invalidSettingsMessage
}

func isTimeout(err error) bool {
	var ex *proto.Exception
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ex) && ex.Code == chCodeTimeoutExceeded)
}

// Deterministic failures skip Temporal retries.
func exportFailure(err error) error {
	switch {
	case isTimeout(err):
		return temporal.NewApplicationErrorWithCause("export timed out", ErrTypeTimedOut, err)
	case errors.Is(err, analytics.ErrViewDeleted):
		return temporal.NewNonRetryableApplicationError(analytics.ViewDeletedMessage, ErrTypeViewDeleted, err)
	case errors.Is(err, syncExport.ErrDestinationWrite):
		return temporal.NewApplicationErrorWithCause(syncExport.DestinationWriteMessage, ErrTypeDestinationWrite, err)
	case ierr.IsValidation(err):
		return temporal.NewNonRetryableApplicationError(validationHint(err), ErrTypeValidation, err)
	}
	return err
}

// ExportData performs the complete export: prepare data, generate CSV, upload to provider
func (a *ExportActivity) ExportData(ctx context.Context, input ExportDataInput) (*ExportDataOutput, error) {
	a.logger.Info(ctx, "starting data export",
		"entity_type", input.EntityType,
		"tenant_id", input.TenantID,
		"env_id", input.EnvID,
		"start_time", input.StartTime,
		"end_time", input.EndTime)

	trace.SpanFromContext(ctx).SetAttributes(
		attribute.String("tenant_id", input.TenantID),
		attribute.String("environment_id", input.EnvID),
	)

	// Add tenant and environment to context for repository queries
	ctx = types.SetTenantID(ctx, input.TenantID)
	ctx = types.SetEnvironmentID(ctx, input.EnvID)

	// Create export request
	request := a.exportRequest(input)

	// Use the ExportService which handles routing to the correct exporter
	exportService := a.exportService()
	stopHeartbeat := startHeartbeat(ctx, heartbeatInterval)
	defer stopHeartbeat()

	response, err := exportService.Export(ctx, request)
	if err != nil {
		a.logger.Error(ctx, "export failed", "error", err, "entity_type", input.EntityType)
		return nil, exportFailure(err)
	}

	a.logger.Info(ctx, "export completed successfully",
		"entity_type", input.EntityType,
		"file_url", response.FileURL,
		"record_count", response.RecordCount,
		"file_size", response.FileSizeBytes)

	return &ExportDataOutput{
		FileURL:       response.FileURL,
		RecordCount:   response.RecordCount,
		FileSizeBytes: response.FileSizeBytes,
		Metadata:      response.Metadata,
	}, nil
}

// ExportDataToDestinationsInput is ExportDataInput plus the destinations to upload to.
type ExportDataToDestinationsInput struct {
	ExportDataInput
	Destinations []types.ExportDestination
}

// ExportDataToDestinationsOutput adds one result per destination.
type ExportDataToDestinationsOutput struct {
	ExportDataOutput
	Results []syncExport.DestinationUpload
}

// ExportDataToDestinations builds the export once and uploads it to every destination.
func (a *ExportActivity) ExportDataToDestinations(ctx context.Context, input ExportDataToDestinationsInput) (*ExportDataToDestinationsOutput, error) {
	if len(input.Destinations) == 0 {
		return a.exportManagedCopy(ctx, input)
	}

	trace.SpanFromContext(ctx).SetAttributes(
		attribute.String("tenant_id", input.TenantID),
		attribute.String("environment_id", input.EnvID),
	)
	ctx = types.SetTenantID(ctx, input.TenantID)
	ctx = types.SetEnvironmentID(ctx, input.EnvID)

	request := a.exportRequest(input.ExportDataInput)
	exportService := a.exportService()
	stopHeartbeat := startHeartbeat(ctx, heartbeatInterval)
	defer stopHeartbeat()

	scope := func(ctx context.Context, conn *connection.Connection) (context.Context, error) {
		if activity.IsActivity(ctx) {
			activity.RecordHeartbeat(ctx, conn.ID)
		}
		return a.billingEntityService.ScopeToConnection(ctx, conn.ID, conn.ProviderType)
	}

	response, results, err := exportService.ExportToDestinations(ctx, request, input.Destinations, scope)
	if err != nil {
		a.logger.Error(ctx, "multi-destination export failed", "error", err, "entity_type", input.EntityType)
		return nil, exportFailure(err)
	}

	return &ExportDataToDestinationsOutput{
		ExportDataOutput: ExportDataOutput{
			FileURL:       response.FileURL,
			RecordCount:   response.RecordCount,
			FileSizeBytes: response.FileSizeBytes,
			Metadata:      response.Metadata,
		},
		Results: results,
	}, nil
}

func (a *ExportActivity) exportManagedCopy(ctx context.Context, input ExportDataToDestinationsInput) (*ExportDataToDestinationsOutput, error) {
	out, err := a.ExportData(ctx, input.ExportDataInput)
	if err != nil {
		return nil, err
	}

	return &ExportDataToDestinationsOutput{
		ExportDataOutput: *out,
		Results: []syncExport.DestinationUpload{{
			FileURL: out.FileURL,
			Status:  types.ExportDeliveryStatusDelivered,
		}},
	}, nil
}

func (a *ExportActivity) exportRequest(input ExportDataInput) *dto.ExportRequest {
	return &dto.ExportRequest{
		EntityType:          input.EntityType,
		ConnectionID:        input.ConnectionID,
		TenantID:            input.TenantID,
		EnvID:               input.EnvID,
		StartTime:           input.StartTime,
		EndTime:             input.EndTime,
		JobConfig:           input.JobConfig,
		CustomerExternalIDs: input.CustomerExternalIDs,
		ManagedCopy:         input.ManagedCopy,
		TaskID:              input.TaskID,
		SourceConfig:        input.SourceConfig,
	}
}

func (a *ExportActivity) exportService() *syncExport.ExportService {
	return syncExport.NewExportServiceWithWallet(a.meterUsageRepo, a.priceRepo, a.invoiceRepo, a.walletRepo, a.walletBalanceGetter, a.customerRepo, a.connectionRepo, a.integrationFactory, a.storageResolver, a.config, a.logger, a.usageAnalyticsGetter, a.eventRepo, a.subscriptionLineItemRepo, a.revenueFactRepo, a.reportRunner)
}
