package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/api/dto"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/ee/service/workflows/actions"
	"github.com/samber/lo"
)

type workflowRunStepGuard interface {
	CheckRunNotFinal(ctx context.Context, runID, stepID string) error
}

type customerWorkflowActions struct {
	customers CustomerService
	runs      workflowRunStepGuard
}

// NewCustomerWorkflowActions prepares customer actions for the workflow worker.
func NewCustomerWorkflowActions(customers CustomerService, runs workflowRunStepGuard) *customerWorkflowActions {
	return &customerWorkflowActions{customers: customers, runs: runs}
}

// FindOrCreateCustomer finds the customer by external id or creates it.
func (s *customerWorkflowActions) FindOrCreateCustomer(ctx context.Context, runID, stepID string, in actions.FindOrCreateCustomerInput) (*actions.FindOrCreateCustomerOutput, error) {
	if err := in.Validate(); err != nil {
		return nil, err
	}

	existing, err := s.customers.GetCustomerByLookupKey(ctx, in.ExternalID)
	if err == nil {
		return &actions.FindOrCreateCustomerOutput{CustomerID: existing.ID}, nil
	}
	if !ierr.IsNotFound(err) {
		return nil, err
	}

	if err := s.runs.CheckRunNotFinal(ctx, runID, stepID); err != nil {
		return nil, err
	}

	created, err := s.customers.CreateCustomer(ctx, dto.CreateCustomerRequest{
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
	existing, err = s.customers.GetCustomerByLookupKey(ctx, in.ExternalID)
	if err != nil {
		return nil, err
	}
	return &actions.FindOrCreateCustomerOutput{CustomerID: existing.ID}, nil
}
