package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/api/dto"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/workflows/actions"
	"github.com/samber/lo"
)

// FindOrCreateCustomer finds the customer by external id or creates it.
func (s *workflowRunService) FindOrCreateCustomer(ctx context.Context, runID, stepID string, in actions.FindOrCreateCustomerInput) (*actions.FindOrCreateCustomerOutput, error) {
	if err := in.Validate(); err != nil {
		return nil, err
	}

	customers := NewCustomerService(s.ServiceParams)
	existing, err := customers.GetCustomerByLookupKey(ctx, in.ExternalID)
	if err == nil {
		return &actions.FindOrCreateCustomerOutput{CustomerID: existing.ID}, nil
	}
	if !ierr.IsNotFound(err) {
		return nil, err
	}

	if err := s.failIfRunClosed(ctx, runID, stepID); err != nil {
		return nil, err
	}

	created, err := customers.CreateCustomer(ctx, dto.CreateCustomerRequest{
		ExternalID:             in.ExternalID,
		Name:                   lo.CoalesceOrEmpty(in.Name, in.ExternalID),
		Email:                  in.Email,
		SkipOnboardingWorkflow: true,
	})
	if err == nil {
		return &actions.FindOrCreateCustomerOutput{CustomerID: created.ID}, nil
	}
	if !ierr.IsAlreadyExists(err) {
		return nil, err
	}

	// Another request created the customer first.
	existing, err = customers.GetCustomerByLookupKey(ctx, in.ExternalID)
	if err != nil {
		return nil, err
	}
	return &actions.FindOrCreateCustomerOutput{CustomerID: existing.ID}, nil
}
