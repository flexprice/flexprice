package service

import (
	"context"
	"slices"
	"strings"

	"github.com/samber/lo"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/meter"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/expression"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
)

type MeterService interface {
	CreateMeter(ctx context.Context, req *dto.CreateMeterRequest) (*meter.Meter, error)
	GetMeter(ctx context.Context, id string) (*meter.Meter, error)
	GetMeters(ctx context.Context, filter *types.MeterFilter) (*dto.ListMetersResponse, error)
	GetAllMeters(ctx context.Context) (*dto.ListMetersResponse, error)
	DisableMeter(ctx context.Context, id string) error
	UpdateMeter(ctx context.Context, id string, req dto.UpdateMeterRequest) (*meter.Meter, error)
}

type meterService struct {
	db        postgres.IClient
	meterRepo meter.Repository
}

func NewMeterService(db postgres.IClient, meterRepo meter.Repository) MeterService {
	return &meterService{db: db, meterRepo: meterRepo}
}

func (s *meterService) CreateMeter(ctx context.Context, req *dto.CreateMeterRequest) (*meter.Meter, error) {
	if req == nil {
		return nil, ierr.NewError("meter cannot be nil").
			WithHint("Meter cannot be nil").
			Mark(ierr.ErrValidation)
	}

	req.EventName = strings.TrimSpace(req.EventName)
	if req.EventName == "" {
		return nil, ierr.NewError("event_name is required").
			WithHint("Event name is required").
			Mark(ierr.ErrValidation)
	}

	if req.TimeFilter != nil {
		if err := req.TimeFilter.ValidateInitial(); err != nil {
			return nil, err
		}
	}

	meter := req.ToMeter(types.GetTenantID(ctx), types.GetUserID(ctx))
	meter.EnvironmentID = types.GetEnvironmentID(ctx)

	if err := meter.Validate(); err != nil {
		return nil, err
	}

	// Compile the aggregation expression up-front so a malformed expression is
	// rejected at meter creation instead of silently failing for every event later.
	if meter.Aggregation.Expression != "" {
		if err := expression.NewCELEvaluator().Validate(meter.Aggregation.Expression); err != nil {
			return nil, ierr.NewError("invalid aggregation expression").
				WithHint("The aggregation expression could not be compiled. Please check its syntax.").
				WithReportableDetails(map[string]interface{}{
					"expression": meter.Aggregation.Expression,
					"error":      err.Error(),
				}).
				Mark(ierr.ErrValidation)
		}
	}

	if err := s.meterRepo.CreateMeter(ctx, meter); err != nil {
		return nil, err
	}

	return meter, nil
}

func (s *meterService) GetMeter(ctx context.Context, id string) (*meter.Meter, error) {
	if id == "" {
		return nil, ierr.NewError("id is required").
			WithHint("Id is required").
			Mark(ierr.ErrValidation)
	}
	return s.meterRepo.GetMeter(ctx, id)
}

func (s *meterService) GetMeters(ctx context.Context, filter *types.MeterFilter) (*dto.ListMetersResponse, error) {
	if filter == nil {
		filter = types.NewMeterFilter()
	}

	if err := filter.Validate(); err != nil {
		return nil, err
	}

	meters, err := s.meterRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	count, err := s.meterRepo.Count(ctx, filter)
	if err != nil {
		return nil, err
	}

	response := &dto.ListMetersResponse{
		Items:      make([]*dto.MeterResponse, len(meters)),
		Pagination: types.NewPaginationResponse(count, filter.GetLimit(), filter.GetOffset()),
	}

	for i, meter := range meters {
		response.Items[i] = dto.ToMeterResponse(meter)
	}

	return response, nil
}

func (s *meterService) GetAllMeters(ctx context.Context) (*dto.ListMetersResponse, error) {
	filter := types.NewNoLimitMeterFilter()
	meters, err := s.meterRepo.ListAll(ctx, filter)
	if err != nil {
		return nil, err
	}

	count, err := s.meterRepo.Count(ctx, filter)
	if err != nil {
		return nil, err
	}

	response := &dto.ListMetersResponse{
		Items:      make([]*dto.MeterResponse, len(meters)),
		Pagination: types.NewPaginationResponse(count, filter.GetLimit(), filter.GetOffset()),
	}

	for i, meter := range meters {
		response.Items[i] = dto.ToMeterResponse(meter)
	}
	return response, nil
}

func (s *meterService) DisableMeter(ctx context.Context, id string) error {
	if id == "" {
		return ierr.NewError("id is required").
			WithHint("Id is required").
			Mark(ierr.ErrValidation)
	}
	return s.meterRepo.DisableMeter(ctx, id)
}

func (s *meterService) UpdateMeter(ctx context.Context, id string, req dto.UpdateMeterRequest) (*meter.Meter, error) {
	// Validate input
	if id == "" {
		return nil, ierr.NewError("id is required").
			WithHint("Id is required").
			Mark(ierr.ErrValidation)
	}

	if len(req.Filters) == 0 && req.TimeFilter == nil {
		return nil, ierr.NewError("filters cannot be empty").
			WithHint("Provide at least one filter or a time filter").
			Mark(ierr.ErrValidation)
	}

	for _, filter := range req.Filters {
		if !filter.Exclude {
			continue
		}
		if err := filter.Validate(); err != nil {
			return nil, err
		}
	}

	var updated *meter.Meter
	err := s.db.WithTx(ctx, func(txCtx context.Context) error {
		// Both fields extend what is stored, so a stale copy would drop someone else's edit.
		existingMeter, err := s.meterRepo.GetForUpdate(txCtx, id)
		if err != nil {
			return err
		}

		existingMeter.Filters = mergeFilters(existingMeter.Filters, req.Filters)
		if req.TimeFilter != nil {
			existingMeter.TimeFilters, err = existingMeter.TimeFilters.Schedule(*req.TimeFilter, clock.Now())
			if err != nil {
				return err
			}
			if err := existingMeter.ValidateTimeFilters(); err != nil {
				return err
			}
		}

		updated = existingMeter
		return s.meterRepo.UpdateMeter(txCtx, existingMeter)
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func mergeFilters(existing, additions []meter.Filter) []meter.Filter {
	merged := slices.Clone(existing)
	for _, addition := range additions {
		matched := false
		for i, current := range merged {
			if current.Key != addition.Key || current.Exclude != addition.Exclude {
				continue
			}
			matched = true
			for _, value := range addition.Values {
				if !slices.Contains(merged[i].Values, value) {
					merged[i].Values = append(merged[i].Values, value)
				}
			}
		}
		if !matched {
			addition.Values = lo.Uniq(addition.Values)
			merged = append(merged, addition)
		}
	}
	return merged
}
