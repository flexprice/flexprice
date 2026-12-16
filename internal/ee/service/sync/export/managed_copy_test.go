package export

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/commitment"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/revenuefact"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/wallet"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/storage"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

type recordingStore struct {
	storage.Storage
	provider storage.Provider
	bucket   string
	keys     []string
	bodies   [][]byte
	gzipped  []bool
	// Overrides FileURL when set.
	fileURL   string
	uploadErr error
}

func (s *recordingStore) Provider() storage.Provider { return s.provider }

func (s *recordingStore) FileURL(key string) string {
	if s.fileURL != "" {
		return s.fileURL
	}
	scheme := "s3"
	if s.provider == storage.ProviderGCS {
		scheme = "gs"
	}
	return scheme + "://" + s.bucket + "/" + key
}

func (s *recordingStore) UploadStream(_ context.Context, req *storage.StreamUploadRequest) (*storage.UploadResponse, error) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	if s.uploadErr != nil {
		return nil, s.uploadErr
	}
	s.keys = append(s.keys, req.Key)
	s.bodies = append(s.bodies, body)
	s.gzipped = append(s.gzipped, req.Gzipped)
	return &storage.UploadResponse{FileURL: s.FileURL(req.Key), FileSizeBytes: req.UncompressedSize, UploadedAt: time.Now()}, nil
}

type managedResolver struct {
	storage.Resolver
	platform      storage.Storage
	connection    storage.Storage
	platformErr   error
	connectionErr error
}

func (r managedResolver) ForPlatform(context.Context, storage.Purpose) (storage.Storage, error) {
	return r.platform, r.platformErr
}

func (r managedResolver) ForConnectionExport(context.Context, *connection.Connection, *types.S3JobConfig) (storage.Storage, error) {
	return r.connection, r.connectionErr
}

type panicConnRepo struct {
	connection.Repository
	calls    int
	managed  bool
	err      error
	provider types.SecretProvider
}

func (r *panicConnRepo) Get(context.Context, string) (*connection.Connection, error) {
	r.calls++
	if r.err != nil {
		return nil, r.err
	}
	conn := &connection.Connection{ProviderType: types.SecretProviderS3}
	if r.provider != "" {
		conn.ProviderType = r.provider
	}
	if r.managed {
		conn.SyncConfig = &types.SyncConfig{Storage: &types.StorageExportConfig{IsFlexpriceManaged: true}}
	}
	return conn, nil
}

type csvExporter struct{}

func (csvExporter) PrepareData(context.Context, *dto.ExportRequest) ([]byte, int, error) {
	return []byte("a,b\n1,2\n"), 1, nil
}

func (csvExporter) GetFilenamePrefix() string { return "events" }

type failingExporter struct {
	csvExporter
	err error
}

func (f failingExporter) PrepareData(context.Context, *dto.ExportRequest) ([]byte, int, error) {
	return nil, 0, f.err
}

func managedRequest(managed bool, cfg *types.S3JobConfig) *dto.ExportRequest {
	return &dto.ExportRequest{
		EntityType:   types.ScheduledTaskEntityTypeEvents,
		ConnectionID: "conn_1",
		TenantID:     "t1",
		EnvID:        "e1",
		StartTime:    time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		EndTime:      time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
		JobConfig:    cfg,
		ManagedCopy:  managed,
	}
}

func managedService(platform, conn storage.Storage, repo *panicConnRepo) *ExportService {
	return &ExportService{
		connectionRepo:  repo,
		storageResolver: managedResolver{platform: platform, connection: conn},
		logger:          logger.NewNoopLogger(),
	}
}

func platformCfg(prefix string) *types.S3JobConfig {
	return &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "platform-bucket", Region: "ap-south-1", Provider: types.SecretProviderS3, KeyPrefix: prefix}}
}

func TestExport_ManagedCopyWritesPlatformBucket(t *testing.T) {
	platform := &recordingStore{provider: storage.ProviderS3, bucket: "platform-bucket"}
	repo := &panicConnRepo{}
	svc := managedService(platform, nil, repo)

	resp, err := svc.executeExport(context.Background(), managedRequest(true, platformCfg("exports/t1/e1/st_1")), csvExporter{})

	require.NoError(t, err)
	require.Zero(t, repo.calls)
	require.Len(t, platform.keys, 1)
	require.True(t, strings.HasPrefix(platform.keys[0], "exports/t1/e1/st_1/"), platform.keys[0])
	require.True(t, strings.HasPrefix(resp.FileURL, "s3://platform-bucket/exports/t1/e1/st_1/"), resp.FileURL)
}

func TestExport_GzipConfigUploadsGzippedBody(t *testing.T) {
	tests := []struct {
		name    string
		managed bool
		cfg     *types.S3JobConfig
	}{
		{"platform bucket", true, &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "platform-bucket", Provider: types.SecretProviderS3, KeyPrefix: "exports/t1/e1/st_1"}, Compression: types.S3CompressionTypeGzip}},
		{"customer bucket", false, &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "customer-bucket", KeyPrefix: "mine"}, Compression: types.S3CompressionTypeGzip}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &recordingStore{provider: storage.ProviderS3, bucket: tt.cfg.Bucket}
			svc := managedService(store, store, &panicConnRepo{})

			resp, err := svc.executeExport(context.Background(), managedRequest(tt.managed, tt.cfg), csvExporter{})

			require.NoError(t, err)
			require.Len(t, store.keys, 1)
			require.True(t, strings.HasSuffix(store.keys[0], ".csv.gz"), store.keys[0])
			require.True(t, store.gzipped[0])
			gz, err := gzip.NewReader(bytes.NewReader(store.bodies[0]))
			require.NoError(t, err)
			csv, err := io.ReadAll(gz)
			require.NoError(t, err)
			require.Equal(t, "a,b\n1,2\n", string(csv))
			require.Equal(t, int64(len(csv)), resp.FileSizeBytes)
		})
	}
}

func TestExport_NoCompressionUploadsPlainBody(t *testing.T) {
	store := &recordingStore{provider: storage.ProviderS3, bucket: "platform-bucket"}
	svc := managedService(store, nil, &panicConnRepo{})

	_, err := svc.executeExport(context.Background(), managedRequest(true, platformCfg("exports/t1/e1/st_1")), csvExporter{})

	require.NoError(t, err)
	require.True(t, strings.HasSuffix(store.keys[0], ".csv"), store.keys[0])
	require.False(t, store.gzipped[0])
	require.Equal(t, "a,b\n1,2\n", string(store.bodies[0]))
}

func TestExport_ManagedCopyRejectsForeignPrefix(t *testing.T) {
	tests := []struct {
		name string
		cfg  *types.S3JobConfig
	}{
		{"other tenant", platformCfg("exports/t2/e1/st_1")},
		{"other env", platformCfg("exports/t1/e2/st_1")},
		{"no exports root", platformCfg("t1/e1/st_1")},
		{"prefix without trailing scope", platformCfg("exports/t1/e1")},
		{"dot-dot traversal", platformCfg("exports/t1/e1/../e2/st_1")},
		{"foreign bucket", &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "customer-bucket", Provider: types.SecretProviderS3, KeyPrefix: "exports/t1/e1/st_1"}}},
		{"provider mismatch", &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "platform-bucket", Provider: types.SecretProviderGCS, KeyPrefix: "exports/t1/e1/st_1"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			platform := &recordingStore{provider: storage.ProviderS3, bucket: "platform-bucket"}
			svc := managedService(platform, nil, &panicConnRepo{})

			_, err := svc.executeExport(context.Background(), managedRequest(true, tt.cfg), csvExporter{})

			require.Error(t, err)
			require.True(t, ierr.IsValidation(err))
			require.Empty(t, platform.keys)
		})
	}
}

func TestExport_ConnectionPathUnchanged(t *testing.T) {
	platform := &recordingStore{provider: storage.ProviderS3, bucket: "platform-bucket"}
	customer := &recordingStore{provider: storage.ProviderS3, bucket: "customer-bucket"}
	repo := &panicConnRepo{}
	svc := managedService(platform, customer, repo)

	resp, err := svc.executeExport(context.Background(), managedRequest(false, &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "customer-bucket", KeyPrefix: "mine"}}), csvExporter{})

	require.NoError(t, err)
	require.Equal(t, 1, repo.calls)
	require.Empty(t, platform.keys)
	require.Len(t, customer.keys, 1)
	require.True(t, strings.HasPrefix(resp.FileURL, "s3://customer-bucket/mine/"), resp.FileURL)
}

func TestExportObjectKey_ConnectionKeyHasNoRunSuffix(t *testing.T) {
	cfg := &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "customer-bucket", KeyPrefix: "mine"}}
	first, second := managedRequest(false, cfg), managedRequest(false, cfg)
	first.TaskID, second.TaskID = "export-wf/run:aaaa1111", "export-wf/run:bbbb2222"

	require.Equal(t, exportObjectKey(first, csvExporter{}), exportObjectKey(second, csvExporter{}))
	require.NotContains(t, exportObjectKey(first, csvExporter{}), "aaaa1111")
}

func TestResolvePlatformStore_RejectsUncleanPrefix(t *testing.T) {
	platform := &recordingStore{provider: storage.ProviderS3, bucket: "platform-bucket"}
	svc := managedService(platform, nil, &panicConnRepo{})
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "t1"), "e1")
	_, err := svc.resolvePlatformExportStore(ctx, managedRequest(true, platformCfg("exports/t1/e1/st_1")))
	require.NoError(t, err)
	legacy := platformCfg("exports/t1/e1/st_1")
	legacy.Provider = ""
	store, err := svc.resolvePlatformExportStore(ctx, managedRequest(true, legacy))
	require.NoError(t, err)
	require.Equal(t, storage.ProviderS3, store.Provider())
	for _, prefix := range []string{
		"exports/t1/e1/./x",
		"exports/t1/e1/../e2/x",
		"exports/t1/e1//x",
		"exports/t1/e1/a/../../e1/x",
	} {
		_, err := svc.resolvePlatformExportStore(ctx, managedRequest(true, platformCfg(prefix)))
		require.Error(t, err, prefix)
	}
}

func TestExportObjectKey_TaskIDMakesKeysDistinct(t *testing.T) {
	cfg := platformCfg("exports/t1/e1/st_1")
	first, second := managedRequest(true, cfg), managedRequest(true, cfg)
	first.TaskID, second.TaskID = "export-wf/run:aaaa1111", "export-wf/run:bbbb2222"

	k1, k2 := exportObjectKey(first, csvExporter{}), exportObjectKey(second, csvExporter{})

	require.NotEqual(t, k1, k2)
	require.NotContains(t, k1, ":")
	require.Equal(t, exportObjectKey(managedRequest(true, cfg), csvExporter{}), exportObjectKey(managedRequest(true, cfg), csvExporter{}))
	require.NotContains(t, exportObjectKey(managedRequest(true, cfg), csvExporter{}), "aaaa")
}

func TestExport_ManagedConnectionRechecksDestination(t *testing.T) {
	tests := []struct {
		name    string
		cfg     *types.S3JobConfig
		wantErr bool
	}{
		{"platform scope", &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "platform-bucket", KeyPrefix: "t1/e1"}}, false},
		{"exports scope", platformCfg("exports/t1/e1/st_1"), false},
		{"foreign bucket", &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "customer-bucket", KeyPrefix: "t1/e1"}}, true},
		{"other tenant", &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "platform-bucket", KeyPrefix: "t2/e1"}}, true},
		{"traversal", &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "platform-bucket", KeyPrefix: "t1/e1/../e2"}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &recordingStore{provider: storage.ProviderS3, bucket: tt.cfg.Bucket}
			svc := managedService(store, store, &panicConnRepo{managed: true})
			svc.config = &config.Configuration{FlexpriceS3Exports: config.FlexpriceS3ExportsConfig{Bucket: "platform-bucket"}}

			_, err := svc.executeExport(context.Background(), managedRequest(false, tt.cfg), csvExporter{})

			if tt.wantErr {
				require.Error(t, err)
				require.True(t, ierr.IsValidation(err))
				require.Empty(t, store.keys)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestExecuteExport_Failures(t *testing.T) {
	boom := errors.New("boom")
	cfg := platformCfg("exports/t1/e1/st_1")
	tests := []struct {
		name     string
		managed  bool
		cfg      *types.S3JobConfig
		repo     *panicConnRepo
		resolver managedResolver
		exporter Exporter
		appCfg   *config.Configuration
		wantErr  func(error) bool
		wantIs   error
	}{
		{name: "connection lookup fails", repo: &panicConnRepo{err: boom}, cfg: cfg, wantErr: ierr.IsDatabase},
		{name: "unsupported provider", repo: &panicConnRepo{provider: types.SecretProviderStripe}, cfg: cfg, wantErr: ierr.IsValidation},
		{name: "missing job config", managed: true, repo: &panicConnRepo{}, wantErr: ierr.IsValidation},
		{
			name: "platform storage unavailable", managed: true, repo: &panicConnRepo{}, cfg: cfg,
			resolver: managedResolver{platformErr: boom}, wantErr: ierr.IsHTTPClient, wantIs: boom,
		},
		{
			name: "connection storage unavailable", repo: &panicConnRepo{}, cfg: cfg,
			resolver: managedResolver{connectionErr: boom}, wantErr: ierr.IsHTTPClient, wantIs: boom,
		},
		{
			name: "platform file url unparsable", managed: true, repo: &panicConnRepo{}, cfg: cfg,
			resolver: managedResolver{platform: &recordingStore{provider: storage.ProviderS3, fileURL: "not-a-url"}},
			wantErr:  ierr.IsValidation,
		},
		{
			name: "managed connection without config", repo: &panicConnRepo{managed: true}, cfg: cfg,
			resolver: managedResolver{connection: &recordingStore{provider: storage.ProviderS3, bucket: "platform-bucket"}},
			wantErr:  ierr.IsValidation,
		},
		{
			name: "managed gcs connection checks gcs bucket", repo: &panicConnRepo{managed: true, provider: types.SecretProviderGCS},
			cfg:      &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "platform-bucket", KeyPrefix: "t1/e1"}},
			resolver: managedResolver{connection: &recordingStore{provider: storage.ProviderGCS, bucket: "platform-bucket"}},
			appCfg: &config.Configuration{
				FlexpriceS3Exports:  config.FlexpriceS3ExportsConfig{Bucket: "platform-bucket"},
				FlexpriceGCSExports: config.FlexpriceGCSExportsConfig{Bucket: "gcs-bucket"},
			},
			wantErr: ierr.IsValidation,
		},
		{
			name: "prepare data fails", managed: true, repo: &panicConnRepo{}, cfg: cfg, exporter: failingExporter{err: boom},
			resolver: managedResolver{platform: &recordingStore{provider: storage.ProviderS3, bucket: "platform-bucket"}},
			wantIs:   boom,
		},
		{
			name: "upload fails", managed: true, repo: &panicConnRepo{}, cfg: cfg,
			resolver: managedResolver{platform: &recordingStore{provider: storage.ProviderS3, bucket: "platform-bucket", uploadErr: boom}},
			wantErr:  ierr.IsHTTPClient, wantIs: boom,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := &ExportService{
				connectionRepo:  tt.repo,
				storageResolver: tt.resolver,
				logger:          logger.NewNoopLogger(),
				config:          tt.appCfg,
			}
			exporter := tt.exporter
			if exporter == nil {
				exporter = csvExporter{}
			}

			resp, err := svc.executeExport(context.Background(), managedRequest(tt.managed, tt.cfg), exporter)

			require.Error(t, err)
			require.Nil(t, resp)
			if tt.wantErr != nil {
				require.True(t, tt.wantErr(err), "got %v", err)
			}
			if tt.wantIs != nil {
				require.ErrorIs(t, err, tt.wantIs)
			}
		})
	}
}

func TestRunKeySuffix(t *testing.T) {
	tests := []struct{ in, want string }{
		{"", ""},
		{"task_123", "task_123"},
		{"export-wf/run:aaaa1111", "run-aaaa1111"},
		{"0123456789abcdefghij", "89abcdefghij"},
	}
	for _, tt := range tests {
		require.Equal(t, tt.want, runKeySuffix(tt.in), tt.in)
	}
}

func TestUploadFailure_TagsOnlyCustomerConnections(t *testing.T) {
	raw := io.ErrUnexpectedEOF
	require.ErrorIs(t, uploadFailure(&dto.ExportRequest{}, raw), ErrDestinationWrite)
	require.NotErrorIs(t, uploadFailure(&dto.ExportRequest{ManagedCopy: true}, raw), ErrDestinationWrite)
}

func TestExportObjectKey_CustomerSelectionsGetOwnKeys(t *testing.T) {
	cfg := &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "customer-bucket", KeyPrefix: "mine"}}
	full := exportObjectKey(managedRequest(false, cfg), csvExporter{})

	byIDs := managedRequest(false, cfg)
	byIDs.CustomerExternalIDs = []string{"b", "a"}
	reordered := managedRequest(false, cfg)
	reordered.CustomerExternalIDs = []string{"a", "b", "a"}
	require.Equal(t, exportObjectKey(byIDs, csvExporter{}), exportObjectKey(reordered, csvExporter{}))
	require.Contains(t, exportObjectKey(byIDs, csvExporter{}), "-customers-")

	byFilter := managedRequest(false, cfg)
	byFilter.SourceConfig = &types.ExportSourceConfig{CustomerFilter: &types.CustomerFilter{Email: "a@b.co"}}
	otherFilter := managedRequest(false, cfg)
	otherFilter.SourceConfig = &types.ExportSourceConfig{CustomerFilter: &types.CustomerFilter{Email: "c@d.co"}}
	require.Contains(t, exportObjectKey(byFilter, csvExporter{}), "-filter-")
	require.NotEqual(t, exportObjectKey(byFilter, csvExporter{}), exportObjectKey(otherFilter, csvExporter{}))
	require.NotEqual(t, full, exportObjectKey(byFilter, csvExporter{}))
	require.NotEqual(t, full, exportObjectKey(byIDs, csvExporter{}))
}

type stubBalanceGetter struct{ WalletBalanceGetter }

type stubUsageGetter struct{ UsageAnalyticsGetter }

type stubReportRunner struct{ ReportRunner }

type stubWalletRepo struct{ wallet.Repository }

type stubCustomerRepo struct{ customer.Repository }

type stubLineItemRepo struct {
	subscription.LineItemRepository
}

type stubCommitmentRepo struct{ commitment.Repository }

type stubRevenueRepo struct{ revenuefact.Repository }

func TestGetExporter_RequiresItsRepositories(t *testing.T) {
	full := &ExportService{
		walletRepo:               stubWalletRepo{},
		walletBalanceGetter:      stubBalanceGetter{},
		customerRepo:             stubCustomerRepo{},
		usageAnalyticsGetter:     stubUsageGetter{},
		subscriptionLineItemRepo: stubLineItemRepo{},
		commitmentRepo:           stubCommitmentRepo{},
		revenueFactRepo:          stubRevenueRepo{},
		reportRunner:             stubReportRunner{},
		logger:                   logger.NewNoopLogger(),
	}
	empty := &ExportService{logger: logger.NewNoopLogger()}

	tests := []struct {
		entity     types.ScheduledTaskEntityType
		needsDeps  bool
		wantPrefix string
	}{
		{types.ScheduledTaskEntityTypeEvents, false, ""},
		{types.ScheduledTaskEntityTypeInvoice, false, ""},
		{types.ScheduledTaskEntityTypeCreditTopups, true, ""},
		{types.ScheduledTaskEntityTypeWalletDebits, true, ""},
		{types.ScheduledTaskEntityTypeWalletLedger, true, ""},
		{types.ScheduledTaskEntityTypeCreditUsage, true, ""},
		{types.ScheduledTaskEntityTypeRevenueFacts, true, ""},
		{types.ScheduledTaskEntityTypeUsageAnalytics, true, ""},
		{types.ScheduledTaskEntityTypeReport, true, ""},
		{types.ScheduledTaskEntityTypeAnalyticsView, true, ""},
		{types.ScheduledTaskEntityTypeCustomers, true, "customers"},
	}
	for _, tt := range tests {
		t.Run(string(tt.entity), func(t *testing.T) {
			exporter := full.getExporter(t.Context(), tt.entity)
			require.NotNil(t, exporter)
			if tt.wantPrefix != "" {
				require.Equal(t, tt.wantPrefix, exporter.GetFilenamePrefix())
			}
			if tt.needsDeps {
				require.Nil(t, empty.getExporter(t.Context(), tt.entity))
			}
		})
	}
	require.Nil(t, full.getExporter(t.Context(), "nope"))
}
