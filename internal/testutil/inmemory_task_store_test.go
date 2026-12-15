package testutil

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/task"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

func newStoreTask(id, tenant, env string, taskType types.TaskType, status types.TaskStatus, createdAt time.Time) *task.Task {
	return &task.Task{
		ID:            id,
		TaskType:      taskType,
		TaskStatus:    status,
		EnvironmentID: env,
		BaseModel: types.BaseModel{
			TenantID:  tenant,
			Status:    types.StatusPublished,
			CreatedAt: createdAt,
		},
	}
}

func TestInMemoryTaskStore_UpdateUnlessCompleted(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name       string
		stored     types.TaskStatus
		missing    bool
		wantUpdate bool
		wantStatus types.TaskStatus
	}{
		{"pending updates", types.TaskStatusPending, false, true, types.TaskStatusFailed},
		{"failed updates", types.TaskStatusFailed, false, true, types.TaskStatusFailed},
		{"completed untouched", types.TaskStatusCompleted, false, false, types.TaskStatusCompleted},
		{"missing row", types.TaskStatusPending, true, false, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store := NewInMemoryTaskStore()
			stored := newStoreTask("task_1", "t1", "e1", types.TaskTypeExport, tc.stored, time.Now())
			if !tc.missing {
				require.NoError(t, store.Create(ctx, stored))
			}

			update := newStoreTask("task_1", "t1", "e1", types.TaskTypeExport, types.TaskStatusFailed, time.Now())
			updated, err := store.UpdateUnlessCompleted(ctx, update)
			require.NoError(t, err)
			require.Equal(t, tc.wantUpdate, updated)

			if tc.missing {
				return
			}
			got, err := store.Get(ctx, "task_1")
			require.NoError(t, err)
			require.Equal(t, tc.wantStatus, got.TaskStatus)
		})
	}
}

func TestInMemoryTaskStore_StaleExportTasks(t *testing.T) {
	cutoff := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	old := cutoff.Add(-2 * time.Hour)
	older := cutoff.Add(-3 * time.Hour)
	fresh := cutoff.Add(time.Hour)

	seed := func(t *testing.T) *InMemoryTaskStore {
		store := NewInMemoryTaskStore()
		archived := newStoreTask("archived", "t1", "e1", types.TaskTypeExport, types.TaskStatusPending, old)
		archived.Status = types.StatusArchived
		rows := []*task.Task{
			newStoreTask("pending_old", "t1", "e1", types.TaskTypeExport, types.TaskStatusPending, old),
			newStoreTask("processing_older", "t2", "e2", types.TaskTypeExport, types.TaskStatusProcessing, older),
			newStoreTask("fresh", "t1", "e1", types.TaskTypeExport, types.TaskStatusProcessing, fresh),
			newStoreTask("completed", "t1", "e1", types.TaskTypeExport, types.TaskStatusCompleted, old),
			newStoreTask("import", "t1", "e1", types.TaskTypeImport, types.TaskStatusPending, old),
			archived,
		}
		for _, row := range rows {
			require.NoError(t, store.Create(context.Background(), row))
		}
		return store
	}

	t.Run("list oldest first and limited", func(t *testing.T) {
		store := seed(t)

		all, err := store.ListStaleExportTasks(context.Background(), cutoff, 10)
		require.NoError(t, err)
		require.Equal(t, []task.StaleRef{
			{ID: "processing_older", TenantID: "t2", EnvironmentID: "e2"},
			{ID: "pending_old", TenantID: "t1", EnvironmentID: "e1"},
		}, all)

		limited, err := store.ListStaleExportTasks(context.Background(), cutoff, 1)
		require.NoError(t, err)
		require.Equal(t, []task.StaleRef{{ID: "processing_older", TenantID: "t2", EnvironmentID: "e2"}}, limited)
	})

	t.Run("fail stale task", func(t *testing.T) {
		tests := []struct {
			name       string
			id         string
			tenant     string
			env        string
			olderThan  time.Time
			wantFailed bool
		}{
			{"matching row", "pending_old", "t1", "e1", cutoff, true},
			{"other tenant", "pending_old", "t2", "e1", cutoff, false},
			{"other environment", "pending_old", "t1", "e2", cutoff, false},
			{"not old enough", "fresh", "t1", "e1", cutoff, false},
			{"already completed", "completed", "t1", "e1", cutoff, false},
			{"wrong task type", "import", "t1", "e1", cutoff, false},
			{"archived row", "archived", "t1", "e1", cutoff, false},
			{"unknown id", "nope", "t1", "e1", cutoff, false},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				store := seed(t)
				ctx := types.SetTenantID(context.Background(), tc.tenant)
				ctx = types.SetEnvironmentID(ctx, tc.env)
				ctx = types.SetUserID(ctx, "user_1")

				failed, err := store.FailStaleExportTask(ctx, tc.id, tc.olderThan, "stuck")
				require.NoError(t, err)
				require.Equal(t, tc.wantFailed, failed)

				if !tc.wantFailed {
					return
				}
				got, err := store.Get(ctx, tc.id)
				require.NoError(t, err)
				require.Equal(t, types.TaskStatusFailed, got.TaskStatus)
				require.NotNil(t, got.ErrorSummary)
				require.Equal(t, "stuck", *got.ErrorSummary)
				require.NotNil(t, got.FailedAt)
				require.Equal(t, "user_1", got.UpdatedBy)
			})
		}
	})
}
