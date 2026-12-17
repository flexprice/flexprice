package banktransaction

import (
	"context"

	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
)

func (s *bankTransactionService) Get(ctx context.Context, id string) (*bankline.BankTransaction, error) {
	if err := requireCashApplicationEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}
	return s.BankTransactionRepo.Get(ctx, id)
}

func (s *bankTransactionService) List(ctx context.Context, filter *types.BankTransactionFilter) ([]*bankline.BankTransaction, int, error) {
	if err := requireCashApplicationEnabled(ctx, s.ServiceParams); err != nil {
		return nil, 0, err
	}
	if err := validator.ValidateRequest(filter); err != nil {
		return nil, 0, err
	}
	lines, err := s.BankTransactionRepo.List(ctx, filter)
	if err != nil {
		return nil, 0, err
	}
	total, err := s.BankTransactionRepo.Count(ctx, filter)
	if err != nil {
		return nil, 0, err
	}
	return lines, total, nil
}

func (s *bankTransactionService) Summary(ctx context.Context, filter *types.BankTransactionFilter) (*bankline.Summary, error) {
	if err := requireCashApplicationEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}
	if err := validator.ValidateRequest(filter); err != nil {
		return nil, err
	}
	return s.BankTransactionRepo.Summary(ctx, filter)
}

func (s *bankTransactionService) ListImports(ctx context.Context, filter *types.QueryFilter) ([]*bankline.StatementFile, int, error) {
	if err := requireCashApplicationEnabled(ctx, s.ServiceParams); err != nil {
		return nil, 0, err
	}
	if err := validator.ValidateRequest(filter); err != nil {
		return nil, 0, err
	}
	return s.BankTransactionRepo.ListImports(ctx, filter)
}

func (s *bankTransactionService) ImportProgress(ctx context.Context, fileSHA256 string) (*bankline.ImportProgress, error) {
	if err := requireCashApplicationEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}
	progress, err := s.BankTransactionRepo.ImportProgress(ctx, fileSHA256)
	if err != nil {
		return nil, err
	}
	if progress.Total == 0 {
		return nil, ierr.NewErrorf("no statement file %s", fileSHA256).
			WithHint("No bank transactions came from this statement file").
			WithReportableDetails(map[string]any{"file_sha256": fileSHA256}).
			Mark(ierr.ErrNotFound)
	}
	return progress, nil
}
