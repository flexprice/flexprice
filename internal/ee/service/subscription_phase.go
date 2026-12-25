package service

import (
	"context"

	"github.com/samber/lo"

	"github.com/flexprice/flexprice/internal/api/dto"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

type SubscriptionPhaseService interface {
	GetSubscriptionPhase(ctx context.Context, id string) (*dto.SubscriptionPhaseResponse, error)
	GetSubscriptionPhases(ctx context.Context, filter *types.SubscriptionPhaseFilter) (*dto.ListSubscriptionPhasesResponse, error)
}

type subscriptionPhaseService struct {
	ServiceParams
}

func NewSubscriptionPhaseService(params ServiceParams) SubscriptionPhaseService {
	return &subscriptionPhaseService{
		ServiceParams: params,
	}
}

func (s *subscriptionPhaseService) GetSubscriptionPhase(ctx context.Context, id string) (*dto.SubscriptionPhaseResponse, error) {
	if id == "" {
		return nil, ierr.NewError("subscription phase ID is required").
			WithHint("Subscription phase ID is required").
			Mark(ierr.ErrValidation)
	}

	phase, err := s.SubscriptionPhaseRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	return &dto.SubscriptionPhaseResponse{SubscriptionPhase: phase}, nil
}

func (s *subscriptionPhaseService) GetSubscriptionPhases(ctx context.Context, filter *types.SubscriptionPhaseFilter) (*dto.ListSubscriptionPhasesResponse, error) {
	if filter == nil {
		filter = types.NewSubscriptionPhaseFilter()
	}

	if filter.QueryFilter == nil {
		filter.QueryFilter = types.NewDefaultQueryFilter()
	}

	// Set default sort order if not specified
	if filter.QueryFilter.Sort == nil {
		filter.QueryFilter.Sort = lo.ToPtr("start_date")
		filter.QueryFilter.Order = lo.ToPtr("asc")
	}

	// Validate filters
	if err := filter.Validate(); err != nil {
		return nil, err
	}

	phases, err := s.SubscriptionPhaseRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	phaseCount, err := s.SubscriptionPhaseRepo.Count(ctx, filter)
	if err != nil {
		return nil, err
	}

	response := &dto.ListSubscriptionPhasesResponse{
		Items: make([]*dto.SubscriptionPhaseResponse, len(phases)),
	}

	for i, phase := range phases {
		response.Items[i] = &dto.SubscriptionPhaseResponse{SubscriptionPhase: phase}
	}

	response.Pagination = types.NewPaginationResponse(
		phaseCount,
		filter.GetLimit(),
		filter.GetOffset(),
	)

	return response, nil
}
