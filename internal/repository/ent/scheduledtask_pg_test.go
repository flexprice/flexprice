//go:build pgintegration

package ent

import (
	"context"
	"testing"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/scheduledtask"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

// Needs the pgintegration build tag.
func TestScheduledTaskRepository_NewColumns(t *testing.T) {
	cfg, err := config.NewConfig()
	require.NoError(t, err)
	log, err := logger.NewLogger(cfg)
	require.NoError(t, err)
	clients, err := postgres.NewEntClients(cfg, log)
	require.NoError(t, err)
	repo := NewScheduledTaskRepository(postgres.NewClient(clients, log, nil), log)

	runID := types.GenerateUUID()
	ctxFor := func(env string) context.Context {
		return types.SetUserID(types.SetEnvironmentID(types.SetTenantID(context.Background(), types.DefaultTenantID), env), "user_test")
	}
	ctx := ctxFor("env_" + runID)
	otherCtx := ctxFor("env_other_" + runID)

	schedule := &types.ExportSchedule{Hour: 9, Minute: 0, Timezone: "Asia/Kolkata"}
	newRow := &scheduledtask.ScheduledTask{
		ID:                 "st_" + runID + "_new",
		ConnectionID:       "",
		EntityType:         types.ScheduledTaskEntityTypeEvents,
		Interval:           types.ScheduledTaskIntervalDaily,
		Enabled:            true,
		Name:               "Daily usage",
		Schedule:           schedule,
		TemporalScheduleID: "sched_" + runID,
		Status:             types.StatusPublished,
		CreatedBy:          "user_test",
		UpdatedBy:          "user_test",
	}
	require.NoError(t, repo.Create(ctx, newRow))

	oldRow := &scheduledtask.ScheduledTask{
		ID:           "st_" + runID + "_old",
		ConnectionID: "conn_" + runID,
		EntityType:   types.ScheduledTaskEntityTypeEvents,
		Interval:     types.ScheduledTaskIntervalDaily,
		Enabled:      true,
		Status:       types.StatusPublished,
		CreatedBy:    "user_test",
		UpdatedBy:    "user_test",
	}
	require.NoError(t, repo.Create(ctx, oldRow))

	otherEnvRow := &scheduledtask.ScheduledTask{
		ID:         "st_" + runID + "_other",
		EntityType: types.ScheduledTaskEntityTypeEvents,
		Interval:   types.ScheduledTaskIntervalDaily,
		Enabled:    true,
		Status:     types.StatusPublished,
	}
	require.NoError(t, repo.Create(otherCtx, otherEnvRow))

	got, err := repo.Get(ctx, newRow.ID)
	require.NoError(t, err)
	require.Equal(t, "", got.ConnectionID)
	require.True(t, got.IsManagedCopy())
	require.Equal(t, "Daily usage", got.Name)
	require.Equal(t, schedule, got.Schedule)

	gotOld, err := repo.Get(ctx, oldRow.ID)
	require.NoError(t, err)
	require.Equal(t, "", gotOld.Name)
	require.False(t, gotOld.IsManagedCopy())
	require.Nil(t, gotOld.Schedule)
	require.Nil(t, gotOld.SourceConfig)

	srcCfg := &types.ExportSourceConfig{ReportKey: "invoice_total", ReportParams: &types.ReportParams{Shape: "timeseries", Dimensions: []string{"customer"}}}
	reportRow := &scheduledtask.ScheduledTask{
		ID:           "st_" + runID + "_report",
		EntityType:   types.ScheduledTaskEntityTypeReport,
		Interval:     types.ScheduledTaskIntervalManual,
		Enabled:      true,
		SourceConfig: srcCfg,
		Status:       types.StatusPublished,
	}
	require.NoError(t, repo.Create(ctx, reportRow))
	gotReport, err := repo.Get(ctx, reportRow.ID)
	require.NoError(t, err)
	require.Equal(t, srcCfg, gotReport.SourceConfig)

	for _, status := range []types.Status{types.StatusDeleted, types.StatusArchived} {
		hidden := &scheduledtask.ScheduledTask{
			ID:         "st_" + runID + "_" + string(status),
			EntityType: types.ScheduledTaskEntityTypeReport,
			Interval:   types.ScheduledTaskIntervalManual,
			Status:     status,
		}
		require.NoError(t, repo.Create(ctx, hidden))
		_, err = repo.Get(ctx, hidden.ID)
		require.NoError(t, err)
	}

	rows, err := repo.List(ctx, &scheduledtask.ListFilters{})
	require.NoError(t, err)
	ids := lo.Map(rows, func(r *scheduledtask.ScheduledTask, _ int) string { return r.ID })
	require.ElementsMatch(t, []string{newRow.ID, oldRow.ID, reportRow.ID}, ids)

	got.Name = "Renamed"
	got.Enabled = false
	got.Schedule = nil
	got.TemporalScheduleID = ""
	got.UpdatedBy = "user_other"
	require.NoError(t, repo.UpdateSettings(ctx, got))

	updated, err := repo.Get(ctx, newRow.ID)
	require.NoError(t, err)
	require.Equal(t, "Renamed", updated.Name)
	require.False(t, updated.Enabled)
	require.Nil(t, updated.Schedule)
	require.Equal(t, "sched_"+runID, updated.TemporalScheduleID)
	require.Equal(t, "user_other", updated.UpdatedBy)
	require.True(t, updated.UpdatedAt.Equal(got.UpdatedAt))
	require.True(t, updated.IsManagedCopy())

	stale := *gotOld
	require.NoError(t, repo.UpdateSettings(ctx, gotOld))
	stale.Name = "stale"
	err = repo.UpdateSettings(ctx, &stale)
	require.True(t, ierr.IsVersionConflict(err))

	otherEnvRow.Name = "hijack"
	err = repo.UpdateSettings(ctx, otherEnvRow)
	require.True(t, ierr.IsNotFound(err))
	untouched, err := repo.Get(otherCtx, otherEnvRow.ID)
	require.NoError(t, err)
	require.Equal(t, "", untouched.Name)
}

func newScheduledTaskPGRepo(t *testing.T) *ScheduledTaskRepository {
	cfg, err := config.NewConfig()
	require.NoError(t, err)
	log, err := logger.NewLogger(cfg)
	require.NoError(t, err)
	clients, err := postgres.NewEntClients(cfg, log)
	require.NoError(t, err)
	return NewScheduledTaskRepository(postgres.NewClient(clients, log, nil), log)
}

func TestScheduledTaskByConnection_MatchesAnyDestination(t *testing.T) {
	repo := newScheduledTaskPGRepo(t)
	runID := types.GenerateUUID()
	ctx := types.SetUserID(types.SetEnvironmentID(types.SetTenantID(context.Background(), types.DefaultTenantID), "env_"+runID), "user_test")
	c1, c2, c3 := "c1_"+runID, "c2_"+runID, "c3_"+runID

	newTask := func(suffix string) *scheduledtask.ScheduledTask {
		return &scheduledtask.ScheduledTask{
			ID:         "st_" + runID + "_" + suffix,
			EntityType: types.ScheduledTaskEntityTypeEvents,
			Interval:   types.ScheduledTaskIntervalDaily,
			Enabled:    true,
			Status:     types.StatusPublished,
			CreatedBy:  "user_test",
			UpdatedBy:  "user_test",
		}
	}
	taskA := newTask("a")
	taskA.SetDestinations([]types.ExportDestination{
		{ConnectionID: c1, ExportStorage: types.ExportStorage{Bucket: "b1", Region: "us-east-1"}},
		{ConnectionID: c2, ExportStorage: types.ExportStorage{Bucket: "b2", Region: "us-east-1"}},
	}, nil)
	taskB := newTask("b")
	taskB.ConnectionID = c2
	taskC := newTask("c")
	taskC.SetDestinations([]types.ExportDestination{{ConnectionID: c3, ExportStorage: types.ExportStorage{Bucket: "b3", Region: "us-east-1"}}}, nil)
	taskD := newTask("d")
	taskD.ConnectionID = c2
	taskD.Orphan()
	for _, task := range []*scheduledtask.ScheduledTask{taskA, taskB, taskC, taskD} {
		require.NoError(t, repo.Create(ctx, task))
	}
	t.Cleanup(func() {
		for _, task := range []*scheduledtask.ScheduledTask{taskA, taskB, taskC, taskD} {
			_ = repo.Delete(ctx, task.ID)
		}
	})

	byConnection, err := repo.GetByConnection(ctx, c2)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{taskA.ID, taskB.ID, taskD.ID}, lo.Map(byConnection, func(t *scheduledtask.ScheduledTask, _ int) string { return t.ID }))

	listed, err := repo.List(ctx, &scheduledtask.ListFilters{ConnectionID: c2})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{taskA.ID, taskB.ID}, lo.Map(listed, func(t *scheduledtask.ScheduledTask, _ int) string { return t.ID }))
}

func TestUpdate_ClearDestinations(t *testing.T) {
	repo := newScheduledTaskPGRepo(t)
	runID := types.GenerateUUID()
	ctx := types.SetUserID(types.SetEnvironmentID(types.SetTenantID(context.Background(), types.DefaultTenantID), "env_"+runID), "user_test")
	flexprice := &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "managed", Region: "us-east-1"}}

	task := &scheduledtask.ScheduledTask{
		ID:         "st_" + runID,
		EntityType: types.ScheduledTaskEntityTypeEvents,
		Interval:   types.ScheduledTaskIntervalDaily,
		Enabled:    true,
		Status:     types.StatusPublished,
		CreatedBy:  "user_test",
		UpdatedBy:  "user_test",
	}
	task.SetDestinations([]types.ExportDestination{{ConnectionID: "c1_" + runID, ExportStorage: types.ExportStorage{Bucket: "b1", Region: "us-east-1"}}}, nil)
	require.NoError(t, repo.Create(ctx, task))
	t.Cleanup(func() { _ = repo.Delete(ctx, task.ID) })

	stored, err := repo.Get(ctx, task.ID)
	require.NoError(t, err)
	stored.SetDestinations([]types.ExportDestination{}, flexprice)
	require.NoError(t, repo.UpdateSettings(ctx, stored))

	got, err := repo.Get(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, got.Destinations)
	require.Len(t, got.Destinations, 0)
	require.Equal(t, "", got.ConnectionID)
	require.Equal(t, "managed", got.JobConfig.Bucket)
}

func TestScheduledTaskUpdate_KeepsStorageSettings(t *testing.T) {
	repo := newScheduledTaskPGRepo(t)
	runID := types.GenerateUUID()
	ctx := types.SetUserID(types.SetEnvironmentID(types.SetTenantID(context.Background(), types.DefaultTenantID), "env_"+runID), "user_test")

	task := &scheduledtask.ScheduledTask{
		ID:         "st_" + runID,
		EntityType: types.ScheduledTaskEntityTypeEvents,
		Interval:   types.ScheduledTaskIntervalDaily,
		Enabled:    true,
		Status:     types.StatusPublished,
		CreatedBy:  "user_test",
		UpdatedBy:  "user_test",
	}
	task.SetDestinations([]types.ExportDestination{{ConnectionID: "c1_" + runID, ExportStorage: types.ExportStorage{Bucket: "b1", Region: "us-east-1"}}}, nil)
	require.NoError(t, repo.Create(ctx, task))
	t.Cleanup(func() { _ = repo.Delete(ctx, task.ID) })

	stale, err := repo.Get(ctx, task.ID)
	require.NoError(t, err)

	edited := *stale
	edited.SetDestinations([]types.ExportDestination{{ConnectionID: "c2_" + runID, ExportStorage: types.ExportStorage{Bucket: "b2", Region: "us-east-1"}}}, nil)
	require.NoError(t, repo.UpdateSettings(ctx, &edited))

	stale.Enabled = false
	require.NoError(t, repo.Update(ctx, stale))

	got, err := repo.Get(ctx, task.ID)
	require.NoError(t, err)
	require.False(t, got.Enabled)
	require.Equal(t, "c2_"+runID, got.ConnectionID)
	require.Equal(t, edited.Destinations, got.Destinations)
	require.True(t, got.UpdatedAt.Equal(stale.UpdatedAt))

	require.NoError(t, repo.SetTemporalScheduleID(ctx, task.ID, "sch_"+runID))
	scheduled, err := repo.Get(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, "sch_"+runID, scheduled.TemporalScheduleID)
	require.False(t, scheduled.Enabled)
	require.Equal(t, got.Destinations, scheduled.Destinations)
}
