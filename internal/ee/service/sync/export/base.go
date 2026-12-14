package export

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/revenuefact"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/wallet"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/integration"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/storage"
	"github.com/flexprice/flexprice/internal/storage/storagetypes"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// DestinationWriteMessage is safe to show users.
const DestinationWriteMessage = "Could not write to the destination. Check the connection and its permissions."

// ErrDestinationWrite marks failed writes to a customer connection.
var ErrDestinationWrite = errors.New(DestinationWriteMessage)

// uploadFailure tags customer-connection upload errors.
func uploadFailure(request *dto.ExportRequest, err error) error {
	if !request.ManagedCopy {
		err = fmt.Errorf("%w: %w", ErrDestinationWrite, err)
	}
	return ierr.WithError(err).
		WithHint("Failed to upload CSV export").
		Mark(ierr.ErrHTTPClient)
}

// Exporter defines the interface for entity-specific exporters
type Exporter interface {
	// PrepareData fetches and prepares data for export
	PrepareData(ctx context.Context, request *dto.ExportRequest) ([]byte, int, error)

	// GetFilenamePrefix returns the prefix for the exported file
	GetFilenamePrefix() string
}

// StreamingExporter optionally supports writing CSV incrementally to a writer.
type StreamingExporter interface {
	Exporter
	WriteData(ctx context.Context, request *dto.ExportRequest, w io.Writer) (int, error)
}

// ExportService handles export operations for different entity types
type ExportService struct {
	meterUsageRepo           events.MeterUsageRepository
	priceRepo                price.Repository
	invoiceRepo              invoice.Repository
	walletRepo               wallet.Repository
	walletBalanceGetter      WalletBalanceGetter
	customerRepo             customer.Repository
	usageAnalyticsGetter     UsageAnalyticsGetter
	connectionRepo           connection.Repository
	integrationFactory       *integration.Factory
	storageResolver          storage.Resolver
	config                   *config.Configuration
	logger                   *logger.Logger
	eventRepo                events.Repository
	subscriptionLineItemRepo subscription.LineItemRepository
	revenueFactRepo          revenuefact.Repository
	reportRunner             ReportRunner
}

// NewExportService creates a new export service
func NewExportService(
	meterUsageRepo events.MeterUsageRepository,
	priceRepo price.Repository,
	invoiceRepo invoice.Repository,
	connectionRepo connection.Repository,
	integrationFactory *integration.Factory,
	storageResolver storage.Resolver,
	cfg *config.Configuration,
	logger *logger.Logger,
	eventRepo events.Repository,
) *ExportService {
	return &ExportService{
		meterUsageRepo:     meterUsageRepo,
		priceRepo:          priceRepo,
		invoiceRepo:        invoiceRepo,
		walletRepo:         nil,
		connectionRepo:     connectionRepo,
		integrationFactory: integrationFactory,
		storageResolver:    storageResolver,
		config:             cfg,
		logger:             logger,
		eventRepo:          eventRepo,
	}
}

// NewExportServiceWithWallet creates a new export service with wallet repository
func NewExportServiceWithWallet(
	meterUsageRepo events.MeterUsageRepository,
	priceRepo price.Repository,
	invoiceRepo invoice.Repository,
	walletRepo wallet.Repository,
	walletBalanceGetter WalletBalanceGetter,
	customerRepo customer.Repository,
	connectionRepo connection.Repository,
	integrationFactory *integration.Factory,
	storageResolver storage.Resolver,
	cfg *config.Configuration,
	logger *logger.Logger,
	usageAnalyticsGetter UsageAnalyticsGetter,
	eventRepo events.Repository,
	subscriptionLineItemRepo subscription.LineItemRepository,
	revenueFactRepo revenuefact.Repository,
	reportRunner ReportRunner,
) *ExportService {
	return &ExportService{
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
	}
}

// Export routes the export request to the appropriate entity exporter
func (s *ExportService) Export(ctx context.Context, request *dto.ExportRequest) (*dto.ExportResponse, error) {
	s.logger.Info(ctx, "starting export",
		"entity_type", request.EntityType,
		"tenant_id", request.TenantID,
		"env_id", request.EnvID,
		"start_time", request.StartTime,
		"end_time", request.EndTime)

	ctx = types.SetTenantID(ctx, request.TenantID)
	ctx = types.SetEnvironmentID(ctx, request.EnvID)

	if request.JobConfig == nil {
		return nil, ierr.NewError("job configuration is required").
			WithHint("job configuration must be provided for exports").
			Mark(ierr.ErrValidation)
	}

	if len(request.JobConfig.GetExportMetadataFields()) > 0 {
		if err := request.JobConfig.GetExportMetadataFields().ValidateAndDefault(request.EntityType); err != nil {
			return nil, err
		}
	}

	// Get the appropriate exporter for the entity type
	exporter := s.getExporter(request.EntityType)
	if exporter == nil {
		return nil, ierr.NewError("unknown entity type").
			WithHintf("entity type '%s' is not supported", request.EntityType).
			Mark(ierr.ErrValidation)
	}

	// Execute the export workflow: PrepareData -> Upload to provider
	return s.executeExport(ctx, request, exporter)
}

func (s *ExportService) executeExport(ctx context.Context, request *dto.ExportRequest, exporter Exporter) (*dto.ExportResponse, error) {
	ctx = types.SetTenantID(ctx, request.TenantID)
	ctx = types.SetEnvironmentID(ctx, request.EnvID)

	var conn *connection.Connection
	if !request.ManagedCopy {
		var err error
		conn, err = s.connectionRepo.Get(ctx, request.ConnectionID)
		if err != nil {
			return nil, ierr.WithError(err).
				WithHint("Failed to get connection for export").
				Mark(ierr.ErrDatabase)
		}

		switch conn.ProviderType {
		case types.SecretProviderS3, types.SecretProviderGCS:
		default:
			return nil, ierr.NewError("unsupported provider type").
				WithHintf("Provider type '%s' is not supported for exports", conn.ProviderType).
				Mark(ierr.ErrValidation)
		}
	}

	store, err := s.resolveExportStore(ctx, request, conn)
	if err != nil {
		if ierr.IsValidation(err) {
			return nil, err
		}
		return nil, ierr.WithError(err).
			WithHint("Failed to get storage provider from factory").
			Mark(ierr.ErrHTTPClient)
	}

	if streaming, ok := exporter.(StreamingExporter); ok {
		return s.streamToStorage(ctx, request, streaming, store)
	}

	csvBytes, recordCount, err := exporter.PrepareData(ctx, request)
	if err != nil {
		return nil, err
	}

	return s.uploadToStorage(ctx, request, exporter, store, csvBytes, recordCount)
}

// stageExportFile writes the CSV to disk.
func (s *ExportService) stageExportFile(ctx context.Context, request *dto.ExportRequest, exporter StreamingExporter) (*os.File, int, int64, error) {
	tmp, err := os.CreateTemp("", "flexprice-export-*.csv")
	if err != nil {
		return nil, 0, 0, ierr.WithError(err).
			WithHint("Failed to create temp file for export").
			Mark(ierr.ErrSystem)
	}

	gzipped := request.JobConfig.Compression == types.S3CompressionTypeGzip
	recordCount, csvSize, err := writeExportCSV(ctx, request, exporter, tmp, gzipped)
	if err != nil {
		discardExportFile(tmp)
		return nil, 0, 0, err
	}
	return tmp, recordCount, csvSize, nil
}

func discardExportFile(tmp *os.File) {
	_ = tmp.Close()
	_ = os.Remove(tmp.Name())
}

// streamToStorage uploads from a staged file.
func (s *ExportService) streamToStorage(ctx context.Context, request *dto.ExportRequest, exporter StreamingExporter, store storage.Storage) (*dto.ExportResponse, error) {
	tmp, recordCount, csvSize, err := s.stageExportFile(ctx, request, exporter)
	if err != nil {
		return nil, err
	}
	defer discardExportFile(tmp)

	gzipped := request.JobConfig.Compression == types.S3CompressionTypeGzip
	key := exportObjectKey(request, exporter)
	s.logger.Info(ctx, "uploading export",
		"connection_id", request.ConnectionID,
		"provider", store.Provider(),
		"destination", store.FileURL(key))

	uploadResponse, err := store.UploadStream(ctx, &storage.StreamUploadRequest{
		Key:              key,
		Body:             tmp,
		Format:           storage.UploadFormatCSV,
		Gzipped:          gzipped,
		UncompressedSize: csvSize,
	})
	if err != nil {
		return nil, uploadFailure(request, err)
	}

	return s.exportResponse(ctx, request, exporter, recordCount, uploadResponse), nil
}

// writeExportCSV writes the export to w, gzipped when asked, and returns the record count and CSV size.
func writeExportCSV(ctx context.Context, request *dto.ExportRequest, exporter StreamingExporter, w io.Writer, gzipped bool) (int, int64, error) {
	if !gzipped {
		csv := &countingWriter{w: w}
		recordCount, err := exporter.WriteData(ctx, request, csv)
		return recordCount, csv.n, err
	}

	gz := gzip.NewWriter(w)
	csv := &countingWriter{w: gz}
	recordCount, err := exporter.WriteData(ctx, request, csv)
	if err != nil {
		return 0, 0, err
	}
	if err := gz.Close(); err != nil {
		return 0, 0, ierr.WithError(err).
			WithHint("Failed to compress export").
			Mark(ierr.ErrSystem)
	}
	return recordCount, csv.n, nil
}

// countingWriter counts the bytes written through it.
type countingWriter struct {
	w io.Writer
	n int64
}

func (cw *countingWriter) Write(p []byte) (int, error) {
	n, err := cw.w.Write(p)
	cw.n += int64(n)
	return n, err
}

// exportObjectKey builds <key_prefix>/<entity>/<entity>-<start>-<end>[-customers-<digest>][-filter-<digest>].csv[.gz].
// A customer-filtered run gets its own key so it never replaces the full export of the same window.
func exportObjectKey(request *dto.ExportRequest, exporter Exporter) string {
	startTimeStr := request.StartTime.Format("060102150405")
	endTimeStr := request.EndTime.Format("060102150405")
	filenamePrefix := exporter.GetFilenamePrefix()
	filename := fmt.Sprintf("%s-%s-%s", filenamePrefix, startTimeStr, endTimeStr)
	if len(request.CustomerExternalIDs) > 0 {
		filename += "-customers-" + customerFilterDigest(request.CustomerExternalIDs)
	}
	if cf := request.SourceConfig.GetCustomerFilter(); cf != nil {
		filename += "-filter-" + jsonDigest(cf)
	}
	if request.ManagedCopy {
		if suffix := runKeySuffix(request.TaskID); suffix != "" {
			filename += "-" + suffix
		}
	}
	return storage.ObjectKey(request.JobConfig.KeyPrefix, filenamePrefix, filename, "csv", request.JobConfig.Compression == types.S3CompressionTypeGzip)
}

func runKeySuffix(taskID string) string {
	if len(taskID) > 12 {
		taskID = taskID[len(taskID)-12:]
	}
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			return r
		}
		return '-'
	}, taskID)
}

func (s *ExportService) exportResponse(ctx context.Context, request *dto.ExportRequest, exporter Exporter, recordCount int, uploadResponse *storage.UploadResponse) *dto.ExportResponse {
	s.logger.Info(ctx, "successfully uploaded export",
		"file_url", uploadResponse.FileURL,
		"file_size_bytes", uploadResponse.FileSizeBytes)

	response := &dto.ExportResponse{
		EntityType:    request.EntityType,
		RecordCount:   recordCount,
		FileURL:       uploadResponse.FileURL,
		FileSizeBytes: uploadResponse.FileSizeBytes,
		ExportedAt:    uploadResponse.UploadedAt,
	}
	if withMetadata, ok := exporter.(RunMetadataExporter); ok {
		response.Metadata = withMetadata.RunMetadata()
	}
	return response
}

func (s *ExportService) resolveExportStore(ctx context.Context, request *dto.ExportRequest, conn *connection.Connection) (storage.Storage, error) {
	if request.JobConfig == nil {
		return nil, ierr.NewError("job configuration is required").
			WithHint("job configuration must be provided for storage uploads").
			Mark(ierr.ErrValidation)
	}

	if request.ManagedCopy {
		return s.resolvePlatformExportStore(ctx, request)
	}

	if err := s.checkManagedDestination(ctx, conn, request.JobConfig); err != nil {
		return nil, err
	}
	return s.storageResolver.ForConnectionExport(ctx, request.ConnectionID, request.JobConfig)
}

// checkManagedDestination pins managed connections to the platform bucket.
func (s *ExportService) checkManagedDestination(ctx context.Context, conn *connection.Connection, cfg *types.S3JobConfig) error {
	if conn == nil || conn.SyncConfig == nil || conn.SyncConfig.Storage == nil || !conn.SyncConfig.Storage.IsFlexpriceManaged {
		return nil
	}
	if s.config == nil {
		return ierr.NewError("managed export destination unavailable").Mark(ierr.ErrValidation)
	}
	bucket := s.config.FlexpriceS3Exports.Bucket
	if conn.ProviderType == types.SecretProviderGCS {
		bucket = s.config.FlexpriceGCSExports.Bucket
	}
	inScope := storage.InManagedScope(types.GetTenantID(ctx), types.GetEnvironmentID(ctx), cfg.KeyPrefix)
	if bucket == "" || cfg.Bucket != bucket || !inScope {
		return ierr.NewError("managed export destination mismatch").
			WithHint("job config does not match the Flexprice export bucket or tenant prefix").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// Platform store, validated against job config.
func (s *ExportService) resolvePlatformExportStore(ctx context.Context, request *dto.ExportRequest) (storage.Storage, error) {
	store, err := s.storageResolver.ForPlatform(ctx, storage.PurposeExport)
	if err != nil {
		return nil, err
	}

	_, bucket, _, err := storage.ParseFileURL(store.FileURL("x"))
	if err != nil {
		return nil, err
	}

	cfg := request.JobConfig
	cfgProvider := cfg.Provider
	if cfgProvider == "" {
		cfgProvider = types.SecretProviderS3
	}
	prefix := storage.ManagedExportPrefix(types.GetTenantID(ctx), types.GetEnvironmentID(ctx))
	if cfg.Bucket != bucket || string(cfgProvider) != string(store.Provider()) || !storage.IsCleanKey(cfg.KeyPrefix) || !strings.HasPrefix(cfg.KeyPrefix, prefix) {
		return nil, ierr.NewError("managed export destination mismatch").
			WithHint("job config does not match the Flexprice export bucket or tenant prefix").
			Mark(ierr.ErrValidation)
	}
	return store, nil
}

func (s *ExportService) uploadToStorage(ctx context.Context, request *dto.ExportRequest, exporter Exporter, store storage.Storage, csvBytes []byte, recordCount int) (*dto.ExportResponse, error) {
	key := exportObjectKey(request, exporter)
	gzipped := request.JobConfig.Compression == types.S3CompressionTypeGzip
	body := csvBytes
	if gzipped {
		zipped, err := storagetypes.Gzip(csvBytes)
		if err != nil {
			return nil, err
		}
		body = zipped
	}

	// Use resolved destination, not JobConfig.Bucket.
	s.logger.Info(ctx, "uploading export",
		"connection_id", request.ConnectionID,
		"provider", store.Provider(),
		"destination", store.FileURL(key))

	uploadResponse, err := store.UploadStream(ctx, &storage.StreamUploadRequest{
		Key:              key,
		Body:             bytes.NewReader(body),
		Format:           storage.UploadFormatCSV,
		Gzipped:          gzipped,
		UncompressedSize: int64(len(csvBytes)),
	})
	if err != nil {
		return nil, uploadFailure(request, err)
	}

	return s.exportResponse(ctx, request, exporter, recordCount, uploadResponse), nil
}

// getExporter returns the appropriate exporter for the given entity type
func (s *ExportService) getExporter(entityType types.ScheduledTaskEntityType) Exporter {
	switch entityType {
	case types.ScheduledTaskEntityTypeEvents:
		return NewEventExporter(s.meterUsageRepo, s.priceRepo, s.integrationFactory, s.config, s.logger)
	case types.ScheduledTaskEntityTypeInvoice:
		return NewInvoiceExporter(s.invoiceRepo, s.customerRepo, s.integrationFactory, s.logger)
	case types.ScheduledTaskEntityTypeCreditTopups:
		if s.walletRepo == nil {
			s.logger.Info(context.Background(), "wallet repository not configured for credit topup export")
			return nil
		}
		return NewCreditTopupExporter(s.walletRepo, s.customerRepo, s.integrationFactory, s.logger)
	case types.ScheduledTaskEntityTypeWalletDebits:
		if s.walletRepo == nil {
			s.logger.Info(context.Background(), "wallet repository not configured for wallet debit export")
			return nil
		}
		return NewWalletDebitExporter(s.walletRepo, s.logger)
	case types.ScheduledTaskEntityTypeWalletLedger:
		if s.walletRepo == nil {
			s.logger.Info(context.Background(), "wallet repository not configured for wallet ledger export")
			return nil
		}
		return NewWalletLedgerExporter(s.walletRepo, s.customerRepo, s.logger)
	case types.ScheduledTaskEntityTypeCreditUsage:
		if s.walletRepo == nil || s.walletBalanceGetter == nil || s.customerRepo == nil {
			s.logger.Info(context.Background(), "wallet or customer repository not configured for credit usage export",
				"wallet_repo_nil", s.walletRepo == nil,
				"wallet_balance_getter_nil", s.walletBalanceGetter == nil,
				"customer_repo_nil", s.customerRepo == nil)
			return nil
		}
		return NewCreditUsageExporter(s.walletRepo, s.customerRepo, s.walletBalanceGetter, s.integrationFactory, s.logger)
	case types.ScheduledTaskEntityTypeRevenueFacts:
		if s.revenueFactRepo == nil {
			s.logger.Info(context.Background(), "revenue fact repository not configured for revenue facts export")
			return nil
		}
		return NewRevenueFactsExporter(s.revenueFactRepo, s.logger)
	case types.ScheduledTaskEntityTypeUsageAnalytics:
		if s.customerRepo == nil || s.subscriptionLineItemRepo == nil {
			s.logger.Info(context.Background(), "customer or subscription line item repository not configured for usage analytics export",
				"customer_repo_nil", s.customerRepo == nil,
				"subscription_line_item_repo_nil", s.subscriptionLineItemRepo == nil)
			return nil
		}
		return NewUsageAnalyticsExporter(s.customerRepo, s.eventRepo, s.subscriptionLineItemRepo, s.usageAnalyticsGetter, s.logger)
	case types.ScheduledTaskEntityTypeReport, types.ScheduledTaskEntityTypeAnalyticsView:
		if s.reportRunner == nil {
			s.logger.Info(context.Background(), "report runner not configured for report export")
			return nil
		}
		return NewReportExporter(s.reportRunner, entityType, s.customerRepo)
	case types.ScheduledTaskEntityTypeCustomers:
		if s.customerRepo == nil {
			s.logger.Info(context.Background(), "customer repository not configured for customers export")
			return nil
		}
		return NewCustomersExporter(s.customerRepo)
	default:
		return nil
	}
}

// customerFilterDigest names a customer selection independently of its order.
func customerFilterDigest(customerExternalIDs []string) string {
	ids := lo.Uniq(customerExternalIDs)
	sort.Strings(ids)
	// JSON, not a joined string: an ID may contain the separator.
	return jsonDigest(ids)
}

// Struct JSON is canonical: fixed field order.
func jsonDigest(v any) string {
	encoded, _ := json.Marshal(v)
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:6])
}

// DestinationUpload is one destination's outcome.
type DestinationUpload struct {
	Destination types.ExportDestination
	ObjectKey   string
	FileURL     string
	Status      string
	Detail      string
}

// ExportToDestinations uploads one export everywhere.
func (s *ExportService) ExportToDestinations(ctx context.Context, request *dto.ExportRequest, dests []types.ExportDestination, scope func(ctx context.Context, conn *connection.Connection) (context.Context, error)) (*dto.ExportResponse, []DestinationUpload, error) {
	ctx = types.SetTenantID(ctx, request.TenantID)
	ctx = types.SetEnvironmentID(ctx, request.EnvID)

	if request.JobConfig == nil {
		return nil, nil, ierr.NewError("job configuration is required").
			WithHint("job configuration must be provided for exports").
			Mark(ierr.ErrValidation)
	}

	if len(request.JobConfig.GetExportMetadataFields()) > 0 {
		if err := request.JobConfig.GetExportMetadataFields().ValidateAndDefault(request.EntityType); err != nil {
			return nil, nil, err
		}
	}

	exporter := s.getExporter(request.EntityType)
	if exporter == nil {
		return nil, nil, ierr.NewError("unknown entity type").
			WithHintf("entity type '%s' is not supported", request.EntityType).
			Mark(ierr.ErrValidation)
	}

	return s.exportToDestinations(ctx, request, exporter, dests, scope)
}

func (s *ExportService) exportToDestinations(ctx context.Context, request *dto.ExportRequest, exporter Exporter, dests []types.ExportDestination, scope func(ctx context.Context, conn *connection.Connection) (context.Context, error)) (*dto.ExportResponse, []DestinationUpload, error) {
	gzipped := request.JobConfig.Compression == types.S3CompressionTypeGzip

	var (
		recordCount int
		csvSize     int64
		open        func() io.ReadSeeker
	)

	if streaming, ok := exporter.(StreamingExporter); ok {
		tmp, count, size, err := s.stageExportFile(ctx, request, streaming)
		if err != nil {
			return nil, nil, err
		}
		defer discardExportFile(tmp)

		info, err := tmp.Stat()
		if err != nil {
			return nil, nil, ierr.WithError(err).
				WithHint("Failed to read staged export").
				Mark(ierr.ErrSystem)
		}
		recordCount, csvSize = count, size
		open = func() io.ReadSeeker {
			return io.NewSectionReader(tmp, 0, info.Size())
		}
	} else {
		csvBytes, count, err := exporter.PrepareData(ctx, request)
		if err != nil {
			return nil, nil, err
		}

		body := csvBytes
		if gzipped {
			body, err = storagetypes.Gzip(csvBytes)
			if err != nil {
				return nil, nil, err
			}
		}
		recordCount, csvSize = count, int64(len(csvBytes))
		open = func() io.ReadSeeker {
			return bytes.NewReader(body)
		}
	}

	results := make([]DestinationUpload, 0, len(dests))
	var response *dto.ExportResponse

	for _, dest := range dests {
		result, upload := s.uploadToDestination(ctx, request, exporter, dest, scope, open(), csvSize, gzipped)
		results = append(results, result)
		if upload != nil && response == nil {
			response = s.exportResponse(ctx, request, exporter, recordCount, upload)
		}
	}

	if response == nil {
		return nil, results, ierr.WithError(ErrDestinationWrite).
			WithHint(DestinationWriteMessage).
			Mark(ierr.ErrHTTPClient)
	}
	return response, results, nil
}

// uploadToDestination uploads to one destination.
func (s *ExportService) uploadToDestination(ctx context.Context, request *dto.ExportRequest, exporter Exporter, dest types.ExportDestination, scope func(ctx context.Context, conn *connection.Connection) (context.Context, error), body io.ReadSeeker, csvSize int64, gzipped bool) (DestinationUpload, *storage.UploadResponse) {
	result := DestinationUpload{Destination: dest, Status: types.ExportDeliveryStatusFailed}

	conn, err := s.connectionRepo.Get(ctx, dest.ConnectionID)
	if err != nil {
		if ierr.IsNotFound(err) {
			result.Detail = "Connection no longer exists"
			return result, nil
		}
		s.logger.Error(ctx, "failed to load export destination connection", "error", err, "connection_id", dest.ConnectionID)
		result.Detail = DestinationWriteMessage
		return result, nil
	}

	destCtx, err := scope(ctx, conn)
	if err != nil {
		s.logger.Error(ctx, "failed to scope export destination", "error", err, "connection_id", dest.ConnectionID)
		result.Detail = DestinationWriteMessage
		return result, nil
	}

	destRequest := *request
	destRequest.JobConfig = dest.JobConfig(request.JobConfig)
	result.ObjectKey = exportObjectKey(&destRequest, exporter)

	if err := destRequest.JobConfig.Validate(); err != nil {
		s.logger.Error(ctx, "invalid export destination config", "error", err, "connection_id", dest.ConnectionID)
		result.Detail = DestinationWriteMessage
		return result, nil
	}

	if err := s.checkManagedDestination(destCtx, conn, destRequest.JobConfig); err != nil {
		s.logger.Error(ctx, "export destination outside managed scope", "error", err, "connection_id", dest.ConnectionID)
		result.Detail = DestinationWriteMessage
		return result, nil
	}

	store, err := s.storageResolver.ForConnectionExport(destCtx, conn.ID, destRequest.JobConfig)
	if err != nil {
		s.logger.Error(ctx, "failed to resolve export destination storage", "error", err, "connection_id", dest.ConnectionID)
		result.Detail = DestinationWriteMessage
		return result, nil
	}

	upload, err := store.UploadStream(destCtx, &storage.StreamUploadRequest{
		Key:              result.ObjectKey,
		Body:             body,
		Format:           storage.UploadFormatCSV,
		Gzipped:          gzipped,
		UncompressedSize: csvSize,
	})
	if err != nil {
		s.logger.Error(ctx, "failed to upload export to destination", "error", err, "connection_id", dest.ConnectionID)
		result.Detail = DestinationWriteMessage
		return result, nil
	}

	result.Status = types.ExportDeliveryStatusDelivered
	result.FileURL = upload.FileURL
	return result, upload
}
