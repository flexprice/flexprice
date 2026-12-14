package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/api/dto"
	ierr "github.com/flexprice/flexprice/internal/errors"
	workflowdef "github.com/flexprice/flexprice/internal/workflowdef"
	"github.com/samber/lo"
)

// EnsureCustomer finds the customer by external id or creates it.
func (s *workflowRunService) EnsureCustomer(ctx context.Context, runID, stepID string, in workflowdef.EnsureCustomerInput) (*workflowdef.EnsureCustomerOutput, error) {
	customers := NewCustomerService(s.ServiceParams)
	existing, err := customers.GetCustomerByLookupKey(ctx, in.ExternalID)
	if err == nil {
		return &workflowdef.EnsureCustomerOutput{CustomerID: existing.ID}, nil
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
		return &workflowdef.EnsureCustomerOutput{CustomerID: created.ID}, nil
	}
	if !ierr.IsAlreadyExists(err) {
		return nil, err
	}

	// Another request created the customer first.
	existing, err = customers.GetCustomerByLookupKey(ctx, in.ExternalID)
	if err != nil {
		return nil, err
	}
	return &workflowdef.EnsureCustomerOutput{CustomerID: existing.ID}, nil
}
