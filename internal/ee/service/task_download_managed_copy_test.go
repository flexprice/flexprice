package service

import (
	"context"
	"errors"
	"path"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/scheduledtask"
	"github.com/flexprice/flexprice/internal/domain/task"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/storage"
	"github.com/flexprice/flexprice/internal/storage/storagetypes"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

type downloadStore struct {
	fakeImportStorage
	bucket     string
	presignErr error
	missing    bool
	existsErr  error
}

func (d *downloadStore) PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error) {
	if d.presignErr != nil {
		return "", d.presignErr
	}
	return "https://" + d.bucket + ".store.test/" + key, nil
}

func (d *downloadStore) Exists(context.Context, string) (bool, error) {
	return !d.missing && d.existsErr == nil, d.existsErr
}

func (d *downloadStore) FileURL(key string) string { return "s3://" + d.bucket + "/" + key }

type downloadResolver struct {
	platform     storagetypes.Storage
	platformErr  error
	conn         storagetypes.Storage
	platformCall int
	platformBkt  string
	connCall     int
	connIDs      []string
	cfgs         []*types.S3JobConfig
}

func (r *downloadResolver) ForPlatform(context.Context, storage.Purpose) (storagetypes.Storage, error) {
	r.platformCall++
	if r.platformErr != nil {
		return nil, r.platformErr
	}
	return r.platform, nil
}
func (r *downloadResolver) ForConnection(context.Context, string) (storagetypes.Storage, error) {
	return nil, nil
}
func (r *downloadResolver) ForConnectionExport(_ context.Context, conn *connection.Connection, cfg *types.S3JobConfig) (storagetypes.Storage, error) {
	r.connCall++
	r.connIDs = append(r.connIDs, conn.ID)
	r.cfgs = append(r.cfgs, cfg)
	return r.conn, nil
}
func (r *downloadResolver) Provider() storage.Provider { return storage.ProviderS3 }
func (r *downloadResolver) BucketConfigFor(storage.Purpose) (config.BucketConfig, error) {
	return config.BucketConfig{Bucket: r.platformBkt}, nil
}

type stubScheduledTaskRepo struct {
	scheduledtask.Repository
	st *scheduledtask.ScheduledTask
}

func (r *stubScheduledTaskRepo) Get(context.Context, string) (*scheduledtask.ScheduledTask, error) {
	return r.st, nil
}

type stubConnectionRepo struct {
	connection.Repository
	gone    map[string]bool
	managed map[string]bool
}

func (r *stubConnectionRepo) Get(_ context.Context, id string) (*connection.Connection, error) {
	if r.gone[id] {
		return nil, ierr.NewError("connection not found").Mark(ierr.ErrNotFound)
	}
	conn := &connection.Connection{ID: id, ProviderType: types.SecretProviderS3}
	if r.managed[id] {
		conn.SyncConfig = &types.SyncConfig{Storage: &types.StorageExportConfig{IsFlexpriceManaged: true, Bucket: "platform-bkt"}}
	}
	return conn, nil
}

type downloadFixture struct {
	svc      TaskService
	resolver *downloadResolver
	ctx      context.Context
	prefix   string
}

func (s *TaskServiceSuite) newDownloadFixture(st *scheduledtask.ScheduledTask, tk *task.Task) *downloadFixture {
	t := s.T()
	ctx := types.SetEnvironmentID(s.GetContext(), "env_test")

	r := &downloadResolver{
		platform: &downloadStore{fakeImportStorage: *newFakeImportStorage(), bucket: "platform-bkt"},
		conn:     &downloadStore{fakeImportStorage: *newFakeImportStorage(), bucket: "cust-bkt"},
	}
	tk.BaseModel = types.GetDefaultBaseModel(ctx)
	require.NoError(t, s.GetStores().TaskRepo.Create(ctx, tk))

	svc := NewTaskService(ServiceParams{
		Logger:            s.GetLogger(),
		Config:            s.GetConfig(),
		TaskRepo:          s.GetStores().TaskRepo,
		ScheduledTaskRepo: &stubScheduledTaskRepo{st: st},
		ConnectionRepo:    &stubConnectionRepo{},
		StorageResolver:   r,
	})
	return &downloadFixture{
		svc:      svc,
		resolver: r,
		ctx:      ctx,
		prefix:   "exports/" + types.GetTenantID(ctx) + "/" + types.GetEnvironmentID(ctx) + "/",
	}
}

func managedScheduledTask(bucket string) *scheduledtask.ScheduledTask {
	return &scheduledtask.ScheduledTask{
		ID:        "sched_1",
		JobConfig: &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: bucket, Region: "us-east-1"}},
	}
}

func exportTask(id, fileURL string) *task.Task {
	return &task.Task{
		ID:              id,
		TaskType:        types.TaskTypeExport,
		EntityType:      types.EntityTypeEvents,
		FileType:        types.FileTypeCSV,
		TaskStatus:      types.TaskStatusCompleted,
		ScheduledTaskID: "sched_1",
		FileURL:         fileURL,
	}
}

func (s *TaskServiceSuite) TestDownload_ManagedCopyPresigns() {
	t := s.T()
	st := managedScheduledTask("platform-bkt")
	f := s.newDownloadFixture(st, exportTask("t1", ""))
	key := f.prefix + "sched_1/run.csv"
	tk, err := f.svc.(*taskService).TaskRepo.Get(f.ctx, "t1")
	require.NoError(t, err)
	tk.FileURL = "s3://platform-bkt/" + key
	require.NoError(t, f.svc.(*taskService).TaskRepo.Update(f.ctx, tk))

	url, err := f.svc.GenerateDownloadURL(f.ctx, "t1")
	require.NoError(t, err)
	require.Equal(t, "https://platform-bkt.store.test/"+key, url)
}

func (s *TaskServiceSuite) requireRejected(f *downloadFixture, id string) {
	_, err := f.svc.GenerateDownloadURL(f.ctx, id)
	s.Require().Error(err)
	s.Require().True(ierr.IsValidation(err), "want validation error, got %v", err)
	s.Require().Equal(0, f.resolver.platformCall)
	s.Require().Equal(0, f.resolver.connCall)
}

func (s *TaskServiceSuite) setFileURL(f *downloadFixture, id, fileURL string) {
	repo := f.svc.(*taskService).TaskRepo
	tk, err := repo.Get(f.ctx, id)
	s.Require().NoError(err)
	tk.FileURL = fileURL
	s.Require().NoError(repo.Update(f.ctx, tk))
}

func (s *TaskServiceSuite) TestDownload_ManagedCopyRejectsOtherTenantKey() {
	cases := map[string]func(prefix string) string{
		"other tenant":       func(string) string { return "s3://platform-bkt/exports/other/env/sched_1/run.csv" },
		"no trailing slash":  func(p string) string { return "s3://platform-bkt/" + p[:len(p)-1] + "x/run.csv" },
		"traversal":          func(p string) string { return "s3://platform-bkt/" + p + "../other/run.csv" },
		"non-exports prefix": func(string) string { return "s3://platform-bkt/invoices/run.csv" },
	}
	for name, fileURL := range cases {
		s.Run(name, func() {
			id := "t_" + strings.ReplaceAll(name, " ", "_")
			f := s.newDownloadFixture(managedScheduledTask("platform-bkt"), exportTask(id, ""))
			s.setFileURL(f, id, fileURL(f.prefix))
			s.requireRejected(f, id)
		})
	}
}

func (s *TaskServiceSuite) TestDownload_ManagedCopyRejectsEmptyEnvironment() {
	f := s.newDownloadFixture(managedScheduledTask("platform-bkt"), exportTask("t1", ""))
	s.setFileURL(f, "t1", "s3://platform-bkt/exports/"+types.GetTenantID(f.ctx)+"//sched_1/run.csv")
	f.ctx = types.SetEnvironmentID(f.ctx, "")
	s.requireRejected(f, "t1")
}

func (s *TaskServiceSuite) TestDownload_ManagedCopyRejectsBucketMismatch() {
	f := s.newDownloadFixture(managedScheduledTask("platform-bkt"), exportTask("t1", ""))
	s.setFileURL(f, "t1", "s3://other-bkt/"+f.prefix+"sched_1/run.csv")
	s.requireRejected(f, "t1")
}

func (s *TaskServiceSuite) TestDownload_ConnectionPathUnchanged() {
	t := s.T()
	st := &scheduledtask.ScheduledTask{
		ID:           "sched_1",
		ConnectionID: "conn_1",
		JobConfig:    &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "cust-bkt", Region: "us-east-1"}},
	}
	f := s.newDownloadFixture(st, exportTask("t1", "s3://cust-bkt/some/run.csv"))

	url, err := f.svc.GenerateDownloadURL(f.ctx, "t1")
	require.NoError(t, err)
	require.Equal(t, "https://cust-bkt.store.test/some/run.csv", url)
}

func (s *TaskServiceSuite) TestDownload_ConnectionTaskPlatformBucketRouting() {
	cases := []struct {
		name         string
		scheme       string
		key          func(prefix string) string
		wantPlatform int
		wantConn     int
		wantErr      bool
	}{
		{name: "legacy managed key stays on connection", key: func(string) string { return "tenant/env/run.csv" }, wantConn: 1},
		{name: "hosted run key after switching connection", key: func(p string) string { return p + "sched_1/run.csv" }, wantPlatform: 1},
		{name: "provider mismatch stays on connection", scheme: "gs", key: func(p string) string { return p + "sched_1/run.csv" }, wantConn: 1, wantErr: true},
	}
	for _, tt := range cases {
		s.Run(tt.name, func() {
			id := "t_" + strings.ReplaceAll(tt.name, " ", "_")
			scheme := tt.scheme
			if scheme == "" {
				scheme = "s3"
			}
			st := &scheduledtask.ScheduledTask{
				ID:           "sched_1",
				ConnectionID: "conn_1",
				JobConfig:    &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "cust-bkt", Region: "us-east-1"}},
			}
			f := s.newDownloadFixture(st, exportTask(id, ""))
			f.resolver.platformBkt = "platform-bkt"
			s.setFileURL(f, id, scheme+"://platform-bkt/"+tt.key(f.prefix))

			_, err := f.svc.GenerateDownloadURL(f.ctx, id)
			if tt.wantErr {
				s.Require().Error(err)
			} else {
				s.Require().NoError(err)
			}
			s.Require().Equal(tt.wantPlatform, f.resolver.platformCall)
			s.Require().Equal(tt.wantConn, f.resolver.connCall)
		})
	}
}

func (s *TaskServiceSuite) TestDownload_ManagedCopyRejectsNonExportAndMissingJobConfig() {
	cases := map[string]func(*scheduledtask.ScheduledTask, *task.Task){
		"import task":   func(_ *scheduledtask.ScheduledTask, tk *task.Task) { tk.TaskType = types.TaskTypeImport },
		"no job config": func(st *scheduledtask.ScheduledTask, _ *task.Task) { st.JobConfig = nil },
	}
	for name, mutate := range cases {
		s.Run(name, func() {
			id := "t_" + strings.ReplaceAll(name, " ", "_")
			st := managedScheduledTask("platform-bkt")
			tk := exportTask(id, "")
			mutate(st, tk)
			f := s.newDownloadFixture(st, tk)
			s.setFileURL(f, id, "s3://platform-bkt/"+f.prefix+"sched_1/run.csv")
			s.requireRejected(f, id)
		})
	}
}

func (s *TaskServiceSuite) TestDownload_ManagedCopyStorageFailures() {
	boom := errors.New("boom")
	cases := []struct {
		name        string
		platformErr error
		presignErr  error
	}{
		{name: "platform storage unavailable", platformErr: boom},
		{name: "presign fails", presignErr: boom},
	}
	for _, tt := range cases {
		s.Run(tt.name, func() {
			id := "t_" + strings.ReplaceAll(tt.name, " ", "_")
			f := s.newDownloadFixture(managedScheduledTask("platform-bkt"), exportTask(id, ""))
			s.setFileURL(f, id, "s3://platform-bkt/"+f.prefix+"sched_1/run.csv")
			f.resolver.platformErr = tt.platformErr
			f.resolver.platform.(*downloadStore).presignErr = tt.presignErr

			url, err := f.svc.GenerateDownloadURL(f.ctx, id)
			s.Require().Empty(url)
			s.Require().True(ierr.IsInternal(err), "got %v", err)
			s.Require().ErrorIs(err, boom)
		})
	}
}

func (s *TaskServiceSuite) downloadAs(entity types.ScheduledTaskEntityType, roles ...string) (string, error, *downloadFixture) {
	st := managedScheduledTask("platform-bkt")
	st.EntityType = entity
	f := s.newDownloadFixture(st, exportTask("t1", ""))
	s.setFileURL(f, "t1", "s3://platform-bkt/"+f.prefix+"sched_1/run.csv")
	f.svc.(*taskService).RBAC = testRBAC(s.T())
	url, err := f.svc.GenerateDownloadURL(withRoles(f.ctx, roles...), "t1")
	return url, err, f
}

func (s *TaskServiceSuite) TestDownload_ReportNeedsAnalyticsRead() {
	_, err, f := s.downloadAs(types.ScheduledTaskEntityTypeReport, roleWithoutAnalytics)
	s.Require().Error(err)
	s.Require().True(ierr.IsPermissionDenied(err), "got %v", err)
	s.Require().Equal(0, f.resolver.platformCall)
}

func (s *TaskServiceSuite) TestDownload_ReportAllowedWithAnalyticsRead() {
	_, err, _ := s.downloadAs(types.ScheduledTaskEntityTypeReport, roleWithAnalytics)
	s.Require().NoError(err)
}

func (s *TaskServiceSuite) TestDownload_EventsExportUnaffectedByAnalyticsRead() {
	_, err, _ := s.downloadAs(types.ScheduledTaskEntityTypeEvents, roleWithoutAnalytics)
	s.Require().NoError(err)
}

func (s *TaskServiceSuite) requireExpired(f *downloadFixture) {
	_, err := f.svc.GenerateDownloadURL(f.ctx, "t1")
	s.Require().Error(err)
	s.Require().True(ierr.IsNotFound(err), "got %v", err)
	s.Require().Contains(err.Error(), "expired or was removed")
}

func (s *TaskServiceSuite) TestDownload_ManagedCopyMissingObjectExpired() {
	f := s.newDownloadFixture(managedScheduledTask("platform-bkt"), exportTask("t1", ""))
	s.setFileURL(f, "t1", "s3://platform-bkt/"+f.prefix+"sched_1/run.csv")
	f.resolver.platform.(*downloadStore).missing = true
	s.requireExpired(f)
}

func (s *TaskServiceSuite) TestDownload_ConnectionMissingObjectExpired() {
	st := &scheduledtask.ScheduledTask{
		ID:           "sched_1",
		ConnectionID: "conn_1",
		JobConfig:    &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "cust-bkt", Region: "us-east-1"}},
	}
	f := s.newDownloadFixture(st, exportTask("t1", "s3://cust-bkt/some/run.csv"))
	f.resolver.conn.(*downloadStore).missing = true
	s.requireExpired(f)
}

func (s *TaskServiceSuite) TestDownload_ConnectionExistsErrorPresigns() {
	st := &scheduledtask.ScheduledTask{
		ID:           "sched_1",
		ConnectionID: "conn_1",
		JobConfig:    &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "cust-bkt", Region: "us-east-1"}},
	}
	f := s.newDownloadFixture(st, exportTask("t1", "s3://cust-bkt/some/run.csv"))
	f.resolver.conn.(*downloadStore).existsErr = errors.New("403")
	url, err := f.svc.GenerateDownloadURL(f.ctx, "t1")
	s.Require().NoError(err)
	s.Require().Equal("https://cust-bkt.store.test/some/run.csv", url)
}

func (s *TaskServiceSuite) TestDownload_ExistsErrorPropagates() {
	f := s.newDownloadFixture(managedScheduledTask("platform-bkt"), exportTask("t1", ""))
	s.setFileURL(f, "t1", "s3://platform-bkt/"+f.prefix+"sched_1/run.csv")
	f.resolver.platform.(*downloadStore).existsErr = errors.New("boom")
	_, err := f.svc.GenerateDownloadURL(f.ctx, "t1")
	s.Require().Error(err)
	s.Require().False(ierr.IsNotFound(err))
}

func snapshotDelivery(connID, key, status, region string) types.ExportDelivery {
	return scheduledtask.NewDestinationDelivery(types.ExportDestination{
		ConnectionID:  connID,
		ExportStorage: types.ExportStorage{Provider: types.SecretProviderS3, Bucket: "bkt-" + connID, Region: region, EndpointURL: "https://r2.example"},
	}, key, status, "", time.Now())
}

func (s *TaskServiceSuite) snapshotFixture(id string, gone map[string]bool, deliveries ...types.ExportDelivery) *downloadFixture {
	st := &scheduledtask.ScheduledTask{
		ID:           "sched_1",
		ConnectionID: "conn_current",
		JobConfig:    &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "current-bkt", Region: "us-east-1"}},
	}
	tk := exportTask(id, "s3://bkt-conn_1/a/run.csv")
	tk.Metadata = map[string]interface{}{task.MetadataKeyDeliveries: deliveries}
	f := s.newDownloadFixture(st, tk)
	f.svc.(*taskService).ConnectionRepo = &stubConnectionRepo{gone: gone}
	return f
}

func (s *TaskServiceSuite) TestGenerateDownloadURL_UsesDeliverySnapshot() {
	f := s.snapshotFixture("t1", nil,
		snapshotDelivery("conn_1", "a/run.csv", types.ExportDeliveryStatusFailed, "us-east-1"),
		snapshotDelivery("conn_2", "b/run.csv", types.ExportDeliveryStatusDelivered, "eu-west-1"),
	)

	url, err := f.svc.GenerateDownloadURL(f.ctx, "t1")
	s.Require().NoError(err)
	s.Require().Equal("https://cust-bkt.store.test/b/run.csv", url)
	s.Require().Equal([]string{"conn_2"}, f.resolver.connIDs)
	s.Require().Equal("eu-west-1", f.resolver.cfgs[0].Region)
	s.Require().Equal("https://r2.example", f.resolver.cfgs[0].EndpointURL)
	s.Require().Equal("bkt-conn_2", f.resolver.cfgs[0].Bucket)
}

func (s *TaskServiceSuite) TestGenerateDownloadURL_SnapshotIgnoresInvalidCurrentConfig() {
	f := s.snapshotFixture("t4", nil,
		snapshotDelivery("conn_2", "b/run.csv", types.ExportDeliveryStatusDelivered, "eu-west-1"),
	)
	f.svc.(*taskService).ScheduledTaskRepo.(*stubScheduledTaskRepo).st.JobConfig = &types.S3JobConfig{}

	url, err := f.svc.GenerateDownloadURL(f.ctx, "t4")
	s.Require().NoError(err)
	s.Require().Equal("https://cust-bkt.store.test/b/run.csv", url)
}

func (s *TaskServiceSuite) TestGenerateDownloadURL_SnapshotConnectionGone() {
	d1 := snapshotDelivery("conn_1", "a/run.csv", types.ExportDeliveryStatusDelivered, "us-east-1")
	d2 := snapshotDelivery("conn_2", "b/run.csv", types.ExportDeliveryStatusDelivered, "eu-west-1")

	f := s.snapshotFixture("t2", map[string]bool{"conn_1": true}, d1, d2)
	url, err := f.svc.GenerateDownloadURL(f.ctx, "t2")
	s.Require().NoError(err)
	s.Require().Equal("https://cust-bkt.store.test/b/run.csv", url)
	s.Require().Equal([]string{"conn_2"}, f.resolver.connIDs)

	f = s.snapshotFixture("t3", map[string]bool{"conn_1": true, "conn_2": true}, d1, d2)
	_, err = f.svc.GenerateDownloadURL(f.ctx, "t3")
	s.Require().Error(err)
	s.Require().True(ierr.IsNotFound(err), "got %v", err)
	s.Require().Contains(err.Error(), "expired or was removed")
	s.Require().Equal(0, f.resolver.connCall)
}

func (s *TaskServiceSuite) TestGenerateDownloadURL_SnapshotBeatsCurrentHostedMode() {
	f := s.snapshotFixture("t4", nil,
		snapshotDelivery("conn_1", "a/run.csv", types.ExportDeliveryStatusDelivered, "us-east-1"),
	)
	st := managedScheduledTask("platform-bkt")
	f.svc.(*taskService).ScheduledTaskRepo = &stubScheduledTaskRepo{st: st}

	url, err := f.svc.GenerateDownloadURL(f.ctx, "t4")
	s.Require().NoError(err)
	s.Require().Equal("https://cust-bkt.store.test/a/run.csv", url)
	s.Require().Equal([]string{"conn_1"}, f.resolver.connIDs)
}

func (s *TaskServiceSuite) TestDownload_HostedRunAfterSwitchToCustomerConnection() {
	st := &scheduledtask.ScheduledTask{
		ID:           "sched_1",
		ConnectionID: "conn_1",
		JobConfig:    &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "cust-bkt", Region: "us-east-1"}},
	}
	f := s.newDownloadFixture(st, exportTask("t5", ""))
	f.resolver.platformBkt = "platform-bkt"
	s.setFileURL(f, "t5", "s3://platform-bkt/"+f.prefix+"sched_1/run.csv")

	url, err := f.svc.GenerateDownloadURL(f.ctx, "t5")
	s.Require().NoError(err)
	s.Require().Equal("https://platform-bkt.store.test/"+f.prefix+"sched_1/run.csv", url)
}

func (s *TaskServiceSuite) TestGenerateDownloadURL_ManagedSnapshotContainment() {
	cases := map[string]struct {
		key     string
		bucket  string
		wantErr bool
	}{
		"inside tenant scope": {key: "", bucket: "platform-bkt"},
		"other tenant":        {key: "exports/other/env/sched_1/run.csv", bucket: "platform-bkt", wantErr: true},
		"other bucket":        {key: "", bucket: "cust-bkt", wantErr: true},
	}
	for name, tc := range cases {
		s.Run(name, func() {
			id := "t_" + strings.ReplaceAll(name, " ", "_")
			st := managedScheduledTask("platform-bkt")
			prefix := "exports/" + types.GetTenantID(s.GetContext()) + "/env_test/"
			key := tc.key
			if key == "" {
				key = prefix + "sched_1/run.csv"
			}
			d := scheduledtask.NewDestinationDelivery(types.ExportDestination{
				ConnectionID: "conn_1", ExportStorage: types.ExportStorage{Provider: types.SecretProviderS3, Bucket: tc.bucket, KeyPrefix: path.Dir(key)},
			}, key, types.ExportDeliveryStatusDelivered, "", time.Now())
			tk := exportTask(id, "s3://"+tc.bucket+"/"+key)
			tk.Metadata = map[string]interface{}{task.MetadataKeyDeliveries: []types.ExportDelivery{d}}
			f := s.newDownloadFixture(st, tk)
			f.svc.(*taskService).ConnectionRepo = &stubConnectionRepo{managed: map[string]bool{"conn_1": true}}

			_, err := f.svc.GenerateDownloadURL(f.ctx, id)
			if tc.wantErr {
				s.Require().Error(err)
				s.Require().True(ierr.IsValidation(err), "got %v", err)
				s.Require().Equal(0, f.resolver.connCall)
				return
			}
			s.Require().NoError(err)
		})
	}
}
