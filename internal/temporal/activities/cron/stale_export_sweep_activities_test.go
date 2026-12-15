package cron

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/scheduledtask"
	"github.com/flexprice/flexprice/internal/domain/task"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

func seedTask(t *testing.T, store *testutil.InMemoryTaskStore, id string, tt types.TaskType, status types.TaskStatus, age time.Duration) {
	t.Helper()
	row := &task.Task{ID: id, TaskType: tt, TaskStatus: status, EnvironmentID: "e1"}
	row.TenantID = "t1"
	row.Status = types.StatusPublished
	row.CreatedAt = clock.Now().Add(-age)
	require.NoError(t, store.Create(context.Background(), row))
}

func TestSweepStaleExportRuns(t *testing.T) {
	store := testutil.NewInMemoryTaskStore()
	seedTask(t, store, "old_processing", types.TaskTypeExport, types.TaskStatusProcessing, 3*time.Hour)
	seedTask(t, store, "old_pending", types.TaskTypeExport, types.TaskStatusPending, 3*time.Hour)
	seedTask(t, store, "old_completed", types.TaskTypeExport, types.TaskStatusCompleted, 3*time.Hour)
	seedTask(t, store, "old_import", types.TaskTypeImport, types.TaskStatusProcessing, 3*time.Hour)
	seedTask(t, store, "recent_processing", types.TaskTypeExport, types.TaskStatusProcessing, time.Hour)

	other := &task.Task{ID: "other_tenant", TaskType: types.TaskTypeExport, TaskStatus: types.TaskStatusPending, EnvironmentID: "e2"}
	other.TenantID = "t2"
	other.Status = types.StatusPublished
	other.CreatedAt = clock.Now().Add(-3 * time.Hour)
	require.NoError(t, store.Create(context.Background(), other))

	s3 := &task.Task{ID: "old_s3", TaskType: types.TaskTypeExport, TaskStatus: types.TaskStatusProcessing, EnvironmentID: "e1", ScheduledTaskID: "st_s3"}
	s3.TenantID = "t1"
	s3.Status = types.StatusPublished
	s3.CreatedAt = clock.Now().Add(-3 * time.Hour)
	require.NoError(t, store.Create(context.Background(), s3))

	exports := fakeScheduledTasks{rows: map[string]*scheduledtask.ScheduledTask{"st_s3": {ID: "st_s3", ConnectionID: "conn_1", JobConfig: &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "b", KeyPrefix: "p/"}}}}}
	a := NewStaleExportSweepActivities(store, exports, logger.NewNoopLogger())
	a.batchSize = 1
	n, err := a.SweepStaleExportRunsActivity(context.Background())
	require.NoError(t, err)
	require.Equal(t, 4, n)

	want := map[string]types.TaskStatus{
		"other_tenant":      types.TaskStatusFailed,
		"old_processing":    types.TaskStatusFailed,
		"old_pending":       types.TaskStatusFailed,
		"old_completed":     types.TaskStatusCompleted,
		"old_import":        types.TaskStatusProcessing,
		"recent_processing": types.TaskStatusProcessing,
	}
	for id, status := range want {
		got, err := store.Get(context.Background(), id)
		require.NoError(t, err)
		require.Equal(t, status, got.TaskStatus, id)
	}
	failed, err := store.Get(context.Background(), "old_pending")
	require.NoError(t, err)
	require.Equal(t, "The run stopped before finishing. Run it again.", *failed.ErrorSummary)
	require.NotNil(t, failed.FailedAt)
	require.Equal(t, types.DefaultUserID, failed.UpdatedBy)
	ds := failed.Metadata[task.MetadataKeyDeliveries].([]types.ExportDelivery)
	require.Len(t, ds, 1)
	require.Equal(t, types.ExportDeliveryTypeFlexprice, ds[0].Type)
	require.Equal(t, types.ExportDeliveryStatusFailed, ds[0].Status)
	require.Equal(t, "The run stopped before finishing. Run it again.", ds[0].Detail)

	viaS3, err := store.Get(context.Background(), "old_s3")
	require.NoError(t, err)
	ds = viaS3.Metadata[task.MetadataKeyDeliveries].([]types.ExportDelivery)
	require.Equal(t, types.ExportDeliveryTypeS3, ds[0].Type)
	require.Equal(t, "b/p/", ds[0].Target)
	require.Equal(t, types.ExportDeliveryStatusFailed, ds[0].Status)

	done, err := store.Get(context.Background(), "old_completed")
	require.NoError(t, err)
	require.NotContains(t, done.Metadata, task.MetadataKeyDeliveries)
}

type flakyFailStore struct {
	*testutil.InMemoryTaskStore
	badID string
}

func (s flakyFailStore) FailStaleExportTask(ctx context.Context, id string, olderThan time.Time, reason string) (bool, error) {
	if id == s.badID {
		return false, errors.New("boom")
	}
	return s.InMemoryTaskStore.FailStaleExportTask(ctx, id, olderThan, reason)
}

func TestSweepStaleExportRuns_ReturnsErrorAfterAttemptingAllRows(t *testing.T) {
	store := testutil.NewInMemoryTaskStore()
	seedTask(t, store, "a_bad", types.TaskTypeExport, types.TaskStatusProcessing, 4*time.Hour)
	seedTask(t, store, "b_ok", types.TaskTypeExport, types.TaskStatusProcessing, 3*time.Hour)

	a := NewStaleExportSweepActivities(flakyFailStore{store, "a_bad"}, fakeScheduledTasks{}, logger.NewNoopLogger())
	n, err := a.SweepStaleExportRunsActivity(context.Background())
	require.Error(t, err)
	require.Equal(t, 1, n)

	good, err := store.Get(context.Background(), "b_ok")
	require.NoError(t, err)
	require.Equal(t, types.TaskStatusFailed, good.TaskStatus)
}

type fakeScheduledTasks struct {
	scheduledtask.Repository
	rows map[string]*scheduledtask.ScheduledTask
	err  error
}

func (f fakeScheduledTasks) Get(_ context.Context, id string) (*scheduledtask.ScheduledTask, error) {
	if f.err != nil {
		return nil, f.err
	}
	if st, ok := f.rows[id]; ok {
		return st, nil
	}
	return nil, ierr.NewError("not found").Mark(ierr.ErrNotFound)
}

func TestSweepStaleExportRuns_DeliveryErrorKeepsRowRetryable(t *testing.T) {
	store := testutil.NewInMemoryTaskStore()
	row := &task.Task{ID: "stuck", TaskType: types.TaskTypeExport, TaskStatus: types.TaskStatusProcessing, EnvironmentID: "e1", ScheduledTaskID: "st_s3"}
	row.TenantID = "t1"
	row.Status = types.StatusPublished
	row.CreatedAt = clock.Now().Add(-3 * time.Hour)
	require.NoError(t, store.Create(context.Background(), row))
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "t1"), "e1")

	a := NewStaleExportSweepActivities(store, fakeScheduledTasks{err: errors.New("db down")}, logger.NewNoopLogger())
	n, err := a.SweepStaleExportRunsActivity(context.Background())
	require.Error(t, err)
	require.Equal(t, 0, n)
	got, err := store.Get(ctx, "stuck")
	require.NoError(t, err)
	require.Equal(t, types.TaskStatusProcessing, got.TaskStatus)
	require.NotContains(t, got.Metadata, task.MetadataKeyDeliveries)

	a.scheduledTaskRepo = fakeScheduledTasks{rows: map[string]*scheduledtask.ScheduledTask{"st_s3": {ID: "st_s3", ConnectionID: "conn_1", JobConfig: &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "b", KeyPrefix: "p/"}}}}}
	n, err = a.SweepStaleExportRunsActivity(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, n)
	got, err = store.Get(ctx, "stuck")
	require.NoError(t, err)
	require.Equal(t, types.TaskStatusFailed, got.TaskStatus)
	ds := got.Metadata[task.MetadataKeyDeliveries].([]types.ExportDelivery)
	require.Equal(t, types.ExportDeliveryTypeS3, ds[0].Type)
	require.Equal(t, types.ExportDeliveryStatusFailed, ds[0].Status)
}

func TestSweepStaleExportRuns_DeletedExportStillFails(t *testing.T) {
	store := testutil.NewInMemoryTaskStore()
	row := &task.Task{ID: "orphan", TaskType: types.TaskTypeExport, TaskStatus: types.TaskStatusPending, EnvironmentID: "e1", ScheduledTaskID: "st_gone"}
	row.TenantID = "t1"
	row.Status = types.StatusPublished
	row.CreatedAt = clock.Now().Add(-3 * time.Hour)
	require.NoError(t, store.Create(context.Background(), row))

	a := NewStaleExportSweepActivities(store, fakeScheduledTasks{}, logger.NewNoopLogger())
	n, err := a.SweepStaleExportRunsActivity(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, n)
	got, err := store.Get(types.SetEnvironmentID(types.SetTenantID(context.Background(), "t1"), "e1"), "orphan")
	require.NoError(t, err)
	require.Equal(t, types.TaskStatusFailed, got.TaskStatus)
	require.Len(t, got.Metadata[task.MetadataKeyDeliveries], 1)
}

func TestSweepStaleExportRuns_KeepsExistingDeliveries(t *testing.T) {
	store := testutil.NewInMemoryTaskStore()
	row := &task.Task{ID: "stuck", TaskType: types.TaskTypeExport, TaskStatus: types.TaskStatusProcessing, EnvironmentID: "e1",
		Metadata: map[string]interface{}{"view_updated_at": "x"}}
	row.TenantID = "t1"
	row.Status = types.StatusPublished
	row.CreatedAt = clock.Now().Add(-3 * time.Hour)
	require.NoError(t, store.Create(context.Background(), row))
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "t1"), "e1")
	existing := []types.ExportDelivery{
		{Type: types.ExportDeliveryTypeS3, Status: types.ExportDeliveryStatusDelivered},
		{Type: types.ExportDeliveryTypeEmail, Status: types.ExportDeliveryStatusDelivered},
	}
	require.NoError(t, store.SetTaskMetadataKey(ctx, "stuck", task.MetadataKeyDeliveries, existing))

	a := NewStaleExportSweepActivities(store, fakeScheduledTasks{}, logger.NewNoopLogger())
	n, err := a.SweepStaleExportRunsActivity(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, n)

	got, err := store.Get(ctx, "stuck")
	require.NoError(t, err)
	require.Equal(t, types.TaskStatusFailed, got.TaskStatus)
	require.Equal(t, existing, got.Metadata[task.MetadataKeyDeliveries])
	require.Equal(t, "x", got.Metadata["view_updated_at"])
}

type faultyStore struct {
	*testutil.InMemoryTaskStore
	listErr   error
	getErr    error
	failNoop  bool
	failCalls int
}

func (s *faultyStore) ListStaleExportTasks(ctx context.Context, olderThan time.Time, limit int) ([]task.StaleRef, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.InMemoryTaskStore.ListStaleExportTasks(ctx, olderThan, limit)
}

func (s *faultyStore) Get(ctx context.Context, id string) (*task.Task, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	return s.InMemoryTaskStore.Get(ctx, id)
}

func (s *faultyStore) FailStaleExportTask(ctx context.Context, id string, olderThan time.Time, reason string) (bool, error) {
	s.failCalls++
	if s.failNoop {
		return false, nil
	}
	return s.InMemoryTaskStore.FailStaleExportTask(ctx, id, olderThan, reason)
}

func TestSweepStaleExportRuns_RepoFaults(t *testing.T) {
	tests := []struct {
		name         string
		store        func(base *testutil.InMemoryTaskStore) *faultyStore
		wantErr      bool
		wantFailed   int
		wantFailCall int
	}{
		{"list error aborts", func(b *testutil.InMemoryTaskStore) *faultyStore {
			return &faultyStore{InMemoryTaskStore: b, listErr: errors.New("list down")}
		}, true, 0, 0},
		{"get error skips row", func(b *testutil.InMemoryTaskStore) *faultyStore {
			return &faultyStore{InMemoryTaskStore: b, getErr: errors.New("get down")}
		}, true, 0, 0},
		{"no progress on full page stops", func(b *testutil.InMemoryTaskStore) *faultyStore {
			return &faultyStore{InMemoryTaskStore: b, failNoop: true}
		}, false, 0, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := testutil.NewInMemoryTaskStore()
			seedTask(t, base, "stuck", types.TaskTypeExport, types.TaskStatusProcessing, 3*time.Hour)
			store := tt.store(base)

			a := NewStaleExportSweepActivities(store, fakeScheduledTasks{}, logger.NewNoopLogger())
			a.batchSize = 1
			n, err := a.SweepStaleExportRunsActivity(context.Background())

			require.Equal(t, tt.wantErr, err != nil)
			require.Equal(t, tt.wantFailed, n)
			require.Equal(t, tt.wantFailCall, store.failCalls)
		})
	}
}
