package types

import (
	"encoding/json"
	"net"
	"strconv"
	"strings"
	"testing"

	"github.com/cockroachdb/errors"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/validator"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScheduledTaskEntityType_ValidateAnalyticsView(t *testing.T) {
	require.NoError(t, ScheduledTaskEntityTypeAnalyticsView.Validate())
}

// TestStorageExportConfig_ValidateForProvider_RegionRequirement covers Finding B:
// Region must be required for S3 but must NOT be required for GCS, since GCS
// buckets in this codebase's usage don't carry a region requirement (see
// gcsbackend.Config, which has no Region field at all).
func TestStorageExportConfig_ValidateForProvider_RegionRequirement(t *testing.T) {
	t.Run("GCS with empty region passes", func(t *testing.T) {
		cfg := &StorageExportConfig{
			Bucket: "my-gcs-bucket",
			Region: "",
		}
		err := cfg.ValidateForProvider(SecretProviderGCS)
		assert.NoError(t, err)
	})

	t.Run("S3 with empty region fails", func(t *testing.T) {
		cfg := &StorageExportConfig{
			Bucket: "my-s3-bucket",
			Region: "",
		}
		err := cfg.ValidateForProvider(SecretProviderS3)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "region")
	})

	t.Run("S3 with region passes", func(t *testing.T) {
		cfg := &StorageExportConfig{
			Bucket: "my-s3-bucket",
			Region: "us-west-2",
		}
		err := cfg.ValidateForProvider(SecretProviderS3)
		assert.NoError(t, err)
	})

	t.Run("flexprice-managed skips region check for any provider", func(t *testing.T) {
		cfg := &StorageExportConfig{
			IsFlexpriceManaged: true,
		}
		assert.NoError(t, cfg.ValidateForProvider(SecretProviderS3))
		assert.NoError(t, cfg.ValidateForProvider(SecretProviderGCS))
	})

	t.Run("nil config is valid", func(t *testing.T) {
		var cfg *StorageExportConfig
		assert.NoError(t, cfg.ValidateForProvider(SecretProviderS3))
	})

	t.Run("missing bucket still fails regardless of provider", func(t *testing.T) {
		cfg := &StorageExportConfig{Region: "us-west-2"}
		err := cfg.ValidateForProvider(SecretProviderS3)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "bucket")
	})

	t.Run("plain Validate (no-arg, used implicitly by Ent) does not require region", func(t *testing.T) {
		// This is the method Ent's generated code calls with no provider-type
		// context; it must never hard-require Region for any provider, since it
		// cannot tell S3 apart from GCS.
		cfg := &StorageExportConfig{
			Bucket: "my-gcs-bucket",
			Region: "",
		}
		assert.NoError(t, cfg.Validate())
	})
}

// Wildcard DNS such as nip.io resolves "127-0-0-1.nip.io" to loopback while
// "nip.io" itself is public, so the virtual-hosted bucket host must be checked.
func TestS3JobConfig_Validate_VirtualHostedBucketHost(t *testing.T) {
	validator.StubResolverFuncForTest(t, func(host string) ([]net.IP, error) {
		if strings.HasPrefix(host, "127-0-0-1.") {
			return []net.IP{net.ParseIP("127.0.0.1")}, nil
		}
		return []net.IP{net.ParseIP("93.184.216.34")}, nil
	})

	newConfig := func(bucket string, usePathStyle bool) *S3JobConfig {
		return &S3JobConfig{
			ExportStorage: ExportStorage{Bucket: bucket, Region: "us-east-1", EndpointURL: "https://nip.io", UsePathStyle: usePathStyle},
		}
	}

	t.Run("virtual-hosted bucket expanding to loopback is rejected", func(t *testing.T) {
		err := newConfig("127-0-0-1", false).Validate()
		require.Error(t, err)
		assert.True(t, ierr.IsValidation(err))
		assert.Contains(t, errors.FlattenHints(err), "publicly routable host")
	})

	t.Run("path-style keeps the validated endpoint host", func(t *testing.T) {
		require.NoError(t, newConfig("127-0-0-1", true).Validate())
	})

	t.Run("virtual-hosted bucket on a public host is accepted", func(t *testing.T) {
		require.NoError(t, newConfig("exports", false).Validate())
	})

	t.Run("dotted bucket uses path style and keeps the endpoint host", func(t *testing.T) {
		require.NoError(t, newConfig("127-0-0-1.exports", false).Validate())
	})

	t.Run("IP-literal endpoint uses path style", func(t *testing.T) {
		cfg := newConfig("127-0-0-1", false)
		cfg.EndpointURL = "https://93.184.216.34:9000"
		require.NoError(t, cfg.Validate())
	})

	t.Run("flexprice-managed path also checks the bucket host", func(t *testing.T) {
		err := newConfig("127-0-0-1", false).ValidateForFlexpriceManaged()
		require.Error(t, err)
		assert.True(t, ierr.IsValidation(err))
	})
}

func TestValidateDestinations(t *testing.T) {
	tests := []struct {
		name       string
		dests      []ExportDestination
		wantErrMsg string
	}{
		{
			name: "ok_two_buckets",
			dests: []ExportDestination{
				{ConnectionID: "conn_1", ExportStorage: ExportStorage{Bucket: "bucket-a", Region: "us-west-2"}},
				{ConnectionID: "conn_2", ExportStorage: ExportStorage{Bucket: "bucket-b", Region: "us-east-1"}},
			},
		},
		{
			name: "missing_bucket",
			dests: []ExportDestination{
				{ConnectionID: "conn_1", ExportStorage: ExportStorage{Region: "us-west-2"}},
			},
			wantErrMsg: "bucket is required",
		},
		{
			name: "duplicate_across_connections",
			dests: []ExportDestination{
				{ConnectionID: "conn_1", ExportStorage: ExportStorage{Bucket: "shared", Region: "us-west-2", KeyPrefix: "exports/"}},
				{ConnectionID: "conn_2", ExportStorage: ExportStorage{Bucket: "shared", Region: "us-west-2", KeyPrefix: "exports/"}},
			},
			wantErrMsg: "duplicate",
		},
		{
			name: "duplicate_after_slash_trim",
			dests: []ExportDestination{
				{ConnectionID: "conn_1", ExportStorage: ExportStorage{Bucket: "shared", Region: "us-west-2", KeyPrefix: "exports"}},
				{ConnectionID: "conn_2", ExportStorage: ExportStorage{Bucket: "shared", Region: "us-west-2", KeyPrefix: "/exports/"}},
			},
			wantErrMsg: "duplicate",
		},
		{
			name: "duplicate_after_endpoint_trim",
			dests: []ExportDestination{
				{ConnectionID: "conn_1", ExportStorage: ExportStorage{Bucket: "shared", Region: "us-west-2", KeyPrefix: "exports/", EndpointURL: "https://93.184.216.34:9000"}},
				{ConnectionID: "conn_2", ExportStorage: ExportStorage{Bucket: "shared", Region: "us-west-2", KeyPrefix: "exports/", EndpointURL: " https://93.184.216.34:9000 "}},
			},
			wantErrMsg: "duplicate",
		},
		{
			name: "same_conn_diff_prefix",
			dests: []ExportDestination{
				{ConnectionID: "conn_1", ExportStorage: ExportStorage{Bucket: "shared", Region: "us-west-2", KeyPrefix: "a/"}},
				{ConnectionID: "conn_1", ExportStorage: ExportStorage{Bucket: "shared", Region: "us-west-2", KeyPrefix: "b/"}},
			},
		},
		{
			name:       "eleven",
			dests:      makeDestinations(MaxExportDestinations + 1),
			wantErrMsg: "at most 10 destinations",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateDestinations(tt.dests)
			if tt.wantErrMsg == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.True(t, ierr.IsValidation(err))
			assert.Contains(t, err.Error(), tt.wantErrMsg)
		})
	}
}

func makeDestinations(n int) []ExportDestination {
	dests := make([]ExportDestination, 0, n)
	for i := 0; i < n; i++ {
		dests = append(dests, ExportDestination{
			ConnectionID:  "conn_" + strconv.Itoa(i),
			ExportStorage: ExportStorage{Bucket: "bucket-" + strconv.Itoa(i), Region: "us-west-2"},
		})
	}
	return dests
}

func TestDestinationJobConfigRoundTrip(t *testing.T) {
	cfg := &S3JobConfig{
		ExportStorage: ExportStorage{Bucket: "b", Region: "r", KeyPrefix: "p"},
		Compression:   S3CompressionTypeGzip,
	}

	dest := DestinationFromJobConfig("conn_1", cfg, SecretProviderS3)
	got := dest.JobConfig(cfg)

	want := *cfg
	want.Provider = SecretProviderS3
	assert.Equal(t, &want, got)
}

func TestExportStorage_WireShape(t *testing.T) {
	const storageJSON = `"bucket":"b","region":"r","key_prefix":"p/","encryption":"AES256","endpoint_url":"https://s3.example.com","use_path_style":true,"provider":"s3"`
	tests := []struct {
		name string
		raw  string
		into any
		want any
	}{
		{
			name: "stored job config",
			raw:  `{` + storageJSON + `,"compression":"gzip","export_metadata_fields":[{"entity_type":"customer","field_key":"k","column_name":"c"}]}`,
			into: &S3JobConfig{},
			want: &S3JobConfig{
				ExportStorage: ExportStorage{
					Bucket: "b", Region: "r", KeyPrefix: "p/", Encryption: S3EncryptionTypeAES256,
					EndpointURL: "https://s3.example.com", UsePathStyle: true, Provider: SecretProviderS3,
				},
				Compression:          S3CompressionTypeGzip,
				ExportMetadataFields: ExportMetadataFields{{EntityType: ExportMetadataEntityTypeCustomer, FieldKey: "k", ColumnName: "c"}},
			},
		},
		{
			name: "legacy job config",
			raw:  `{"bucket":"b","region":"r"}`,
			into: &S3JobConfig{},
			want: &S3JobConfig{ExportStorage: ExportStorage{Bucket: "b", Region: "r"}},
		},
		{
			name: "destination",
			raw:  `{"connection_id":"c1",` + storageJSON + `}`,
			into: &ExportDestination{},
			want: &ExportDestination{
				ConnectionID: "c1",
				ExportStorage: ExportStorage{
					Bucket: "b", Region: "r", KeyPrefix: "p/", Encryption: S3EncryptionTypeAES256,
					EndpointURL: "https://s3.example.com", UsePathStyle: true, Provider: SecretProviderS3,
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, json.Unmarshal([]byte(tt.raw), tt.into))
			assert.Equal(t, tt.want, tt.into)

			encoded, err := json.Marshal(tt.into)
			require.NoError(t, err)
			assert.JSONEq(t, tt.raw, string(encoded))
		})
	}
}
