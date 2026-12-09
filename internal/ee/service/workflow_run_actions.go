package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/api/dto"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	workflowdef "github.com/flexprice/flexprice/internal/workflowdef"
	"github.com/samber/lo"
)

// EnsureCustomer finds the customer by external id or creates it. A recorded created decision survives a retry.
func (s *workflowRunService) EnsureCustomer(ctx context.Context, runID, stepID string, in workflowdef.EnsureCustomerInput) (*workflowdef.EnsureCustomerOutput, error) {
	run, err := s.WorkflowRunRepo.Get(ctx, runID)
	if err != nil {
		return nil, err
	}
	recorded := run.StepState[stepID].Decision

	customers := NewCustomerService(s.ServiceParams)
	existing, err := customers.GetCustomerByLookupKey(ctx, in.ExternalID)
	if err == nil {
		decision := workflowdef.DecisionExisting
		if recorded == workflowdef.DecisionCreated {
			decision = workflowdef.DecisionCreated
		}
		return &workflowdef.EnsureCustomerOutput{CustomerID: existing.ID, Decision: decision}, nil
	}
	if !ierr.IsNotFound(err) {
		return nil, err
	}

	if _, err := s.RecordStepDecision(ctx, runID, stepID, types.WorkflowStepDecision{Decision: workflowdef.DecisionCreated}); err != nil {
		return nil, err
	}

	created, err := customers.CreateCustomer(ctx, dto.CreateCustomerRequest{
		ExternalID:             in.ExternalID,
		Name:                   lo.CoalesceOrEmpty(in.Name, in.ExternalID),
		Email:                  in.Email,
		SkipOnboardingWorkflow: true,
	})
	if err == nil {
		return &workflowdef.EnsureCustomerOutput{CustomerID: created.ID, Decision: workflowdef.DecisionCreated}, nil
	}
	if !ierr.IsAlreadyExists(err) {
		return nil, err
	}

	// Another request created the customer first.
	existing, err = customers.GetCustomerByLookupKey(ctx, in.ExternalID)
	if err != nil {
		return nil, err
	}

	decision := types.WorkflowStepDecision{Decision: workflowdef.DecisionExisting, CustomerID: existing.ID}
	if _, err := s.RecordStepDecision(ctx, runID, stepID, decision); err != nil {
		return nil, err
	}

	return &workflowdef.EnsureCustomerOutput{CustomerID: existing.ID, Decision: workflowdef.DecisionExisting}, nil
}
