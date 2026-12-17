package scheduledtask

import (
	"strconv"
	"testing"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsManagedCopy(t *testing.T) {
	tests := []struct {
		name string
		task *ScheduledTask
		want bool
	}{
		{"nil", nil, false},
		{"no connection", &ScheduledTask{}, true},
		{"with connection", &ScheduledTask{ConnectionID: "conn_1"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.task.IsManagedCopy(); got != tt.want {
				t.Fatalf("IsManagedCopy() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSetDestinations(t *testing.T) {
	file := &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "old"}, Compression: types.S3CompressionTypeGzip}
	tests := []struct {
		name       string
		dests      []types.ExportDestination
		wantConn   string
		wantBucket string
	}{
		{
			name: "two_dests",
			dests: []types.ExportDestination{
				{ConnectionID: "c1", ExportStorage: types.ExportStorage{Bucket: "b1", Region: "r1"}},
				{ConnectionID: "c2", ExportStorage: types.ExportStorage{Bucket: "b2"}},
			},
			wantConn:   "c1",
			wantBucket: "b1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			task := &ScheduledTask{JobConfig: file}
			task.SetDestinations(tt.dests, nil)
			require.Equal(t, tt.dests, task.Destinations)
			require.Equal(t, tt.wantConn, task.ConnectionID)
			require.Equal(t, tt.wantBucket, task.JobConfig.Bucket)
			require.Equal(t, types.S3CompressionTypeGzip, task.JobConfig.Compression)
		})
	}
}

func TestSetDestinations_EmptyGoesFlexprice(t *testing.T) {
	flexprice := &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "managed"}}
	task := &ScheduledTask{ConnectionID: "c1", JobConfig: &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "b1"}}}

	task.SetDestinations([]types.ExportDestination{}, flexprice)

	require.Equal(t, "", task.ConnectionID)
	require.Equal(t, flexprice, task.JobConfig)
	require.NotNil(t, task.Destinations)
	require.Len(t, task.Destinations, 0)
	require.True(t, task.IsManagedCopy())
}

func TestResolvedDestinations(t *testing.T) {
	list := []types.ExportDestination{{ConnectionID: "c1", ExportStorage: types.ExportStorage{Bucket: "b1"}}}
	tests := []struct {
		name string
		task *ScheduledTask
		want []types.ExportDestination
	}{
		{
			name: "nil_with_connection",
			task: &ScheduledTask{
				ConnectionID: "c9",
				JobConfig:    &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "legacy", Region: "r"}},
			},
			want: []types.ExportDestination{{ConnectionID: "c9", ExportStorage: types.ExportStorage{Bucket: "legacy", Region: "r"}}},
		},
		{name: "nil_no_connection", task: &ScheduledTask{}, want: nil},
		{name: "list", task: &ScheduledTask{Destinations: list}, want: list},
		{name: "empty", task: &ScheduledTask{Destinations: []types.ExportDestination{}}, want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.task.ResolvedDestinations()
			require.Len(t, got, len(tt.want))
			if len(tt.want) > 0 {
				require.Equal(t, tt.want, got)
			}
		})
	}
}

func TestOrphan(t *testing.T) {
	task := &ScheduledTask{ConnectionID: "c1", Enabled: true}
	task.SetDestinations([]types.ExportDestination{{ConnectionID: "c1", ExportStorage: types.ExportStorage{Bucket: "b"}}}, nil)
	require.False(t, task.IsOrphaned())

	task.Orphan()

	require.True(t, task.IsOrphaned())
	require.False(t, task.Enabled)
	require.False(t, task.IsManagedCopy())
	require.Equal(t, "c1", task.ConnectionID)
}

func TestValidateDestinations(t *testing.T) {
	tests := []struct {
		name       string
		dests      []types.ExportDestination
		wantErrMsg string
	}{
		{
			name: "ok_two_buckets",
			dests: []types.ExportDestination{
				{ConnectionID: "conn_1", ExportStorage: types.ExportStorage{Bucket: "bucket-a", Region: "us-west-2"}},
				{ConnectionID: "conn_2", ExportStorage: types.ExportStorage{Bucket: "bucket-b", Region: "us-east-1"}},
			},
		},
		{
			name: "missing_bucket",
			dests: []types.ExportDestination{
				{ConnectionID: "conn_1", ExportStorage: types.ExportStorage{Region: "us-west-2"}},
			},
			wantErrMsg: "bucket is required",
		},
		{
			name: "duplicate_across_connections",
			dests: []types.ExportDestination{
				{ConnectionID: "conn_1", ExportStorage: types.ExportStorage{Bucket: "shared", Region: "us-west-2", KeyPrefix: "exports/"}},
				{ConnectionID: "conn_2", ExportStorage: types.ExportStorage{Bucket: "shared", Region: "us-west-2", KeyPrefix: "exports/"}},
			},
			wantErrMsg: "duplicate",
		},
		{
			name: "duplicate_after_slash_trim",
			dests: []types.ExportDestination{
				{ConnectionID: "conn_1", ExportStorage: types.ExportStorage{Bucket: "shared", Region: "us-west-2", KeyPrefix: "exports"}},
				{ConnectionID: "conn_2", ExportStorage: types.ExportStorage{Bucket: "shared", Region: "us-west-2", KeyPrefix: "/exports/"}},
			},
			wantErrMsg: "duplicate",
		},
		{
			name: "duplicate_after_endpoint_trim",
			dests: []types.ExportDestination{
				{ConnectionID: "conn_1", ExportStorage: types.ExportStorage{Bucket: "shared", Region: "us-west-2", KeyPrefix: "exports/", EndpointURL: "https://93.184.216.34:9000"}},
				{ConnectionID: "conn_2", ExportStorage: types.ExportStorage{Bucket: "shared", Region: "us-west-2", KeyPrefix: "exports/", EndpointURL: " https://93.184.216.34:9000 "}},
			},
			wantErrMsg: "duplicate",
		},
		{
			name: "same_conn_diff_prefix",
			dests: []types.ExportDestination{
				{ConnectionID: "conn_1", ExportStorage: types.ExportStorage{Bucket: "shared", Region: "us-west-2", KeyPrefix: "a/"}},
				{ConnectionID: "conn_1", ExportStorage: types.ExportStorage{Bucket: "shared", Region: "us-west-2", KeyPrefix: "b/"}},
			},
		},
		{
			name:       "eleven",
			dests:      makeDestinations(types.MaxExportDestinations + 1),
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

func makeDestinations(n int) []types.ExportDestination {
	dests := make([]types.ExportDestination, 0, n)
	for i := 0; i < n; i++ {
		dests = append(dests, types.ExportDestination{
			ConnectionID:  "conn_" + strconv.Itoa(i),
			ExportStorage: types.ExportStorage{Bucket: "bucket-" + strconv.Itoa(i), Region: "us-west-2"},
		})
	}
	return dests
}

func TestDestinationJobConfigRoundTrip(t *testing.T) {
	cfg := &types.S3JobConfig{
		ExportStorage: types.ExportStorage{Bucket: "b", Region: "r", KeyPrefix: "p"},
		Compression:   types.S3CompressionTypeGzip,
	}

	dest := DestinationFromJobConfig("conn_1", cfg, types.SecretProviderS3)
	got := dest.JobConfig(cfg)

	want := *cfg
	want.Provider = types.SecretProviderS3
	assert.Equal(t, &want, got)
}
