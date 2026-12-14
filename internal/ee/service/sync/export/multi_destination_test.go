package export

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/connection"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/storage"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

type countingStreamExporter struct {
	csvExporter
	writes int
}

func (e *countingStreamExporter) WriteData(_ context.Context, _ *dto.ExportRequest, w io.Writer) (int, error) {
	e.writes++
	_, err := w.Write([]byte("a,b\n1,2\n"))
	return 1, err
}

type destRepo struct {
	connection.Repository
	missing map[string]bool
	managed map[string]bool
}

func (r destRepo) Get(_ context.Context, id string) (*connection.Connection, error) {
	if r.missing[id] {
		return nil, ierr.NewError("gone").Mark(ierr.ErrNotFound)
	}
	conn := &connection.Connection{ID: id, ProviderType: types.SecretProviderS3}
	if r.managed[id] {
		conn.SyncConfig = &types.SyncConfig{Storage: &types.StorageExportConfig{IsFlexpriceManaged: true}}
	}
	return conn, nil
}

type destResolver struct {
	storage.Resolver
	stores map[string]storage.Storage
}

func (r destResolver) ForConnectionExport(_ context.Context, id string, _ *types.S3JobConfig) (storage.Storage, error) {
	return r.stores[id], nil
}

func TestExportToDestinations(t *testing.T) {
	dests := []types.ExportDestination{
		{ConnectionID: "c1", Bucket: "b1", Region: "us-east-1", KeyPrefix: "p1"},
		{ConnectionID: "c2", Bucket: "b2", Region: "us-east-1", KeyPrefix: "p2"},
	}
	tests := []struct {
		name         string
		missing      map[string]bool
		failUpload   map[string]bool
		wantErr      bool
		wantStatuses []string
		wantDetail   string
		nonStreaming bool
		gzip         bool
		managed      map[string]bool
	}{
		{"two_ok", nil, nil, false, []string{"delivered", "delivered"}, "", false, false, nil},
		{"two_ok_non_streaming_gzip", nil, nil, false, []string{"delivered", "delivered"}, "", true, true, nil},
		{"one_fails", nil, map[string]bool{"c2": true}, false, []string{"delivered", "failed"}, DestinationWriteMessage, false, false, nil},
		{"all_fail", nil, map[string]bool{"c1": true, "c2": true}, true, nil, "", false, false, nil},
		{"missing_connection", map[string]bool{"c1": true}, nil, false, []string{"failed", "delivered"}, "Connection no longer exists", false, false, nil},
		{"managed_outside_tenant_scope", nil, nil, false, []string{"failed", "delivered"}, DestinationWriteMessage, false, false, map[string]bool{"c1": true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s1 := &recordingStore{provider: storage.ProviderS3, bucket: "b1"}
			s2 := &recordingStore{provider: storage.ProviderS3, bucket: "b2"}
			if tt.failUpload["c1"] {
				s1.uploadErr = errors.New("boom")
			}
			if tt.failUpload["c2"] {
				s2.uploadErr = errors.New("boom")
			}
			svc := &ExportService{
				connectionRepo:  destRepo{missing: tt.missing, managed: tt.managed},
				storageResolver: destResolver{stores: map[string]storage.Storage{"c1": s1, "c2": s2}},
				logger:          logger.NewNoopLogger(),
				config:          &config.Configuration{FlexpriceS3Exports: config.FlexpriceS3ExportsConfig{Bucket: "platform"}},
			}
			var scoped []string
			scope := func(ctx context.Context, conn *connection.Connection) (context.Context, error) {
				scoped = append(scoped, conn.ID)
				return ctx, nil
			}
			exp := &countingStreamExporter{}
			var exporter Exporter = exp
			if tt.nonStreaming {
				exporter = csvExporter{}
			}
			cfg := &types.S3JobConfig{}
			if tt.gzip {
				cfg.Compression = types.S3CompressionTypeGzip
			}
			req := managedRequest(false, cfg)

			resp, results, err := svc.exportToDestinations(context.Background(), req, exporter, dests, scope)

			if tt.wantErr {
				require.ErrorIs(t, err, ErrDestinationWrite)
				return
			}
			require.NoError(t, err)
			if !tt.nonStreaming {
				require.Equal(t, 1, exp.writes)
			}
			require.Len(t, results, 2)
			for i, status := range tt.wantStatuses {
				require.Equal(t, status, results[i].Status)
			}
			if tt.name == "two_ok" || tt.nonStreaming {
				require.Equal(t, s1.bodies[0], s2.bodies[0])
				body := s1.bodies[0]
				if tt.gzip {
					require.Equal(t, []bool{true}, s1.gzipped)
					require.Equal(t, []bool{true}, s2.gzipped)
					reader, err := gzip.NewReader(bytes.NewReader(body))
					require.NoError(t, err)
					body, err = io.ReadAll(reader)
					require.NoError(t, err)
				}
				require.Equal(t, "a,b\n1,2\n", string(body))
				require.Contains(t, s1.keys[0], "p1/")
				require.Contains(t, s2.keys[0], "p2/")
				require.Equal(t, []string{"c1", "c2"}, scoped)
			}
			if tt.wantDetail != "" {
				for _, r := range results {
					if r.Status == types.ExportDeliveryStatusFailed {
						require.Equal(t, tt.wantDetail, r.Detail)
					}
				}
			}
			for _, r := range results {
				if r.Status == types.ExportDeliveryStatusDelivered {
					require.Equal(t, r.FileURL, resp.FileURL)
					break
				}
			}
		})
	}
}
