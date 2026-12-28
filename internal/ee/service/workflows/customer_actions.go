package workflows

import (
	"context"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/ee/service/workflows/actions"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/samber/lo"
)

type runStepGuard interface {
	CheckRunNotFinal(ctx context.Context, runID, stepID string) error
}

type customerActions struct {
	customers service.CustomerService
	runs      runStepGuard
}

// NewCustomerActions prepares customer actions for the workflow worker.
func NewCustomerActions(customers service.CustomerService, runs runStepGuard) *customerActions {
	return &customerActions{customers: customers, runs: runs}
}

// FindOrCreateCustomer finds the customer by external id or creates it.
func (s *customerActions) FindOrCreateCustomer(ctx context.Context, runID, stepID string, in actions.FindOrCreateCustomerInput) (*actions.FindOrCreateCustomerOutput, error) {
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
