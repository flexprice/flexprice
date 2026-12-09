package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/api/dto"
	ierr "github.com/flexprice/flexprice/internal/errors"
	flowdef "github.com/flexprice/flexprice/internal/flow"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// EnsureCustomer finds the customer by external id or creates it. A recorded created decision survives a retry.
func (s *flowRunService) EnsureCustomer(ctx context.Context, runID, stepID string, in flowdef.EnsureCustomerInput) (*flowdef.EnsureCustomerOutput, error) {
	run, err := s.FlowRunRepo.Get(ctx, runID)
	if err != nil {
		return nil, err
	}
	recorded := run.StepState[stepID].Decision

	customers := NewCustomerService(s.ServiceParams)
	existing, err := customers.GetCustomerByLookupKey(ctx, in.ExternalID)
	if err == nil {
		decision := flowdef.DecisionExisting
		if recorded == flowdef.DecisionCreated {
			decision = flowdef.DecisionCreated
		}
		return &flowdef.EnsureCustomerOutput{CustomerID: existing.ID, Decision: decision}, nil
	}
	if !ierr.IsNotFound(err) {
		return nil, err
	}

	if _, err := s.RecordStepDecision(ctx, runID, stepID, types.FlowStepDecision{Decision: flowdef.DecisionCreated}); err != nil {
		return nil, err
	}

	created, err := customers.CreateCustomer(ctx, dto.CreateCustomerRequest{
		ExternalID:             in.ExternalID,
		Name:                   lo.CoalesceOrEmpty(in.Name, in.ExternalID),
		Email:                  in.Email,
		SkipOnboardingWorkflow: true,
	})
	if err == nil {
		return &flowdef.EnsureCustomerOutput{CustomerID: created.ID, Decision: flowdef.DecisionCreated}, nil
	}
	if !ierr.IsAlreadyExists(err) {
		return nil, err
	}

	// Another request created the customer first.
	existing, err = customers.GetCustomerByLookupKey(ctx, in.ExternalID)
	if err != nil {
		return nil, err
	}

	decision := types.FlowStepDecision{Decision: flowdef.DecisionExisting, CustomerID: existing.ID}
	if _, err := s.RecordStepDecision(ctx, runID, stepID, decision); err != nil {
		return nil, err
	}

	return &flowdef.EnsureCustomerOutput{CustomerID: existing.ID, Decision: flowdef.DecisionExisting}, nil
}
