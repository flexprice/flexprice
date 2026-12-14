package export_test

import (
	"context"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/ee/service"
	syncExport "github.com/flexprice/flexprice/internal/ee/service/sync/export"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/storage"
	"github.com/flexprice/flexprice/internal/temporal/activities/export"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

type scopeRecordingStore struct {
	storage.Storage
	owner map[string]string
	id    string
	keys  *[]string
}

func (s scopeRecordingStore) FileURL(key string) string { return "s3://" + s.id + "/" + key }

func (s scopeRecordingStore) UploadStream(ctx context.Context, req *storage.StreamUploadRequest) (*storage.UploadResponse, error) {
	s.owner[s.id] = types.GetBillingEntityID(ctx)
	*s.keys = append(*s.keys, req.Key)
	return &storage.UploadResponse{FileURL: s.FileURL(req.Key)}, nil
}

type scopeResolver struct {
	storage.Resolver
	owner map[string]string
	keys  *[]string
}

func (r scopeResolver) ForConnectionExport(_ context.Context, id string, _ *types.S3JobConfig) (storage.Storage, error) {
	return scopeRecordingStore{owner: r.owner, id: id, keys: r.keys}, nil
}

type stubReportRunner struct {
	syncExport.ReportRunner
}

func (stubReportRunner) RunReportForExport(context.Context, string, *types.ReportParams, string) (*dto.AnalyticsQueryResult, error) {
	return &dto.AnalyticsQueryResult{
		Columns: []*dto.AnalyticsColumn{{Name: "a"}},
		Rows:    [][]string{{"1"}},
	}, nil
}

func TestExportDataToDestinations_ScopesEachConnection(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "t1"), "e1")
	connRepo := testutil.NewInMemoryConnectionStore()
	owners := map[string]string{"c1": "be_1", "c2": "be_2"}
	dests := []types.ExportDestination{}
	for id, owner := range owners {
		owner := owner
		require.NoError(t, connRepo.Create(ctx, &connection.Connection{
			ID:              id,
			ProviderType:    types.SecretProviderS3,
			BillingEntityID: &owner,
			EnvironmentID:   "e1",
			BaseModel:       types.BaseModel{TenantID: "t1", Status: types.StatusPublished},
		}))
		dests = append(dests, types.ExportDestination{ConnectionID: id, Bucket: "b", Region: "us-east-1", KeyPrefix: id})
	}

	seenOwner := map[string]string{}
	var keys []string
	a := export.NewExportActivity(
		nil, nil, nil, nil, nil, nil,
		connRepo,
		nil,
		scopeResolver{owner: seenOwner, keys: &keys},
		nil,
		logger.NewNoopLogger(),
		nil, nil, nil, nil,
		stubReportRunner{},
		service.NewBillingEntityService(service.ServiceParams{ConnectionRepo: connRepo}),
	)
	in := export.ExportDataToDestinationsInput{
		ExportDataInput: export.ExportDataInput{
			EntityType:   types.ScheduledTaskEntityTypeReport,
			TenantID:     "t1",
			EnvID:        "e1",
			JobConfig:    &types.S3JobConfig{},
			SourceConfig: &types.ExportSourceConfig{ReportKey: "rk"},
		},
		Destinations: dests,
	}

	out, err := a.ExportDataToDestinations(ctx, in)

	require.NoError(t, err)
	require.Len(t, out.Results, 2)
	for _, r := range out.Results {
		require.Equal(t, types.ExportDeliveryStatusDelivered, r.Status)
	}
	require.Equal(t, owners, seenOwner)
	require.Len(t, keys, 2)
	require.NotEmpty(t, out.FileURL)

	out2, err := a.ExportDataToDestinations(ctx, in)
	require.NoError(t, err)
	require.Equal(t, out.Results[0].ObjectKey, out2.Results[0].ObjectKey)
}
