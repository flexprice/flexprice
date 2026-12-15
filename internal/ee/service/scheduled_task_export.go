package service

import (
	"context"
	"reflect"
	"slices"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/scheduledtask"
	syncExport "github.com/flexprice/flexprice/internal/ee/service/sync/export"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/storage"
	"github.com/flexprice/flexprice/internal/types"
)

const runNowRollbackTimeout = 10 * time.Second

// managedJobConfig builds the job config of a Flexprice-managed connection.
func (s *scheduledTaskService) managedJobConfig(ctx context.Context, conn *connection.Connection, req dto.CreateScheduledTaskRequest) (*types.S3JobConfig, error) {
	var (
		jobConfig *types.S3JobConfig
		err       error
	)
	switch conn.ProviderType {
	case types.SecretProviderGCS:
		jobConfig, err = s.managedGCSJobConfig(ctx, conn, req)
	case types.SecretProviderS3:
		jobConfig, err = s.managedS3JobConfig(ctx, conn, req)
	default:
		return nil, ierr.NewError("unsupported managed storage provider").
			WithHint("Choose a Flexprice-managed S3 or GCS connection").
			Mark(ierr.ErrValidation)
	}
	if err != nil {
		return nil, err
	}

	_, _, err = syncExport.ResolveDestinationStorage(ctx, s.storageResolver, s.config, conn, jobConfig)
	if err != nil {
		s.logger.Error(ctx, "export storage is not resolvable for scheduled task",
			"error", err, "connection_id", conn.ID)
		return nil, err
	}

	return jobConfig, nil
}

func (s *scheduledTaskService) managedGCSJobConfig(ctx context.Context, conn *connection.Connection, req dto.CreateScheduledTaskRequest) (*types.S3JobConfig, error) {
	tenantID := types.GetTenantID(ctx)
	envID := types.GetEnvironmentID(ctx)

	s.logger.Info(ctx, "handling flexprice-managed GCS connection for scheduled task",
		"connection_id", req.ConnectionID,
		"tenant_id", tenantID)

	if req.JobConfig == nil {
		return nil, ierr.NewError("job config is required for flexprice-managed GCS").
			WithHint("Storage job configuration must be provided").
			Mark(ierr.ErrValidation)
	}

	if err := req.JobConfig.Compression.Validate(); err != nil {
		return nil, err
	}

	if err := s.config.FlexpriceGCSExports.Validate(); err != nil {
		return nil, err
	}

	bucket := conn.SyncConfig.Storage.Bucket
	if bucket == "" {
		bucket = s.config.FlexpriceGCSExports.Bucket
	}

	jobConfig := &types.S3JobConfig{
		ExportStorage:        types.ExportStorage{Provider: types.SecretProviderGCS, Bucket: bucket, KeyPrefix: conn.SyncConfig.Storage.KeyPrefix},
		Compression:          req.JobConfig.Compression,
		ExportMetadataFields: req.JobConfig.ExportMetadataFields,
	}
	if jobConfig.Compression == "" {
		jobConfig.Compression = types.S3CompressionTypeNone
	}

	if err := jobConfig.ExportMetadataFields.ValidateAndDefault(req.EntityType); err != nil {
		return nil, err
	}

	s.logger.Info(ctx, "populated job config for flexprice-managed GCS",
		"bucket", jobConfig.Bucket,
		"key_prefix", jobConfig.KeyPrefix,
		"tenant_id", tenantID,
		"environment_id", envID,
		"compression", jobConfig.Compression)
	return jobConfig, nil
}

func (s *scheduledTaskService) managedS3JobConfig(ctx context.Context, conn *connection.Connection, req dto.CreateScheduledTaskRequest) (*types.S3JobConfig, error) {
	tenantID := types.GetTenantID(ctx)
	envID := types.GetEnvironmentID(ctx)

	s.logger.Info(ctx, "handling flexprice-managed S3 connection for scheduled task",
		"connection_id", req.ConnectionID,
		"tenant_id", tenantID)

	if req.JobConfig == nil {
		return nil, ierr.NewError("job config is required for flexprice-managed S3").
			WithHint("S3 job configuration must be provided").
			Mark(ierr.ErrValidation)
	}

	if err := req.JobConfig.ValidateForFlexpriceManaged(); err != nil {
		s.logger.Error(ctx, "invalid job config for flexprice-managed S3", "error", err)
		return nil, err
	}

	bucket := conn.SyncConfig.Storage.Bucket
	if bucket == "" {
		bucket = s.config.FlexpriceS3Exports.Bucket
	}
	region := conn.SyncConfig.Storage.Region
	if region == "" {
		region = s.config.FlexpriceS3Exports.Region
	}

	jobConfig := &types.S3JobConfig{
		ExportStorage:        types.ExportStorage{Bucket: bucket, Region: region, KeyPrefix: conn.SyncConfig.Storage.KeyPrefix, Encryption: req.JobConfig.Encryption},
		Compression:          req.JobConfig.Compression,
		ExportMetadataFields: req.JobConfig.ExportMetadataFields,
	}

	if jobConfig.Compression == "" {
		jobConfig.Compression = types.S3CompressionTypeNone
	}
	if jobConfig.Encryption == "" {
		jobConfig.Encryption = types.S3EncryptionTypeAES256
	}

	s.logger.Info(ctx, "populated job config for flexprice-managed S3",
		"bucket", jobConfig.Bucket,
		"region", jobConfig.Region,
		"key_prefix", jobConfig.KeyPrefix,
		"tenant_id", tenantID,
		"environment_id", envID,
		"compression", jobConfig.Compression,
		"encryption", jobConfig.Encryption)

	if err := jobConfig.Validate(); err != nil {
		s.logger.Error(ctx, "invalid populated job config for flexprice-managed S3", "error", err)
		return nil, err
	}
	if err := jobConfig.ExportMetadataFields.ValidateAndDefault(req.EntityType); err != nil {
		return nil, err
	}
	return jobConfig, nil
}

// loadConnection fetches a connection or reports it missing.
func (s *scheduledTaskService) loadConnection(ctx context.Context, id string) (*connection.Connection, error) {
	conn, err := s.connectionRepo.Get(ctx, id)
	if err != nil {
		s.logger.Error(ctx, "failed to get connection", "connection_id", id, "error", err)
		return nil, ierr.WithError(err).
			WithHint("Connection not found").
			Mark(ierr.ErrNotFound)
	}
	return conn, nil
}

// probeExportStorage checks bucket access.
func (s *scheduledTaskService) probeExportStorage(ctx context.Context, connectionID string, jobConfig *types.S3JobConfig, entitySegment string, exportStorage storage.Storage) error {
	probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := exportStorage.ValidateConnection(probeCtx); err != nil {
		s.logger.Error(ctx, "export bucket is not reachable with the connection's credentials",
			"connection_id", connectionID,
			"bucket", jobConfig.Bucket,
			"region", jobConfig.Region,
			"error", err)
		return err
	}

	markerKey := storage.ObjectKey(jobConfig.KeyPrefix, entitySegment, "flexprice-write-check", "txt", false)
	if err := exportStorage.ValidateWrite(probeCtx, markerKey); err != nil {
		s.logger.Error(ctx, "export bucket is not writable with the connection's credentials",
			"connection_id", connectionID,
			"bucket", jobConfig.Bucket,
			"key", markerKey,
			"error", err)
		return err
	}
	return nil
}

// flexpriceJobConfig targets the Flexprice bucket.
func (s *scheduledTaskService) flexpriceJobConfig(ctx context.Context, entityType types.ScheduledTaskEntityType, file *types.S3JobConfig, taskID string) (*types.S3JobConfig, error) {
	store, err := s.storageResolver.ForPlatform(ctx, storage.PurposeExport)
	if err != nil {
		return nil, err
	}

	jobConfig := &types.S3JobConfig{
		ExportStorage: types.ExportStorage{KeyPrefix: storage.ManagedExportPrefix(types.GetTenantID(ctx), types.GetEnvironmentID(ctx)) + taskID},
	}
	if file != nil {
		jobConfig.Compression = file.Compression
		jobConfig.ExportMetadataFields = file.ExportMetadataFields
	}
	if jobConfig.Compression == "" {
		jobConfig.Compression = types.S3CompressionTypeNone
	}

	switch store.Provider() {
	case storage.ProviderGCS:
		if err := s.config.FlexpriceGCSExports.Validate(); err != nil {
			return nil, err
		}
		jobConfig.Provider = types.SecretProviderGCS
		jobConfig.Bucket = s.config.FlexpriceGCSExports.Bucket
	default:
		jobConfig.Provider = types.SecretProviderS3
		jobConfig.Bucket = s.config.FlexpriceS3Exports.Bucket
		jobConfig.Region = s.config.FlexpriceS3Exports.Region
		if err := jobConfig.Validate(); err != nil {
			return nil, err
		}
	}

	if err := jobConfig.ExportMetadataFields.ValidateAndDefault(entityType); err != nil {
		return nil, err
	}
	return jobConfig, nil
}

// createStorage resolves job config and destinations.
func (s *scheduledTaskService) createStorage(ctx context.Context, req dto.CreateScheduledTaskRequest, taskID string) (*types.S3JobConfig, []types.ExportDestination, error) {
	dests := req.Destinations
	if len(dests) == 0 && req.ConnectionID != "" {
		conn, err := s.loadConnection(ctx, req.ConnectionID)
		if err != nil {
			return nil, nil, err
		}
		if conn.IsFlexpriceManagedStorage() {
			jobConfig, err := s.managedJobConfig(ctx, conn, req)
			return jobConfig, nil, err
		}
		dests = []types.ExportDestination{scheduledtask.DestinationFromJobConfig(req.ConnectionID, req.JobConfig, conn.ProviderType)}
	}

	if len(dests) == 0 {
		jobConfig, err := s.flexpriceJobConfig(ctx, req.EntityType, req.JobConfig, taskID)
		return jobConfig, nil, err
	}

	file := &types.S3JobConfig{}
	if req.JobConfig != nil {
		file.Compression = req.JobConfig.Compression
		file.ExportMetadataFields = req.JobConfig.ExportMetadataFields
	}
	if file.Compression == "" {
		file.Compression = types.S3CompressionTypeNone
	}
	if err := file.Compression.Validate(); err != nil {
		return nil, nil, err
	}
	if err := file.ExportMetadataFields.ValidateAndDefault(req.EntityType); err != nil {
		return nil, nil, err
	}

	resolved, err := s.resolveDestinations(ctx, req.EntityType, dests, nil)
	if err != nil {
		return nil, nil, err
	}
	return file, resolved, nil
}

// resolveDestinations validates and probes new destinations.
func (s *scheduledTaskService) resolveDestinations(ctx context.Context, entityType types.ScheduledTaskEntityType, dests []types.ExportDestination, previous []types.ExportDestination) ([]types.ExportDestination, error) {
	if err := scheduledtask.ValidateDestinations(dests); err != nil {
		return nil, err
	}

	if len(dests) > 1 && !s.config.Exports.MultiDestinationEnabled {
		return nil, ierr.NewError("multiple destinations are not enabled").
			WithHint("An export can have one destination for now.").
			Mark(ierr.ErrValidation)
	}

	resolved := make([]types.ExportDestination, 0, len(dests))
	connsByID := make(map[string]*connection.Connection, len(dests))
	for _, dest := range dests {
		conn, err := s.loadConnection(ctx, dest.ConnectionID)
		if err != nil {
			return nil, err
		}
		if err := checkExportDestination(conn); err != nil {
			return nil, err
		}

		cfg := dest.JobConfig(nil)
		cfg.Provider = conn.ProviderType
		if err := cfg.Validate(); err != nil {
			return nil, err
		}

		connsByID[dest.ConnectionID] = conn
		resolved = append(resolved, scheduledtask.DestinationFromJobConfig(dest.ConnectionID, cfg, conn.ProviderType))
	}

	for _, dest := range resolved {
		if slices.Contains(previous, dest) {
			continue
		}

		cfg := dest.JobConfig(nil)
		scopedCtx, exportStorage, err := syncExport.ResolveDestinationStorage(ctx, s.storageResolver, s.config, connsByID[dest.ConnectionID], cfg)
		if err != nil {
			s.logger.Error(ctx, "export storage is not resolvable for destination",
				"error", err, "connection_id", dest.ConnectionID)
			return nil, err
		}
		if err := s.probeExportStorage(scopedCtx, dest.ConnectionID, cfg, string(entityType), exportStorage); err != nil {
			return nil, err
		}
	}
	return resolved, nil
}

// updateExportSettings applies editable settings.
func (s *scheduledTaskService) updateExportSettings(ctx context.Context, task *scheduledtask.ScheduledTask, req dto.UpdateScheduledTaskRequest) error {
	if req.Schedule != nil {
		if err := scheduledtask.ValidateExportSchedule(task.Interval, req.Schedule, clock.Now()); err != nil {
			return err
		}
		if err := s.checkTimezoneChange(ctx, task, req.Schedule); err != nil {
			return err
		}
	}

	if req.EmailConfig != nil {
		if err := s.validateRecipients(ctx, task.Interval, req.EmailConfig); err != nil {
			return err
		}
	}

	var destinations []types.ExportDestination
	var flexprice *types.S3JobConfig
	if req.Destinations != nil {
		var err error
		destinations, err = s.resolveDestinations(ctx, task.EntityType, *req.Destinations, task.ResolvedDestinations())
		if err != nil {
			return err
		}
		if len(destinations) == 0 {
			flexprice, err = s.flexpriceJobConfig(ctx, task.EntityType, task.JobConfig, task.ID)
			if err != nil {
				return err
			}
		}
	}

	previous := *task
	scheduleChanged := req.Schedule != nil && !reflect.DeepEqual(task.Schedule, req.Schedule)
	if req.Name != nil {
		task.Name = *req.Name
	}
	if scheduleChanged {
		task.Schedule = req.Schedule
	}
	if req.EmailConfig != nil {
		task.EmailConfig = emailConfigOrNil(req.EmailConfig)
	}
	if req.Destinations != nil {
		task.SetDestinations(destinations, flexprice)
	}
	task.UpdatedBy = types.GetUserID(ctx)

	synced := false
	if scheduleChanged && s.scheduler != nil && task.UsesTemporal() {
		var err error
		if synced, err = s.scheduler.UpdateSpec(ctx, task); err != nil {
			return err
		}
	}

	if err := s.repo.UpdateSettings(ctx, task); err != nil {
		s.logger.Error(ctx, "failed to update scheduled task settings", "id", task.ID, "error", err)
		if synced {
			// Restore committed schedule; concurrent winner wins.
			restore := &previous
			if current, getErr := s.repo.Get(types.WithForceWriter(ctx), task.ID); getErr == nil {
				restore = current
			}
			if _, revertErr := s.scheduler.UpdateSpec(ctx, restore); revertErr != nil {
				s.logger.Error(ctx, "failed to revert temporal schedule spec", "id", task.ID, "error", revertErr)
			}
		}
		if ierr.IsVersionConflict(err) {
			return err
		}
		return ierr.WithError(err).
			WithHint("Failed to update scheduled task").
			Mark(ierr.ErrDatabase)
	}
	return nil
}

// checkTimezoneChange blocks moving window edges after a completed run.
func (s *scheduledTaskService) checkTimezoneChange(ctx context.Context, task *scheduledtask.ScheduledTask, next *types.ExportSchedule) error {
	current := "UTC"
	if task.Schedule != nil {
		current = task.Schedule.Timezone
	}
	if next.Timezone == current {
		return nil
	}

	completed := types.TaskStatusCompleted
	runs, err := s.taskRepo.Count(ctx, &types.TaskFilter{ScheduledTaskID: task.ID, TaskStatus: &completed})
	if err != nil {
		return err
	}
	if runs > 0 {
		return ierr.NewError("timezone cannot change after an export has run").
			WithHint("Create a new export to use a different timezone.").
			WithReportableDetails(map[string]interface{}{
				"task_id":  task.ID,
				"timezone": current,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}
