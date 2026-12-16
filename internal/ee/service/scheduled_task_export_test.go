package service

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"go.temporal.io/api/enums/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/scheduledtask"
	"github.com/flexprice/flexprice/internal/domain/task"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/storage"
	"github.com/flexprice/flexprice/internal/storage/storagetypes"
	temporalClient "github.com/flexprice/flexprice/internal/temporal/client"
	"github.com/flexprice/flexprice/internal/temporal/exportschedule"
	"github.com/flexprice/flexprice/internal/temporal/models"
	exportWorkflows "github.com/flexprice/flexprice/internal/temporal/workflows/export"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

type exportRepoFake struct {
	scheduledtask.Repository
	task        *scheduledtask.ScheduledTask
	created     *scheduledtask.ScheduledTask
	settings    *scheduledtask.ScheduledTask
	settingsErr error
	byConn      []*scheduledtask.ScheduledTask
	// Committed by a concurrent writer on conflict.
	winner *scheduledtask.ScheduledTask
	// Committed right after the next settings save.
	afterSave   *scheduledtask.ScheduledTask
	createErr   error
	updateErr   error
	getErr      error
	listErr     error
	updates     []scheduledtask.ScheduledTask
	scheduleIDs []string
	saves       []scheduledtask.ScheduledTask
	deleted     []string
	listed      *scheduledtask.ListFilters
}

func (r *exportRepoFake) Create(_ context.Context, t *scheduledtask.ScheduledTask) error {
	r.created = t
	return r.createErr
}

func (r *exportRepoFake) Update(_ context.Context, t *scheduledtask.ScheduledTask) error {
	r.updates = append(r.updates, *t)
	return r.updateErr
}

func (r *exportRepoFake) SetTemporalScheduleID(_ context.Context, _, scheduleID string) error {
	r.scheduleIDs = append(r.scheduleIDs, scheduleID)
	return r.updateErr
}

func (r *exportRepoFake) Delete(_ context.Context, id string) error {
	r.deleted = append(r.deleted, id)
	return nil
}

func (r *exportRepoFake) List(_ context.Context, f *scheduledtask.ListFilters) ([]*scheduledtask.ScheduledTask, error) {
	r.listed = f
	if r.listErr != nil {
		return nil, r.listErr
	}
	return []*scheduledtask.ScheduledTask{scheduledRow(nil)}, nil
}

func (r *exportRepoFake) Get(context.Context, string) (*scheduledtask.ScheduledTask, error) {
	if r.getErr != nil {
		return nil, r.getErr
	}
	if r.task == nil {
		return nil, nil
	}
	cp := *r.task
	return &cp, nil
}

func (r *exportRepoFake) GetByConnection(context.Context, string) ([]*scheduledtask.ScheduledTask, error) {
	return r.byConn, r.getErr
}

var settingsStamp = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func (r *exportRepoFake) UpdateSettings(_ context.Context, t *scheduledtask.ScheduledTask) error {
	if r.winner != nil {
		r.task = r.winner
		return r.settingsErr
	}
	t.UpdatedAt = settingsStamp
	cp := *t
	r.settings = &cp
	r.saves = append(r.saves, cp)
	if r.afterSave != nil {
		r.task = r.afterSave
	}
	return r.settingsErr
}

type exportTaskRepoFake struct {
	task.Repository
	completed int
	filter    *types.TaskFilter
}

func (r *exportTaskRepoFake) Count(_ context.Context, f *types.TaskFilter) (int, error) {
	r.filter = f
	return r.completed, nil
}

type exportConnRepoFake struct {
	connection.Repository
	conn *connection.Connection
	err  error
	// Looked up by id before conn.
	byID map[string]*connection.Connection
}

func (c exportConnRepoFake) Get(_ context.Context, id string) (*connection.Connection, error) {
	if found, ok := c.byID[id]; ok {
		return found, nil
	}
	return c.conn, c.err
}

type exportStorageFake struct {
	storagetypes.Storage
	provider    storage.Provider
	connErr     error
	writeErr    error
	writtenKeys *[]string
	owners      *[]string
	probes      *[]string
	connID      string
}

func (s exportStorageFake) Provider() storage.Provider { return s.provider }

func (s exportStorageFake) ValidateConnection(context.Context) error { return s.connErr }

func (s exportStorageFake) ValidateWrite(ctx context.Context, key string) error {
	if s.owners != nil {
		*s.owners = append(*s.owners, "probe:"+types.GetBillingEntityID(ctx))
	}
	if s.writtenKeys != nil {
		*s.writtenKeys = append(*s.writtenKeys, key)
	}
	if s.probes != nil {
		*s.probes = append(*s.probes, s.connID+":"+key)
	}
	return s.writeErr
}

type exportResolverFake struct {
	storage.Resolver
	provider    storage.Provider
	platformErr error
	exportErr   error
	exportStore storage.Storage
	owners      *[]string
}

func (r exportResolverFake) ForPlatform(context.Context, storage.Purpose) (storage.Storage, error) {
	if r.platformErr != nil {
		return nil, r.platformErr
	}
	return exportStorageFake{provider: r.provider}, nil
}

func (r exportResolverFake) ForConnectionExport(ctx context.Context, conn *connection.Connection, _ *types.S3JobConfig) (storage.Storage, error) {
	if r.owners != nil {
		*r.owners = append(*r.owners, "store:"+types.GetBillingEntityID(ctx))
	}
	if fake, ok := r.exportStore.(exportStorageFake); ok {
		fake.connID = conn.ID
		return fake, r.exportErr
	}
	return r.exportStore, r.exportErr
}

type exportSchedulerFake struct {
	createErr error
	specErr   error
	pauseErr  error
	resumeErr error
	deleteErr error
	startErr  error
	calls     []string
	runs      []exportschedule.Run
}

func (f *exportSchedulerFake) Create(context.Context, *scheduledtask.ScheduledTask) error {
	f.calls = append(f.calls, "create")
	return f.createErr
}

func (f *exportSchedulerFake) UpdateSpec(context.Context, *scheduledtask.ScheduledTask) (bool, error) {
	f.calls = append(f.calls, "spec")
	return f.specErr == nil, f.specErr
}

func (f *exportSchedulerFake) Pause(context.Context, *scheduledtask.ScheduledTask) error {
	f.calls = append(f.calls, "pause")
	return f.pauseErr
}

func (f *exportSchedulerFake) Resume(context.Context, *scheduledtask.ScheduledTask) error {
	f.calls = append(f.calls, "resume")
	return f.resumeErr
}

func (f *exportSchedulerFake) Delete(context.Context, *scheduledtask.ScheduledTask) error {
	f.calls = append(f.calls, "delete")
	return f.deleteErr
}

func (f *exportSchedulerFake) StartRun(_ context.Context, _ *scheduledtask.ScheduledTask, run exportschedule.Run) (string, error) {
	f.calls = append(f.calls, "start")
	f.runs = append(f.runs, run)
	return run.WorkflowID, f.startErr
}

type exportHandleFake struct {
	models.ScheduleHandle
	spec      client.ScheduleSpec
	policy    *client.SchedulePolicies
	paused    bool
	updates   []client.ScheduleSpec
	pauses    int
	unpauses  int
	updateErr error
	pauseErr  error
	resumeErr error
}

func (h *exportHandleFake) Pause(context.Context, client.SchedulePauseOptions) error {
	if h.pauseErr != nil {
		return h.pauseErr
	}
	h.paused = true
	h.pauses++
	return nil
}

func (h *exportHandleFake) Describe(context.Context) (*client.ScheduleDescription, error) {
	return &client.ScheduleDescription{Schedule: client.Schedule{State: &client.ScheduleState{Paused: h.paused}}}, nil
}

func (h *exportHandleFake) Unpause(context.Context, client.ScheduleUnpauseOptions) error {
	if h.resumeErr != nil {
		return h.resumeErr
	}
	h.paused = false
	h.unpauses++
	return nil
}

func (h *exportHandleFake) Update(_ context.Context, opts client.ScheduleUpdateOptions) error {
	if h.updateErr != nil {
		return h.updateErr
	}
	spec := h.spec
	out, err := opts.DoUpdate(client.ScheduleUpdateInput{
		Description: client.ScheduleDescription{Schedule: client.Schedule{
			Spec:   &spec,
			State:  &client.ScheduleState{Paused: h.paused},
			Policy: h.policy,
		}},
	})
	if err != nil {
		return err
	}
	h.spec = *out.Schedule.Spec
	h.policy = out.Schedule.Policy
	h.updates = append(h.updates, h.spec)
	return nil
}

type exportTemporalFake struct {
	temporalClient.TemporalClient
	created *models.CreateScheduleOptions
	handle  *exportHandleFake
	args    []interface{}
	runErr  error
}

func (c *exportTemporalFake) CreateSchedule(_ context.Context, o models.CreateScheduleOptions) (models.ScheduleHandle, error) {
	c.created = &o
	return nil, nil
}

func (c *exportTemporalFake) GetScheduleHandle(context.Context, string) models.ScheduleHandle {
	return c.handle
}

func (c *exportTemporalFake) StartWorkflow(_ context.Context, _ models.StartWorkflowOptions, _ interface{}, args ...interface{}) (models.WorkflowRun, error) {
	c.args = args
	if c.runErr != nil {
		return nil, c.runErr
	}
	return startedRun{}, nil
}

func exportCtx() context.Context {
	ctx := context.Background()
	ctx = context.WithValue(ctx, types.CtxTenantID, "t1")
	return context.WithValue(ctx, types.CtxEnvironmentID, "e1")
}

func exportCfg() *config.Configuration {
	return &config.Configuration{
		FlexpriceS3Exports:  config.FlexpriceS3ExportsConfig{Bucket: "fp-bucket", Region: "us-west-2"},
		FlexpriceGCSExports: config.FlexpriceGCSExportsConfig{Bucket: "fp-gcs"},
	}
}

func newExportService(repo *exportRepoFake, tc *exportTemporalFake) *scheduledTaskService {
	return &scheduledTaskService{
		repo:            repo,
		taskRepo:        &exportTaskRepoFake{},
		connectionRepo:  exportConnRepoFake{conn: managedS3Conn()},
		scheduler:       exportschedule.NewScheduler(tc, logger.NewNoopLogger()),
		logger:          logger.NewNoopLogger(),
		config:          exportCfg(),
		storageResolver: exportResolverFake{provider: storage.ProviderS3},
	}
}

func managedS3Conn() *connection.Connection {
	return &connection.Connection{
		ID:           "conn_1",
		ProviderType: types.SecretProviderS3,
		SyncConfig: &types.SyncConfig{Storage: &types.StorageExportConfig{
			IsFlexpriceManaged: true,
			KeyPrefix:          "exports/t1/e1/conn",
		}},
	}
}

func kolkata() *types.ExportSchedule {
	return &types.ExportSchedule{Hour: 9, Minute: 30, Timezone: "Asia/Kolkata"}
}

func TestCreate_OldPayloadUnchanged(t *testing.T) {
	repo, tc := &exportRepoFake{}, &exportTemporalFake{}
	s := newExportService(repo, tc)

	_, err := s.CreateScheduledTask(exportCtx(), dto.CreateScheduledTaskRequest{
		ConnectionID: "conn_1",
		EntityType:   types.ScheduledTaskEntityTypeInvoice,
		Interval:     types.ScheduledTaskIntervalDaily,
		Enabled:      true,
		JobConfig:    &types.S3JobConfig{},
	})
	require.NoError(t, err)
	require.False(t, repo.created.IsManagedCopy())
	require.Equal(t, "conn_1", repo.created.ConnectionID)
	require.Equal(t, "fp-bucket", repo.created.JobConfig.Bucket)
	require.Equal(t, []string{"15 0 * * *"}, tc.created.Spec.CronExpressions)
	require.Empty(t, tc.created.Spec.TimeZoneName)
	require.Zero(t, tc.created.CatchupWindow)
	require.Zero(t, tc.created.Overlap)
}

func TestCreate_NoConnectionIsManagedCopy(t *testing.T) {
	repo, tc := &exportRepoFake{}, &exportTemporalFake{}
	s := newExportService(repo, tc)

	_, err := s.CreateScheduledTask(exportCtx(), dto.CreateScheduledTaskRequest{
		EntityType: types.ScheduledTaskEntityTypeInvoice,
		Interval:   types.ScheduledTaskIntervalDaily,
		Enabled:    true,
	})
	require.NoError(t, err)
	task := repo.created
	require.True(t, task.IsManagedCopy())
	require.Empty(t, task.ConnectionID)
	require.Equal(t, types.SecretProviderS3, task.JobConfig.Provider)
	require.Equal(t, "fp-bucket", task.JobConfig.Bucket)
	require.Equal(t, "us-west-2", task.JobConfig.Region)
	require.Equal(t, "exports/t1/e1/"+task.ID, task.JobConfig.KeyPrefix)
	require.Equal(t, types.S3CompressionTypeNone, task.JobConfig.Compression)
}

func TestCreate_NoConnectionGCS(t *testing.T) {
	repo, tc := &exportRepoFake{}, &exportTemporalFake{}
	s := newExportService(repo, tc)
	s.storageResolver = exportResolverFake{provider: storage.ProviderGCS}

	_, err := s.CreateScheduledTask(exportCtx(), dto.CreateScheduledTaskRequest{
		EntityType: types.ScheduledTaskEntityTypeInvoice,
		Interval:   types.ScheduledTaskIntervalDaily,
	})
	require.NoError(t, err)
	require.Equal(t, types.SecretProviderGCS, repo.created.JobConfig.Provider)
	require.Equal(t, "fp-gcs", repo.created.JobConfig.Bucket)
}

func TestCreate_DailyScheduleUsesTimezone(t *testing.T) {
	repo, tc := &exportRepoFake{}, &exportTemporalFake{}
	s := newExportService(repo, tc)

	_, err := s.CreateScheduledTask(exportCtx(), dto.CreateScheduledTaskRequest{
		EntityType: types.ScheduledTaskEntityTypeInvoice,
		Interval:   types.ScheduledTaskIntervalDaily,
		Enabled:    true,
		Schedule:   kolkata(),
	})
	require.NoError(t, err)
	require.Equal(t, []string{"30 9 * * *"}, tc.created.Spec.CronExpressions)
	require.Equal(t, "Asia/Kolkata", tc.created.Spec.TimeZoneName)
	require.Equal(t, enumspb.SCHEDULE_OVERLAP_POLICY_BUFFER_ALL, tc.created.Overlap)
	require.Equal(t, 24*time.Hour, tc.created.CatchupWindow)
	require.Equal(t, kolkata(), repo.created.Schedule)
}

func TestCreate_ManualNoSchedule(t *testing.T) {
	repo, tc := &exportRepoFake{}, &exportTemporalFake{}
	s := newExportService(repo, tc)

	_, err := s.CreateScheduledTask(exportCtx(), dto.CreateScheduledTaskRequest{
		EntityType: types.ScheduledTaskEntityTypeInvoice,
		Interval:   types.ScheduledTaskIntervalManual,
		Enabled:    true,
	})
	require.NoError(t, err)
	require.Nil(t, tc.created)
	require.Empty(t, repo.created.TemporalScheduleID)
}

func scheduledRow(schedule *types.ExportSchedule) *scheduledtask.ScheduledTask {
	return &scheduledtask.ScheduledTask{
		ID:                 "st_1",
		TenantID:           "t1",
		EnvironmentID:      "e1",
		EntityType:         types.ScheduledTaskEntityTypeInvoice,
		Interval:           types.ScheduledTaskIntervalDaily,
		Enabled:            true,
		TemporalScheduleID: "st_1",
		Schedule:           schedule,
		Status:             types.StatusPublished,
	}
}

func TestUpdate_ResumeRetiredIntervalRejected(t *testing.T) {
	row := intervalRow("15MIN")
	row.Enabled = false
	repo := &exportRepoFake{task: row}
	s := newExportService(repo, &exportTemporalFake{handle: &exportHandleFake{}})

	enabled := true
	_, err := s.UpdateScheduledTask(exportCtx(), "st_1", dto.UpdateScheduledTaskRequest{Enabled: &enabled})
	require.True(t, ierr.IsValidation(err), "got %v", err)
	require.Contains(t, err.Error(), "retired")
	require.Empty(t, repo.updates)
}

func disabledRow(interval types.ScheduledTaskInterval, schedule *types.ExportSchedule) *scheduledtask.ScheduledTask {
	row := scheduledRow(schedule)
	row.Interval = interval
	row.Enabled = false
	return row
}

func TestUpdate_EnabledOnlyUnchanged(t *testing.T) {
	handle := &exportHandleFake{}
	tc := &exportTemporalFake{handle: handle}
	repo := &exportRepoFake{task: scheduledRow(nil)}
	s := newExportService(repo, tc)

	enabled := true
	resp, err := s.UpdateScheduledTask(exportCtx(), "st_1", dto.UpdateScheduledTaskRequest{Enabled: &enabled})
	require.NoError(t, err)
	require.True(t, resp.Enabled)
	require.Empty(t, handle.updates)
	require.Nil(t, repo.settings)
}

func TestUpdate_RejectsDeletedAndArchived(t *testing.T) {
	for _, status := range []types.Status{types.StatusDeleted, types.StatusArchived} {
		row := scheduledRow(nil)
		row.Status = status
		repo := &exportRepoFake{task: row}
		s := newExportService(repo, &exportTemporalFake{handle: &exportHandleFake{}})

		enabled := true
		_, err := s.UpdateScheduledTask(exportCtx(), "st_1", dto.UpdateScheduledTaskRequest{Enabled: &enabled})
		require.Error(t, err, status)
		require.True(t, ierr.IsValidation(err))
		require.Nil(t, repo.settings)
	}
}

func TestTriggerForceRun_NoWindowOmitsTimes(t *testing.T) {
	resp := dto.TriggerForceRunResponse{WorkflowID: "w", Mode: "force run"}
	b, err := json.Marshal(resp)
	require.NoError(t, err)
	require.NotContains(t, string(b), "start_time")
	require.NotContains(t, string(b), "end_time")
}

func TestUpdate_ScheduleUpdatesTemporalThenDB(t *testing.T) {
	old := client.ScheduleSpec{CronExpressions: []string{"15 0 * * *"}}
	handle := &exportHandleFake{spec: old, paused: true}
	tc := &exportTemporalFake{handle: handle}
	repo := &exportRepoFake{task: scheduledRow(nil)}
	s := newExportService(repo, tc)

	name := "nightly"
	resp, err := s.UpdateScheduledTask(exportCtx(), "st_1", dto.UpdateScheduledTaskRequest{Name: &name, Schedule: kolkata()})
	require.NoError(t, err)
	require.True(t, resp.UpdatedAt.Equal(settingsStamp))
	require.Len(t, handle.updates, 1)
	require.Equal(t, []string{"30 9 * * *"}, handle.updates[0].CronExpressions)
	require.Equal(t, "Asia/Kolkata", handle.updates[0].TimeZoneName)
	require.True(t, handle.paused)
	require.NotNil(t, handle.policy)
	require.Equal(t, enums.SCHEDULE_OVERLAP_POLICY_BUFFER_ALL, handle.policy.Overlap)
	require.Equal(t, exportschedule.CatchupWindow, handle.policy.CatchupWindow)
	require.NotNil(t, repo.settings)
	require.Equal(t, "nightly", repo.settings.Name)
	require.Equal(t, kolkata(), repo.settings.Schedule)
}

func TestUpdate_TimezoneChangeAfterCompletedRun(t *testing.T) {
	utc := &types.ExportSchedule{Hour: 9, Minute: 30, Timezone: "UTC"}
	tests := []struct {
		name      string
		current   *types.ExportSchedule
		next      *types.ExportSchedule
		completed int
		wantErr   bool
	}{
		{name: "legacy utc row to kolkata after run", current: nil, next: kolkata(), completed: 1, wantErr: true},
		{name: "kolkata to utc after run", current: kolkata(), next: utc, completed: 2, wantErr: true},
		{name: "legacy utc row to kolkata before any run", current: nil, next: kolkata()},
		{name: "legacy utc row keeps utc after run", current: nil, next: utc, completed: 1},
		{name: "same zone new hour after run", current: kolkata(), next: &types.ExportSchedule{Hour: 2, Timezone: "Asia/Kolkata"}, completed: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handle := &exportHandleFake{}
			repo := &exportRepoFake{task: scheduledRow(tt.current)}
			s := newExportService(repo, &exportTemporalFake{handle: handle})
			tasks := &exportTaskRepoFake{completed: tt.completed}
			s.taskRepo = tasks

			_, err := s.UpdateScheduledTask(exportCtx(), "st_1", dto.UpdateScheduledTaskRequest{Schedule: tt.next})
			if !tt.wantErr {
				require.NoError(t, err)
				require.NotNil(t, repo.settings)
				return
			}
			require.Error(t, err)
			require.True(t, ierr.IsValidation(err))
			require.Nil(t, repo.settings)
			require.Empty(t, handle.updates)
			require.Equal(t, "st_1", tasks.filter.ScheduledTaskID)
			require.Equal(t, types.TaskStatusCompleted, *tasks.filter.TaskStatus)
		})
	}
}

func TestUpdate_TemporalScheduleGoneStillSavesDB(t *testing.T) {
	handle := &exportHandleFake{updateErr: serviceerror.NewNotFound("schedule gone")}
	tc := &exportTemporalFake{handle: handle}
	repo := &exportRepoFake{task: scheduledRow(nil)}
	s := newExportService(repo, tc)

	_, err := s.UpdateScheduledTask(exportCtx(), "st_1", dto.UpdateScheduledTaskRequest{Schedule: kolkata()})
	require.NoError(t, err)
	require.NotNil(t, repo.settings)
	require.Equal(t, kolkata(), repo.settings.Schedule)
}

func TestUpdate_RevertsTemporalOnDBError(t *testing.T) {
	old := client.ScheduleSpec{CronExpressions: []string{"15 0 * * *"}}
	handle := &exportHandleFake{spec: old}
	tc := &exportTemporalFake{handle: handle}
	dbErr := errors.New("db down")
	repo := &exportRepoFake{task: scheduledRow(nil), settingsErr: dbErr}
	s := newExportService(repo, tc)

	_, err := s.UpdateScheduledTask(exportCtx(), "st_1", dto.UpdateScheduledTaskRequest{Schedule: kolkata()})
	require.ErrorIs(t, err, dbErr)
	require.Len(t, handle.updates, 2)
	require.Equal(t, old, handle.spec)
}

func TestUpdate_ConcurrentWriteConflictKeepsWinnerSchedule(t *testing.T) {
	winnerSchedule := &types.ExportSchedule{Hour: 2, Timezone: "Asia/Kolkata"}
	handle := &exportHandleFake{spec: client.ScheduleSpec{CronExpressions: []string{"0 2 * * *"}, TimeZoneName: "Asia/Kolkata"}}
	conflict := ierr.NewError("changed").Mark(ierr.ErrVersionConflict)
	repo := &exportRepoFake{task: scheduledRow(nil), settingsErr: conflict, winner: scheduledRow(winnerSchedule)}
	s := newExportService(repo, &exportTemporalFake{handle: handle})

	_, err := s.UpdateScheduledTask(exportCtx(), "st_1", dto.UpdateScheduledTaskRequest{Schedule: kolkata()})
	require.True(t, ierr.IsVersionConflict(err))
	require.Len(t, handle.updates, 2)
	require.Equal(t, []string{"0 2 * * *"}, handle.spec.CronExpressions)
	require.Equal(t, "Asia/Kolkata", handle.spec.TimeZoneName)
	require.Nil(t, repo.settings)
}

func TestRun_ScheduledRowNoBodyPassesNoWindow(t *testing.T) {
	tc := &exportTemporalFake{}
	repo := &exportRepoFake{task: scheduledRow(kolkata())}
	s := newExportService(repo, tc)

	_, err := s.TriggerForceRun(exportCtx(), "st_1", dto.TriggerForceRunRequest{})
	require.NoError(t, err)
	input := tc.args[0].(exportWorkflows.ExecuteExportWorkflowInput)
	require.Nil(t, input.CustomStartTime)
	require.Nil(t, input.CustomEndTime)
}

func TestRun_PausedExport(t *testing.T) {
	tests := []struct {
		name     string
		interval types.ScheduledTaskInterval
		wantErr  bool
	}{
		{"daily paused is rejected", types.ScheduledTaskIntervalDaily, true},
		{"manual ignores enabled", types.ScheduledTaskIntervalManual, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tc := &exportTemporalFake{}
			s := newExportService(&exportRepoFake{task: disabledRow(tt.interval, nil)}, tc)
			s.scheduler = &exportSchedulerFake{}

			_, err := s.TriggerForceRun(exportCtx(), "st_1", dto.TriggerForceRunRequest{})
			if tt.wantErr {
				require.True(t, ierr.IsValidation(err), "got %v", err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestRun_RejectsArchivedOrDeletedBeforePausedCheck(t *testing.T) {
	for _, status := range []types.Status{types.StatusArchived, types.StatusDeleted} {
		tc := &exportTemporalFake{}
		row := scheduledRow(nil)
		row.Status = status
		row.Enabled = false
		s := newExportService(&exportRepoFake{task: row}, tc)

		_, err := s.TriggerForceRun(exportCtx(), "st_1", dto.TriggerForceRunRequest{})
		require.Error(t, err, status)
		require.True(t, ierr.IsValidation(err))
		require.Contains(t, err.Error(), "cannot run archived or deleted")
		require.Nil(t, tc.args)
	}
}

func TestRun_OldRowUnchanged(t *testing.T) {
	tc := &exportTemporalFake{}
	repo := &exportRepoFake{task: scheduledRow(nil)}
	s := newExportService(repo, tc)

	_, err := s.TriggerForceRun(exportCtx(), "st_1", dto.TriggerForceRunRequest{})
	require.NoError(t, err)
	input := tc.args[0].(exportWorkflows.ExecuteExportWorkflowInput)
	require.NotNil(t, input.CustomStartTime)
	require.NotNil(t, input.CustomEndTime)
}

func intervalRow(interval types.ScheduledTaskInterval) *scheduledtask.ScheduledTask {
	row := scheduledRow(&types.ExportSchedule{Hour: 1, Timezone: "UTC", DayOfWeek: new(int), DayOfMonth: new(int)})
	row.Interval = interval
	return row
}

func TestUpdate_RenameWeeklyKeepsSchedule(t *testing.T) {
	handle := &exportHandleFake{}
	tc := &exportTemporalFake{handle: handle}
	repo := &exportRepoFake{task: intervalRow(types.ScheduledTaskIntervalWeekly)}
	s := newExportService(repo, tc)
	before := *repo.task.Schedule

	name := "x"
	_, err := s.UpdateScheduledTask(exportCtx(), "st_1", dto.UpdateScheduledTaskRequest{Name: &name})
	require.NoError(t, err)
	require.Equal(t, "x", repo.settings.Name)
	require.Equal(t, before, *repo.settings.Schedule)
	require.Empty(t, handle.updates)
}

func TestUpdate_RenameAndDisableMonthly(t *testing.T) {
	handle := &exportHandleFake{}
	tc := &exportTemporalFake{handle: handle}
	repo := &exportRepoFake{task: intervalRow(types.ScheduledTaskIntervalMonthly)}
	s := newExportService(repo, tc)

	name, enabled := "x", false
	resp, err := s.UpdateScheduledTask(exportCtx(), "st_1", dto.UpdateScheduledTaskRequest{Name: &name, Enabled: &enabled})
	require.NoError(t, err)
	require.Equal(t, "x", repo.settings.Name)
	require.False(t, resp.Enabled)
	require.Equal(t, 1, handle.pauses)
	require.Empty(t, handle.updates)
}

func TestCreate_RejectsSubHourlyIntervals(t *testing.T) {
	for _, interval := range []types.ScheduledTaskInterval{"15MIN", "30MIN", "custom"} {
		t.Run(string(interval), func(t *testing.T) {
			repo, tc := &exportRepoFake{}, &exportTemporalFake{}
			s := newExportService(repo, tc)

			_, err := s.CreateScheduledTask(exportCtx(), dto.CreateScheduledTaskRequest{
				ConnectionID: "conn_1",
				EntityType:   types.ScheduledTaskEntityTypeInvoice,
				Interval:     interval,
				JobConfig:    &types.S3JobConfig{},
			})
			require.True(t, ierr.IsValidation(err))
			require.Nil(t, repo.created)
		})
	}
}

func TestUpdate_RenameExisting15MinExport(t *testing.T) {
	handle := &exportHandleFake{}
	tc := &exportTemporalFake{handle: handle}
	row := scheduledRow(nil)
	row.ConnectionID = "conn_1"
	row.Interval = "15MIN"
	repo := &exportRepoFake{task: row}
	s := newExportService(repo, tc)

	name, enabled := "x", false
	resp, err := s.UpdateScheduledTask(exportCtx(), "st_1", dto.UpdateScheduledTaskRequest{Name: &name, Enabled: &enabled})
	require.NoError(t, err)
	require.Equal(t, "x", repo.settings.Name)
	require.Equal(t, types.ScheduledTaskInterval("15MIN"), resp.Interval)
	require.False(t, resp.Enabled)
}

var errBoom = errors.New("boom")

func recordedS3Conn() *connection.Connection {
	conn := managedS3Conn()
	conn.SyncConfig.Storage.Bucket = "rec-bucket"
	conn.SyncConfig.Storage.Region = "eu-west-1"
	return conn
}

func gcsConn() *connection.Connection {
	conn := managedS3Conn()
	conn.ProviderType = types.SecretProviderGCS
	return conn
}

func customConn(provider types.SecretProvider) *connection.Connection {
	return &connection.Connection{ID: "conn_1", ProviderType: provider, BaseModel: types.BaseModel{Status: types.StatusPublished}}
}

func TestCreateStorage_ConnectionID(t *testing.T) {
	badMetadata := types.ExportMetadataFields{{EntityType: types.ExportMetadataEntityTypeCustomer, FieldKey: "k"}}
	customJob := func() *types.S3JobConfig {
		return &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "b", Region: "r", KeyPrefix: "p"}}
	}
	var written []string

	tests := []struct {
		name     string
		conn     *connection.Connection
		connErr  error
		job      *types.S3JobConfig
		cfg      func(*config.Configuration)
		resolver exportResolverFake
		wantErr  func(error) bool
		wantIs   error
		want     *types.S3JobConfig
		wantDest []types.ExportDestination
	}{
		{name: "lookup fails", connErr: errBoom, job: &types.S3JobConfig{}, wantErr: ierr.IsNotFound},
		{name: "managed gcs without job config", conn: gcsConn(), wantErr: ierr.IsValidation},
		{name: "managed gcs bad compression", conn: gcsConn(), job: &types.S3JobConfig{Compression: "zip"}, wantErr: ierr.IsValidation},
		{
			name: "managed gcs bucket unset", conn: gcsConn(), job: &types.S3JobConfig{},
			cfg:     func(c *config.Configuration) { c.FlexpriceGCSExports.Bucket = "" },
			wantErr: ierr.IsValidation,
		},
		{name: "managed gcs bad metadata", conn: gcsConn(), job: &types.S3JobConfig{ExportMetadataFields: badMetadata}, wantErr: ierr.IsValidation},
		{
			name: "managed gcs ok", conn: gcsConn(), job: &types.S3JobConfig{Compression: types.S3CompressionTypeGzip},
			want: &types.S3JobConfig{ExportStorage: types.ExportStorage{Provider: types.SecretProviderGCS, Bucket: "fp-gcs", KeyPrefix: "exports/t1/e1/conn"}, Compression: types.S3CompressionTypeGzip},
		},
		{name: "managed s3 without job config", conn: managedS3Conn(), wantErr: ierr.IsValidation},
		{name: "managed s3 insecure endpoint", conn: managedS3Conn(), job: &types.S3JobConfig{ExportStorage: types.ExportStorage{EndpointURL: "http://example.com"}}, wantErr: ierr.IsValidation},
		{
			name: "managed s3 bucket unset", conn: managedS3Conn(), job: &types.S3JobConfig{},
			cfg:     func(c *config.Configuration) { c.FlexpriceS3Exports.Bucket = "" },
			wantErr: ierr.IsValidation,
		},
		{name: "managed s3 bad metadata", conn: managedS3Conn(), job: &types.S3JobConfig{ExportMetadataFields: badMetadata}, wantErr: ierr.IsValidation},
		{
			name: "managed s3 ok", conn: managedS3Conn(), job: &types.S3JobConfig{},
			want: &types.S3JobConfig{
				ExportStorage: types.ExportStorage{Bucket: "fp-bucket", Region: "us-west-2", KeyPrefix: "exports/t1/e1/conn", Encryption: types.S3EncryptionTypeAES256},
				Compression:   types.S3CompressionTypeNone,
			},
		},
		{
			name: "managed s3 recorded bucket and region win", conn: recordedS3Conn(), job: &types.S3JobConfig{},
			want: &types.S3JobConfig{
				ExportStorage: types.ExportStorage{Bucket: "rec-bucket", Region: "eu-west-1", KeyPrefix: "exports/t1/e1/conn", Encryption: types.S3EncryptionTypeAES256},
				Compression:   types.S3CompressionTypeNone,
			},
		},
		{name: "custom gcs unsupported", conn: customConn(types.SecretProviderGCS), job: customJob(), wantErr: ierr.IsValidation},
		{
			name: "custom s3 bad compression", conn: customConn(types.SecretProviderS3),
			job:     &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "b", Region: "r"}, Compression: "zip"},
			wantErr: ierr.IsValidation,
		},
		{name: "custom s3 without job config", conn: customConn(types.SecretProviderS3), wantErr: ierr.IsValidation},
		{name: "custom s3 bucket missing", conn: customConn(types.SecretProviderS3), job: &types.S3JobConfig{ExportStorage: types.ExportStorage{Region: "r"}}, wantErr: ierr.IsValidation},
		{
			name: "custom s3 bad metadata", conn: customConn(types.SecretProviderS3),
			job:     &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "b", Region: "r"}, ExportMetadataFields: badMetadata},
			wantErr: ierr.IsValidation,
		},
		{
			name: "custom s3 storage unresolvable", conn: customConn(types.SecretProviderS3), job: customJob(),
			resolver: exportResolverFake{exportErr: errBoom}, wantIs: errBoom,
		},
		{
			name: "custom s3 bucket unreachable", conn: customConn(types.SecretProviderS3), job: customJob(),
			resolver: exportResolverFake{exportStore: exportStorageFake{connErr: errBoom}}, wantIs: errBoom,
		},
		{
			name: "custom s3 bucket not writable", conn: customConn(types.SecretProviderS3), job: customJob(),
			resolver: exportResolverFake{exportStore: exportStorageFake{writeErr: errBoom, writtenKeys: &written}}, wantIs: errBoom,
		},
		{
			name: "custom s3 ok", conn: customConn(types.SecretProviderS3), job: customJob(),
			resolver: exportResolverFake{exportStore: exportStorageFake{writtenKeys: &written}},
			want:     &types.S3JobConfig{Compression: types.S3CompressionTypeNone},
			wantDest: []types.ExportDestination{{
				ConnectionID:  "conn_1",
				ExportStorage: types.ExportStorage{Provider: types.SecretProviderS3, Bucket: "b", Region: "r", KeyPrefix: "p", Encryption: types.S3EncryptionTypeAES256},
			}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			written = nil
			s := newExportService(&exportRepoFake{}, &exportTemporalFake{})
			s.connectionRepo = exportConnRepoFake{conn: tt.conn, err: tt.connErr}
			s.storageResolver = tt.resolver
			if tt.cfg != nil {
				tt.cfg(s.config)
			}

			got, dests, err := s.createStorage(exportCtx(), dto.CreateScheduledTaskRequest{
				ConnectionID: "conn_1",
				EntityType:   types.ScheduledTaskEntityTypeInvoice,
				JobConfig:    tt.job,
			}, "st_1")
			if tt.wantIs != nil {
				require.ErrorIs(t, err, tt.wantIs)
				require.Nil(t, got)
				return
			}
			if tt.wantErr != nil {
				require.Error(t, err)
				require.True(t, tt.wantErr(err), "got %v", err)
				require.Nil(t, got)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
			require.Equal(t, tt.wantDest, dests)
		})
	}

	require.Len(t, written, 1)
	require.Contains(t, written[0], "flexprice-write-check")
}

func TestFlexpriceJobConfig(t *testing.T) {
	badMetadata := types.ExportMetadataFields{{EntityType: types.ExportMetadataEntityTypeCustomer, FieldKey: "k"}}
	tests := []struct {
		name     string
		resolver exportResolverFake
		cfg      func(*config.Configuration)
		job      *types.S3JobConfig
		wantErr  func(error) bool
		wantIs   error
		want     types.S3CompressionType
	}{
		{name: "platform storage unavailable", resolver: exportResolverFake{platformErr: errBoom}, wantIs: errBoom},
		{
			name: "gcs bucket unset", resolver: exportResolverFake{provider: storage.ProviderGCS},
			cfg: func(c *config.Configuration) { c.FlexpriceGCSExports.Bucket = "" }, wantErr: ierr.IsValidation,
		},
		{
			name: "s3 bucket unset", resolver: exportResolverFake{provider: storage.ProviderS3},
			cfg: func(c *config.Configuration) { c.FlexpriceS3Exports.Bucket = "" }, wantErr: ierr.IsValidation,
		},
		{
			name: "bad metadata", resolver: exportResolverFake{provider: storage.ProviderS3},
			job: &types.S3JobConfig{ExportMetadataFields: badMetadata}, wantErr: ierr.IsValidation,
		},
		{
			name: "request compression kept", resolver: exportResolverFake{provider: storage.ProviderS3},
			job: &types.S3JobConfig{Compression: types.S3CompressionTypeGzip}, want: types.S3CompressionTypeGzip,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newExportService(&exportRepoFake{}, &exportTemporalFake{})
			s.storageResolver = tt.resolver
			if tt.cfg != nil {
				tt.cfg(s.config)
			}

			got, err := s.flexpriceJobConfig(exportCtx(), types.ScheduledTaskEntityTypeInvoice, tt.job, "st_9")
			if tt.wantIs != nil {
				require.ErrorIs(t, err, tt.wantIs)
				return
			}
			if tt.wantErr != nil {
				require.Error(t, err)
				require.True(t, tt.wantErr(err), "got %v", err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got.Compression)
			require.Equal(t, "exports/t1/e1/st_9", got.KeyPrefix)
		})
	}
}

func TestCreate_FailureRollsBack(t *testing.T) {
	tests := []struct {
		name        string
		repoErr     error
		schedErr    error
		wantErr     func(error) bool
		wantDeleted bool
	}{
		{name: "database rejects row", repoErr: errBoom, wantErr: ierr.IsDatabase},
		{name: "temporal schedule fails", schedErr: errBoom, wantErr: ierr.IsInternal, wantDeleted: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &exportRepoFake{createErr: tt.repoErr}
			sched := &exportSchedulerFake{createErr: tt.schedErr}
			s := newExportService(repo, &exportTemporalFake{})
			s.scheduler = sched

			resp, err := s.CreateScheduledTask(exportCtx(), dto.CreateScheduledTaskRequest{
				EntityType: types.ScheduledTaskEntityTypeInvoice,
				Interval:   types.ScheduledTaskIntervalDaily,
				Enabled:    true,
			})
			require.Nil(t, resp)
			require.True(t, tt.wantErr(err), "got %v", err)
			if tt.wantDeleted {
				require.Equal(t, []string{repo.created.ID}, repo.deleted)
				return
			}
			require.Empty(t, repo.deleted)
			require.Empty(t, sched.calls)
		})
	}
}

func TestCreate_InvalidRequestsAndFlexpriceConfigErrors(t *testing.T) {
	tests := []struct {
		name string
		req  dto.CreateScheduledTaskRequest
		res  exportResolverFake
	}{
		{name: "missing entity type", req: dto.CreateScheduledTaskRequest{Interval: types.ScheduledTaskIntervalDaily}},
		{
			name: "platform storage unavailable",
			req:  dto.CreateScheduledTaskRequest{EntityType: types.ScheduledTaskEntityTypeInvoice, Interval: types.ScheduledTaskIntervalDaily},
			res:  exportResolverFake{platformErr: errBoom},
		},
		{
			name: "connection storage unresolvable",
			req: dto.CreateScheduledTaskRequest{
				ConnectionID: "conn_1", EntityType: types.ScheduledTaskEntityTypeInvoice,
				Interval: types.ScheduledTaskIntervalDaily, JobConfig: &types.S3JobConfig{},
			},
			res: exportResolverFake{exportErr: errBoom},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &exportRepoFake{}
			s := newExportService(repo, &exportTemporalFake{})
			s.storageResolver = tt.res
			s.connectionRepo = exportConnRepoFake{conn: customConn(types.SecretProviderS3)}

			_, err := s.CreateScheduledTask(exportCtx(), tt.req)
			require.Error(t, err)
			require.Nil(t, repo.created)
		})
	}
}

func TestUpdate_EnabledToggleWithScheduler(t *testing.T) {
	tests := []struct {
		name            string
		interval        types.ScheduledTaskInterval
		enabledRow      bool
		scheduleID      string
		toggleTo        bool
		sched           *exportSchedulerFake
		handle          *exportHandleFake
		wantPaused      bool
		repoErr         error
		wantErr         func(error) bool
		wantCalls       []string
		wantSaves       int
		wantUpdates     int
		wantEnabled     bool
		wantScheduleIDs []string
	}{
		{
			name: "resume records schedule id", toggleTo: true, sched: &exportSchedulerFake{},
			wantCalls: []string{"resume"}, wantSaves: 1, wantEnabled: true, wantScheduleIDs: []string{"st_1"},
		},
		{
			name: "resume keeps existing schedule id", scheduleID: "st_old", toggleTo: true, sched: &exportSchedulerFake{},
			wantCalls: []string{"resume"}, wantSaves: 1, wantEnabled: true,
		},
		{
			name: "resume failure restores row", toggleTo: true, sched: &exportSchedulerFake{resumeErr: errBoom},
			wantErr: ierr.IsInternal, wantCalls: []string{"resume", "pause"}, wantSaves: 2, wantEnabled: false,
		},
		{
			name: "pause", enabledRow: true, sched: &exportSchedulerFake{},
			wantCalls: []string{"pause"}, wantSaves: 1, wantEnabled: false,
		},
		{
			name: "pause failure restores row", enabledRow: true, sched: &exportSchedulerFake{pauseErr: errBoom},
			wantErr: ierr.IsInternal, wantCalls: []string{"pause"}, wantSaves: 2, wantEnabled: true,
		},
		{
			name: "database failure skips scheduler", toggleTo: true, sched: &exportSchedulerFake{}, repoErr: errBoom,
			wantErr: ierr.IsDatabase, wantSaves: 1,
		},
		{
			name: "concurrent change skips scheduler", toggleTo: true, sched: &exportSchedulerFake{}, repoErr: ierr.NewError("changed").Mark(ierr.ErrVersionConflict),
			wantErr: ierr.IsVersionConflict, wantSaves: 1,
		},
		{
			name: "no scheduler configured", toggleTo: true, wantSaves: 1, wantEnabled: true,
		},
		{
			name: "enabling an enabled export unpauses schedule", enabledRow: true, toggleTo: true, handle: &exportHandleFake{paused: true},
			wantEnabled: true, wantScheduleIDs: []string{"st_1"},
		},
		{
			name: "enabling an enabled export surfaces resume failure", enabledRow: true, toggleTo: true, handle: &exportHandleFake{paused: true, resumeErr: errBoom},
			wantErr: ierr.IsInternal, wantPaused: true,
		},
		{
			name: "disabling a disabled export is a no-op", toggleTo: false, sched: &exportSchedulerFake{}, wantEnabled: false,
		},
		{
			name: "manual resume skips scheduler", interval: types.ScheduledTaskIntervalManual, toggleTo: true, sched: &exportSchedulerFake{},
			wantSaves: 1, wantEnabled: true,
		},
		{
			name: "manual pause skips scheduler", interval: types.ScheduledTaskIntervalManual, enabledRow: true, sched: &exportSchedulerFake{},
			wantSaves: 1, wantEnabled: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			row := scheduledRow(nil)
			if tt.interval != "" {
				row.Interval = tt.interval
			}
			row.Enabled = tt.enabledRow
			row.TemporalScheduleID = tt.scheduleID
			repo := &exportRepoFake{task: row, settingsErr: tt.repoErr}
			s := newExportService(repo, &exportTemporalFake{})
			s.scheduler = nil
			if tt.sched != nil {
				s.scheduler = tt.sched
			}
			if tt.handle != nil {
				s = newExportService(repo, &exportTemporalFake{handle: tt.handle})
			}

			resp, err := s.UpdateScheduledTask(exportCtx(), "st_1", dto.UpdateScheduledTaskRequest{Enabled: &tt.toggleTo})
			if tt.sched != nil {
				require.Equal(t, tt.wantCalls, tt.sched.calls)
			}
			require.Len(t, repo.saves, tt.wantSaves)
			require.Len(t, repo.updates, tt.wantUpdates)
			if tt.handle != nil {
				require.Equal(t, tt.wantPaused, tt.handle.paused)
			}
			if tt.wantErr != nil {
				require.True(t, tt.wantErr(err), "got %v", err)
				if len(repo.saves) > 1 {
					require.Equal(t, tt.wantEnabled, repo.saves[len(repo.saves)-1].Enabled)
				}
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantEnabled, resp.Enabled)
			require.Equal(t, tt.wantScheduleIDs, repo.scheduleIDs)
		})
	}
}

func TestUpdate_RejectsBadRequestsAndMissingRow(t *testing.T) {
	enabled := true
	long := string(make([]byte, 121))
	tests := []struct {
		name    string
		req     dto.UpdateScheduledTaskRequest
		getErr  error
		wantErr func(error) bool
	}{
		{name: "empty request", wantErr: ierr.IsValidation},
		{name: "name too long", req: dto.UpdateScheduledTaskRequest{Name: &long}, wantErr: ierr.IsValidation},
		{name: "row missing", req: dto.UpdateScheduledTaskRequest{Enabled: &enabled}, getErr: errBoom, wantErr: ierr.IsNotFound},
		{
			name:    "invalid schedule for interval",
			req:     dto.UpdateScheduledTaskRequest{Schedule: &types.ExportSchedule{Hour: 99, Timezone: "UTC"}},
			wantErr: ierr.IsValidation,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &exportRepoFake{task: scheduledRow(nil), getErr: tt.getErr}
			s := newExportService(repo, &exportTemporalFake{handle: &exportHandleFake{}})

			_, err := s.UpdateScheduledTask(exportCtx(), "st_1", tt.req)
			require.True(t, tt.wantErr(err), "got %v", err)
			require.Nil(t, repo.settings)
			require.Empty(t, repo.updates)
		})
	}
}

func TestUpdate_ScheduleChangeSchedulerFailureAbortsSave(t *testing.T) {
	sched := &exportSchedulerFake{specErr: errBoom}
	repo := &exportRepoFake{task: scheduledRow(nil)}
	s := newExportService(repo, &exportTemporalFake{})
	s.scheduler = sched

	_, err := s.UpdateScheduledTask(exportCtx(), "st_1", dto.UpdateScheduledTaskRequest{Schedule: kolkata()})
	require.ErrorIs(t, err, errBoom)
	require.Equal(t, []string{"spec"}, sched.calls)
	require.Nil(t, repo.settings)
}

func TestUpdate_ScheduleChangeWithoutScheduler(t *testing.T) {
	repo := &exportRepoFake{task: scheduledRow(nil)}
	s := newExportService(repo, &exportTemporalFake{})
	s.scheduler = nil

	_, err := s.UpdateScheduledTask(exportCtx(), "st_1", dto.UpdateScheduledTaskRequest{Schedule: kolkata()})
	require.NoError(t, err)
	require.Equal(t, kolkata(), repo.settings.Schedule)
}

func TestUpdate_DatabaseErrorWithoutSyncedScheduleSkipsRevert(t *testing.T) {
	sched := &exportSchedulerFake{}
	repo := &exportRepoFake{task: scheduledRow(nil), settingsErr: errBoom}
	s := newExportService(repo, &exportTemporalFake{})
	s.scheduler = sched

	name := "x"
	_, err := s.UpdateScheduledTask(exportCtx(), "st_1", dto.UpdateScheduledTaskRequest{Name: &name})
	require.True(t, ierr.IsDatabase(err), "got %v", err)
	require.Empty(t, sched.calls)
}

func TestDelete(t *testing.T) {
	archived := scheduledRow(nil)
	archived.Status = types.StatusArchived
	manual := scheduledRow(nil)
	manual.Interval = types.ScheduledTaskIntervalManual
	tests := []struct {
		name        string
		row         *scheduledtask.ScheduledTask
		getErr      error
		sched       *exportSchedulerFake
		repoErr     error
		wantErr     func(error) bool
		wantCalls   []string
		wantUpdates int
	}{
		{name: "row missing", row: scheduledRow(nil), getErr: errBoom, sched: &exportSchedulerFake{}, wantErr: ierr.IsNotFound},
		{name: "already archived", row: archived, sched: &exportSchedulerFake{}, wantErr: ierr.IsValidation},
		{
			name: "temporal failure keeps row", row: scheduledRow(nil), sched: &exportSchedulerFake{deleteErr: errBoom},
			wantErr: ierr.IsInternal, wantCalls: []string{"delete"},
		},
		{
			name: "database failure", row: scheduledRow(nil), sched: &exportSchedulerFake{}, repoErr: errBoom,
			wantErr: ierr.IsDatabase, wantCalls: []string{"delete"}, wantUpdates: 1,
		},
		{name: "deletes schedule and row", row: scheduledRow(nil), sched: &exportSchedulerFake{}, wantCalls: []string{"delete"}, wantUpdates: 1},
		{name: "no scheduler configured", row: scheduledRow(nil), wantUpdates: 1},
		{name: "manual skips scheduler", row: manual, sched: &exportSchedulerFake{}, wantUpdates: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &exportRepoFake{task: tt.row, getErr: tt.getErr, updateErr: tt.repoErr}
			s := newExportService(repo, &exportTemporalFake{})
			s.scheduler = nil
			if tt.sched != nil {
				s.scheduler = tt.sched
			}

			err := s.DeleteScheduledTask(exportCtx(), "st_1")
			if tt.sched != nil {
				require.Equal(t, tt.wantCalls, tt.sched.calls)
			}
			require.Len(t, repo.updates, tt.wantUpdates)
			if tt.wantErr != nil {
				require.True(t, tt.wantErr(err), "got %v", err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, types.StatusDeleted, repo.updates[0].Status)
			require.False(t, repo.updates[0].Enabled)
		})
	}
}

func TestTriggerForceRun_Responses(t *testing.T) {
	start := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(24 * time.Hour)
	tests := []struct {
		name       string
		row        *scheduledtask.ScheduledTask
		getErr     error
		noSched    bool
		startErr   error
		req        dto.TriggerForceRunRequest
		wantErr    func(error) bool
		wantMode   string
		wantWindow bool
	}{
		{name: "no scheduler", row: scheduledRow(nil), noSched: true, wantErr: ierr.IsInternal},
		{name: "row missing", row: scheduledRow(nil), getErr: errBoom, wantErr: ierr.IsDatabase},
		{name: "start fails", row: scheduledRow(nil), startErr: errBoom, wantErr: func(err error) bool { return errors.Is(err, errBoom) }},
		{name: "paused scheduled row", row: disabledRow(types.ScheduledTaskIntervalDaily, kolkata()), wantErr: ierr.IsValidation},
		{name: "disabled manual row runs", row: disabledRow(types.ScheduledTaskIntervalManual, nil), wantMode: "force run"},
		{name: "retired interval row", row: intervalRow("15MIN"), wantErr: ierr.IsValidation},
		{name: "legacy row has no window", row: scheduledRow(nil), wantMode: "force run"},
		{name: "scheduled row has no window", row: scheduledRow(kolkata()), wantMode: "force run"},
		{
			name: "custom window", row: scheduledRow(kolkata()),
			req:      dto.TriggerForceRunRequest{StartTime: &start, EndTime: &end},
			wantMode: "custom", wantWindow: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sched := &exportSchedulerFake{startErr: tt.startErr}
			s := newExportService(&exportRepoFake{task: tt.row, getErr: tt.getErr}, &exportTemporalFake{})
			s.scheduler = sched
			if tt.noSched {
				s.scheduler = nil
			}

			resp, err := s.TriggerForceRun(exportCtx(), "st_1", tt.req)
			if tt.wantErr != nil {
				require.Nil(t, resp)
				require.True(t, tt.wantErr(err), "got %v", err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantMode, resp.Mode)
			require.NotEmpty(t, resp.WorkflowID)
			require.Equal(t, tt.wantWindow, resp.StartTime != nil && resp.EndTime != nil)
			require.Len(t, sched.runs, 1)
			require.Equal(t, tt.wantWindow, sched.runs[0].Start != nil && sched.runs[0].End != nil)
			if tt.req.StartTime != nil {
				require.True(t, resp.StartTime.Equal(start))
				require.True(t, resp.EndTime.Equal(end))
				require.True(t, sched.runs[0].Start.Equal(start))
				require.True(t, sched.runs[0].End.Equal(end))
			}
		})
	}
}

func TestGetAndListScheduledTasks(t *testing.T) {
	t.Run("get missing", func(t *testing.T) {
		s := newExportService(&exportRepoFake{getErr: errBoom}, &exportTemporalFake{})
		_, err := s.GetScheduledTask(exportCtx(), "st_1")
		require.True(t, ierr.IsNotFound(err), "got %v", err)
	})

	t.Run("get found", func(t *testing.T) {
		s := newExportService(&exportRepoFake{task: scheduledRow(nil)}, &exportTemporalFake{})
		resp, err := s.GetScheduledTask(exportCtx(), "st_1")
		require.NoError(t, err)
		require.Equal(t, "st_1", resp.ID)
	})

	t.Run("list repo failure", func(t *testing.T) {
		s := newExportService(&exportRepoFake{listErr: errBoom}, &exportTemporalFake{})
		_, err := s.ListScheduledTasks(exportCtx(), nil, "", "", "", "", "", "")
		require.True(t, ierr.IsDatabase(err), "got %v", err)
	})

	enabledFilter := func(v bool) *bool { return &v }
	tests := []struct {
		name    string
		enabled string
		want    *bool
	}{
		{name: "any", enabled: ""},
		{name: "enabled only", enabled: "true", want: enabledFilter(true)},
		{name: "disabled only", enabled: "false", want: enabledFilter(false)},
		{name: "unrecognised ignored", enabled: "maybe"},
	}
	for _, tt := range tests {
		t.Run("list "+tt.name, func(t *testing.T) {
			repo := &exportRepoFake{}
			s := newExportService(repo, &exportTemporalFake{})

			resp, err := s.ListScheduledTasks(exportCtx(), nil, "conn_1", types.ScheduledTaskEntityTypeInvoice, types.ScheduledTaskIntervalDaily, tt.enabled, "", "")
			require.NoError(t, err)
			require.Len(t, resp.Items, 1)
			require.Equal(t, 1, resp.Pagination.Total)
			require.Equal(t, tt.want, repo.listed.Enabled)
			require.Equal(t, "t1", repo.listed.TenantID)
			require.Equal(t, "e1", repo.listed.EnvironmentID)
			require.Equal(t, "conn_1", repo.listed.ConnectionID)
		})
	}
}

func publishedS3Conn(id string) *connection.Connection {
	return &connection.Connection{
		ID:           id,
		ProviderType: types.SecretProviderS3,
		BaseModel:    types.BaseModel{Status: types.StatusPublished},
	}
}

func destService(repo *exportRepoFake, probed *[]string) *scheduledTaskService {
	s := newExportService(repo, &exportTemporalFake{})
	s.config.Exports.MultiDestinationEnabled = true
	s.connectionRepo = exportConnRepoFake{byID: map[string]*connection.Connection{
		"c1":      publishedS3Conn("c1"),
		"c2":      publishedS3Conn("c2"),
		"managed": managedS3Conn(),
		"stripe": func() *connection.Connection {
			c := publishedS3Conn("stripe")
			c.ProviderType = types.SecretProviderStripe
			return c
		}(),
		"gcs": func() *connection.Connection {
			c := publishedS3Conn("gcs")
			c.ProviderType = types.SecretProviderGCS
			return c
		}(),
	}}
	s.storageResolver = exportResolverFake{
		provider:    storage.ProviderS3,
		exportStore: exportStorageFake{probes: probed},
	}
	return s
}

func dest(connectionID, bucket string) types.ExportDestination {
	return types.ExportDestination{ConnectionID: connectionID, ExportStorage: types.ExportStorage{Bucket: bucket, Region: "us-east-1"}}
}

func tooManyDests() []types.ExportDestination {
	dests := make([]types.ExportDestination, types.MaxExportDestinations+1)
	for i := range dests {
		dests[i] = dest("missing", "b")
	}
	return dests
}

func TestCreate_Destinations(t *testing.T) {
	legacyJob := &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "b", Region: "r", KeyPrefix: "p"}}
	tests := []struct {
		name         string
		flagOff      bool
		req          dto.CreateScheduledTaskRequest
		wantErr      bool
		wantDests    int
		wantConn     string
		wantNilDests bool
		wantProbed   []string
	}{
		{
			name:      "two destinations flag on",
			req:       dto.CreateScheduledTaskRequest{Destinations: []types.ExportDestination{dest("c1", "b1"), dest("c2", "b2")}},
			wantDests: 2, wantConn: "c1",
			wantProbed: []string{"c1:invoice/flexprice-write-check.txt", "c2:invoice/flexprice-write-check.txt"},
		},
		{
			name:      "prefix probes entity segment",
			req:       dto.CreateScheduledTaskRequest{Destinations: []types.ExportDestination{{ConnectionID: "c1", ExportStorage: types.ExportStorage{Bucket: "b1", Region: "us-east-1", KeyPrefix: "p"}}}},
			wantDests: 1, wantConn: "c1",
			wantProbed: []string{"c1:p/invoice/flexprice-write-check.txt"},
		},
		{
			name:    "two destinations flag off",
			flagOff: true,
			req:     dto.CreateScheduledTaskRequest{Destinations: []types.ExportDestination{dest("c1", "b1"), dest("c2", "b2")}},
			wantErr: true,
		},
		{
			name:    "both shapes",
			req:     dto.CreateScheduledTaskRequest{ConnectionID: "c1", JobConfig: legacyJob, Destinations: []types.ExportDestination{dest("c2", "b2")}},
			wantErr: true,
		},
		{
			name:      "legacy shape",
			req:       dto.CreateScheduledTaskRequest{ConnectionID: "c1", JobConfig: legacyJob},
			wantDests: 1, wantConn: "c1",
			wantProbed: []string{"c1:p/invoice/flexprice-write-check.txt"},
		},
		{
			name:         "managed legacy",
			req:          dto.CreateScheduledTaskRequest{ConnectionID: "managed", JobConfig: &types.S3JobConfig{}},
			wantNilDests: true, wantConn: "managed",
		},
		{
			name:    "too many destinations rejected before lookups",
			req:     dto.CreateScheduledTaskRequest{Destinations: tooManyDests()},
			wantErr: true,
		},
		{
			name:    "gcs destination",
			req:     dto.CreateScheduledTaskRequest{Destinations: []types.ExportDestination{dest("gcs", "b1")}},
			wantErr: true,
		},
		{
			name:    "non storage destination",
			req:     dto.CreateScheduledTaskRequest{Destinations: []types.ExportDestination{dest("stripe", "b1")}},
			wantErr: true,
		},
		{
			name:    "managed destination",
			req:     dto.CreateScheduledTaskRequest{Destinations: []types.ExportDestination{dest("managed", "b1")}},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &exportRepoFake{}
			var probed []string
			s := destService(repo, &probed)
			s.config.Exports.MultiDestinationEnabled = !tt.flagOff
			tt.req.EntityType = types.ScheduledTaskEntityTypeInvoice
			tt.req.Interval = types.ScheduledTaskIntervalManual

			resp, err := s.CreateScheduledTask(exportCtx(), tt.req)
			if tt.wantErr {
				require.Error(t, err)
				require.Nil(t, repo.created)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantConn, repo.created.ConnectionID)
			if tt.wantNilDests {
				require.Nil(t, repo.created.Destinations)
				return
			}
			require.Len(t, repo.created.Destinations, tt.wantDests)
			require.Len(t, resp.Destinations, tt.wantDests)
			require.Equal(t, tt.wantProbed, probed)
		})
	}

	t.Run("probe and store see the connection owner", func(t *testing.T) {
		repo := &exportRepoFake{}
		var owners []string
		s := destService(repo, nil)
		owned := publishedS3Conn("c1")
		owned.BillingEntityID = lo.ToPtr("be_1")
		s.connectionRepo = exportConnRepoFake{byID: map[string]*connection.Connection{"c1": owned}}
		s.storageResolver = exportResolverFake{
			provider:    storage.ProviderS3,
			exportStore: exportStorageFake{owners: &owners},
			owners:      &owners,
		}

		_, err := s.CreateScheduledTask(exportCtx(), dto.CreateScheduledTaskRequest{
			Destinations: []types.ExportDestination{dest("c1", "b1")},
			EntityType:   types.ScheduledTaskEntityTypeInvoice, Interval: types.ScheduledTaskIntervalManual,
		})
		require.NoError(t, err)
		require.Equal(t, []string{"store:be_1", "probe:be_1"}, owners)
	})

	t.Run("legacy shape equals converted job config", func(t *testing.T) {
		repo := &exportRepoFake{}
		s := destService(repo, nil)
		_, err := s.CreateScheduledTask(exportCtx(), dto.CreateScheduledTaskRequest{
			ConnectionID: "c1", JobConfig: &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "b", Region: "r", KeyPrefix: "p"}},
			EntityType: types.ScheduledTaskEntityTypeInvoice, Interval: types.ScheduledTaskIntervalManual,
		})
		require.NoError(t, err)
		want := types.ExportDestination{
			ConnectionID:  "c1",
			ExportStorage: types.ExportStorage{Bucket: "b", Region: "r", KeyPrefix: "p", Encryption: types.S3EncryptionTypeAES256, Provider: types.SecretProviderS3},
		}
		require.Equal(t, []types.ExportDestination{want}, repo.created.Destinations)
	})
}

func TestUpdate_Destinations(t *testing.T) {
	existing := types.ExportDestination{
		ConnectionID:  "c1",
		ExportStorage: types.ExportStorage{Bucket: "b1", Region: "us-east-1", Encryption: types.S3EncryptionTypeAES256, Provider: types.SecretProviderS3},
	}
	row := func(orphaned bool) *scheduledtask.ScheduledTask {
		task := scheduledRow(nil)
		task.Interval = types.ScheduledTaskIntervalManual
		task.SetDestinations([]types.ExportDestination{existing}, nil)
		if orphaned {
			task.Orphan()
		}
		return task
	}
	enable := true
	tests := []struct {
		name       string
		orphaned   bool
		enabled    *bool
		dests      *[]types.ExportDestination
		wantErr    bool
		wantProbes []string
		wantConn   string
		wantLen    int
	}{
		{name: "clear destinations", dests: &[]types.ExportDestination{}, wantConn: "", wantLen: 0},
		{name: "unchanged skips probe", dests: &[]types.ExportDestination{dest("c1", "b1")}, wantConn: "c1", wantLen: 1},
		{
			name:       "added destination probes once",
			dests:      &[]types.ExportDestination{dest("c1", "b1"), dest("c2", "b2")},
			wantProbes: []string{"c2:invoice/flexprice-write-check.txt"}, wantConn: "c1", wantLen: 2,
		},
		{name: "orphan cannot be enabled", orphaned: true, enabled: &enable, wantErr: true},
		{
			name: "orphan enabled with new destination", orphaned: true, enabled: &enable,
			dests:      &[]types.ExportDestination{dest("c2", "b2")},
			wantProbes: []string{"c2:invoice/flexprice-write-check.txt"}, wantConn: "c2", wantLen: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &exportRepoFake{task: row(tt.orphaned)}
			var probed []string
			s := destService(repo, &probed)

			resp, err := s.UpdateScheduledTask(exportCtx(), "st_1", dto.UpdateScheduledTaskRequest{Enabled: tt.enabled, Destinations: tt.dests})
			if tt.wantErr {
				require.Error(t, err)
				require.True(t, ierr.IsValidation(err))
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantProbes, probed)
			require.Equal(t, tt.wantConn, repo.settings.ConnectionID)
			require.Len(t, repo.settings.Destinations, tt.wantLen)
			require.NotNil(t, repo.settings.Destinations)
			require.Equal(t, tt.wantLen == 0, repo.settings.IsManagedCopy())
			require.Len(t, resp.Destinations, tt.wantLen)
		})
	}
}

func TestResponse_LegacyRowHasOneDestination(t *testing.T) {
	task := scheduledRow(nil)
	task.ConnectionID = "c1"
	task.JobConfig = &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "b", Region: "r", Provider: types.SecretProviderS3}}

	resp := dto.ToScheduledTaskResponse(task)
	require.Len(t, resp.Destinations, 1)
	require.Equal(t, "c1", resp.Destinations[0].ConnectionID)
}

func TestResponse_HostedRowHasEmptyDestinationList(t *testing.T) {
	resp := dto.ToScheduledTaskResponse(scheduledRow(nil))
	encoded, err := json.Marshal(resp)
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"destinations":[]`)
}
