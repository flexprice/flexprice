package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/domain/commitment"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
)

func commitmentsSettingLock(ctx context.Context) postgres.LockRequest {
	return postgres.LockRequest{Key: "commitments_v2:" + types.GetTenantID(ctx) + ":" + types.GetEnvironmentID(ctx)}
}

// Hold the setting stable until the commitment or the unchecked batch commits.
func (s *commitmentService) lockSettingForRead(ctx context.Context) error {
	if err := s.DB.LockSharedWithWait(ctx, commitmentsSettingLock(ctx)); err != nil {
		return ierr.WithError(err).WithHint("Failed to lock the commitments setting").Mark(ierr.ErrInternal)
	}
	return nil
}

func (s *commitmentService) isEnabled(ctx context.Context) (bool, error) {
	settings := NewSettingsService(s.ServiceParams).(*settingsService)
	cfg, err := GetSetting[types.CommitmentsV2Config](settings, ctx, types.SettingKeyCommitmentsV2)
	return cfg.Enabled, err
}

// Both enabling and deleting the override must wait for unchecked price sync batches.
func (s *settingsService) withCommitmentsSettingWrite(ctx context.Context, write func(context.Context) error) error {
	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := s.DB.LockWithWait(txCtx, commitmentsSettingLock(txCtx)); err != nil {
			return ierr.WithError(err).WithHint("Failed to lock the commitments setting").Mark(ierr.ErrInternal)
		}
		return write(txCtx)
	})
}

func (s *settingsService) requireNoCommitments(ctx context.Context) error {
	count, err := s.CommitmentRepo.Count(ctx, commitment.NewNoLimitFilter())
	if err != nil {
		return err
	}
	if count > 0 {
		return ierr.Validation("cannot disable commitments_v2 while this environment has commitments")
	}
	return nil
}
