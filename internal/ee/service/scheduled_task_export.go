package service

import (
	"context"
	"github.com/flexprice/flexprice/internal/clock"
	"reflect"
	"slices"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/scheduledtask"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/storage"
	"github.com/flexprice/flexprice/internal/types"
)

const runNowRollbackTimeout = 10 * time.Second

// connectionJobConfig validates connection-backed job config.
func (s *scheduledTaskService) connectionJobConfig(ctx context.Context, req dto.CreateScheduledTaskRequest) (jobConfig *types.S3JobConfig, managed bool, err error) {
	tenantID := types.GetTenantID(ctx)
	envID := types.GetEnvironmentID(ctx)

	conn, err := s.connectionRepo.Get(ctx, req.ConnectionID)
	if err != nil {
		s.logger.Error(ctx, "failed to get connection", "connection_id", req.ConnectionID, "error", err)
		return nil, false, ierr.WithError(err).
			WithHint("Connection not found").
			Mark(ierr.ErrNotFound)
	}

	jobConfig = req.JobConfig
	isManaged := conn.SyncConfig != nil && conn.SyncConfig.Storage != nil && conn.SyncConfig.Storage.IsFlexpriceManaged

	if conn.ProviderType == types.SecretProviderGCS && isManaged {
		s.logger.Info(ctx, "handling flexprice-managed GCS connection for scheduled task",
			"connection_id", req.ConnectionID,
			"tenant_id", tenantID)

		if req.JobConfig == nil {
			return nil, false, ierr.NewError("job config is required for flexprice-managed GCS").
				WithHint("Storage job configuration must be provided").
				Mark(ierr.ErrValidation)
		}

		if err := req.JobConfig.Compression.Validate(); err != nil {
			return nil, false, err
		}

		if err := s.config.FlexpriceGCSExports.Validate(); err != nil {
			return nil, false, err
		}

		jobConfig = &types.S3JobConfig{
			Provider:             types.SecretProviderGCS,
			Bucket:               s.config.FlexpriceGCSExports.Bucket,
			KeyPrefix:            conn.SyncConfig.Storage.KeyPrefix,
			Compression:          req.JobConfig.Compression,
			ExportMetadataFields: req.JobConfig.ExportMetadataFields,
		}
		if jobConfig.Compression == "" {
			jobConfig.Compression = types.S3CompressionTypeNone
		}

		if err := jobConfig.ExportMetadataFields.ValidateAndDefault(req.EntityType); err != nil {
			return nil, false, err
		}

		s.logger.Info(ctx, "populated job config for flexprice-managed GCS",
			"bucket", jobConfig.Bucket,
			"key_prefix", jobConfig.KeyPrefix,
			"tenant_id", tenantID,
			"environment_id", envID,
			"compression", jobConfig.Compression)
	} else if conn.ProviderType == types.SecretProviderS3 && isManaged {
		s.logger.Info(ctx, "handling flexprice-managed S3 connection for scheduled task",
			"connection_id", req.ConnectionID,
			"tenant_id", tenantID)

		if req.JobConfig == nil {
			return nil, false, ierr.NewError("job config is required for flexprice-managed S3").
				WithHint("S3 job configuration must be provided").
				Mark(ierr.ErrValidation)
		}

		if err := req.JobConfig.ValidateForFlexpriceManaged(); err != nil {
			s.logger.Error(ctx, "invalid job config for flexprice-managed S3", "error", err)
			return nil, false, err
		}

		jobConfig = &types.S3JobConfig{
			Bucket:               s.config.FlexpriceS3Exports.Bucket,
			Region:               s.config.FlexpriceS3Exports.Region,
			KeyPrefix:            conn.SyncConfig.Storage.KeyPrefix,
			Compression:          req.JobConfig.Compression,
			Encryption:           req.JobConfig.Encryption,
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
			return nil, false, err
		}
		if err := jobConfig.ExportMetadataFields.ValidateAndDefault(req.EntityType); err != nil {
			return nil, false, err
		}
	} else {
		if conn.ProviderType == types.SecretProviderGCS {
			return nil, false, ierr.NewError("custom GCS storage is not supported").
				WithHint("Only Flexprice-managed GCS storage is supported").
				Mark(ierr.ErrValidation)
		}
		if req.JobConfig != nil {
			req.JobConfig.Provider = conn.ProviderType
		}
		if err := req.JobConfig.Validate(); err != nil {
			s.logger.Error(ctx, "invalid job config for custom S3 connection", "error", err)
			return nil, false, err
		}
		if err := req.JobConfig.ExportMetadataFields.ValidateAndDefault(req.EntityType); err != nil {
			return nil, false, err
		}
		jobConfig = req.JobConfig
	}

	scopedCtx := connection.WithOwner(ctx, conn)

	exportStorage, err := s.storageResolver.ForConnectionExport(scopedCtx, req.ConnectionID, jobConfig)
	if err != nil {
		s.logger.Error(ctx, "export storage is not resolvable for scheduled task",
			"error", err, "connection_id", req.ConnectionID)
		return nil, false, err
	}

	if !isManaged {
		if err := s.probeExportStorage(scopedCtx, req.ConnectionID, jobConfig, string(req.EntityType), exportStorage); err != nil {
			return nil, false, err
		}
	}

	return jobConfig, isManaged, nil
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
		KeyPrefix: storage.ManagedExportPrefix(types.GetTenantID(ctx), types.GetEnvironmentID(ctx)) + taskID,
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
	if len(req.Destinations) > 0 {
		file := &types.S3JobConfig{}
		if req.JobConfig != nil {
			file.Compression = req.JobConfig.Compression
			file.ExportMetadataFields = req.JobConfig.ExportMetadataFields
		}
		if file.Compression == "" {
			file.Compression = types.S3CompressionTypeNone
		}
		if err := file.ExportMetadataFields.ValidateAndDefault(req.EntityType); err != nil {
			return nil, nil, err
		}

		dests, err := s.resolveDestinations(ctx, req.EntityType, req.Destinations, nil)
		if err != nil {
			return nil, nil, err
		}
		return file, dests, nil
	}

	if req.ConnectionID == "" {
		jobConfig, err := s.flexpriceJobConfig(ctx, req.EntityType, req.JobConfig, taskID)
		return jobConfig, nil, err
	}

	jobConfig, managed, err := s.connectionJobConfig(ctx, req)
	if err != nil || managed {
		return jobConfig, nil, err
	}
	return jobConfig, []types.ExportDestination{types.DestinationFromJobConfig(req.ConnectionID, jobConfig, jobConfig.Provider)}, nil
}

// resolveDestinations validates and probes new destinations.
func (s *scheduledTaskService) resolveDestinations(ctx context.Context, entityType types.ScheduledTaskEntityType, dests []types.ExportDestination, previous []types.ExportDestination) ([]types.ExportDestination, error) {
	if len(dests) > types.MaxExportDestinations {
		return nil, ierr.NewError("too many destinations").
			WithHintf("An export can have at most %d destinations.", types.MaxExportDestinations).
			Mark(ierr.ErrValidation)
	}

	if len(dests) > 1 && !s.config.Exports.MultiDestinationEnabled {
		return nil, ierr.NewError("multiple destinations are not enabled").
			WithHint("An export can have one destination for now.").
			Mark(ierr.ErrValidation)
	}

	resolved := make([]types.ExportDestination, 0, len(dests))
	connsByID := make(map[string]*connection.Connection, len(dests))
	for _, dest := range dests {
		conn, err := s.connectionRepo.Get(ctx, dest.ConnectionID)
		if err != nil {
			s.logger.Error(ctx, "failed to get connection", "connection_id", dest.ConnectionID, "error", err)
			return nil, ierr.WithError(err).
				WithHint("Connection not found").
				Mark(ierr.ErrNotFound)
		}
		if conn.Status != types.StatusPublished {
			return nil, ierr.NewError("connection is not active").
				WithHint("Choose a published storage connection").
				WithReportableDetails(map[string]interface{}{"connection_id": dest.ConnectionID}).
				Mark(ierr.ErrValidation)
		}
		if conn.SyncConfig != nil && conn.SyncConfig.Storage != nil && conn.SyncConfig.Storage.IsFlexpriceManaged {
			return nil, ierr.NewError("Flexprice-managed storage cannot be a destination").
				WithHint("Remove destinations to export to Flexprice storage.").
				WithReportableDetails(map[string]interface{}{"connection_id": dest.ConnectionID}).
				Mark(ierr.ErrValidation)
		}
		if conn.ProviderType == types.SecretProviderGCS {
			return nil, ierr.NewError("custom GCS storage is not supported").
				WithHint("Only Flexprice-managed GCS storage is supported").
				Mark(ierr.ErrValidation)
		}
		if conn.ProviderType != types.SecretProviderS3 {
			return nil, ierr.NewError("This connection is not a storage connection.").
				WithHint("Choose an S3 storage connection.").
				Mark(ierr.ErrValidation)
		}

		connsByID[dest.ConnectionID] = conn
		cfg := dest.JobConfig(nil)
		cfg.Provider = conn.ProviderType
		if err := cfg.Validate(); err != nil {
			return nil, err
		}
		resolved = append(resolved, types.DestinationFromJobConfig(dest.ConnectionID, cfg, conn.ProviderType))
	}

	if err := types.ValidateDestinations(resolved); err != nil {
		return nil, err
	}

	for _, dest := range resolved {
		if slices.Contains(previous, dest) {
			continue
		}

		cfg := dest.JobConfig(nil)
		scopedCtx := connection.WithOwner(ctx, connsByID[dest.ConnectionID])
		exportStorage, err := s.storageResolver.ForConnectionExport(scopedCtx, dest.ConnectionID, cfg)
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
