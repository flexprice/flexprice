package scheduledtask

import (
	"testing"

	"github.com/flexprice/flexprice/internal/types"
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
