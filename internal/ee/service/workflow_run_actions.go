package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/workflowdef"
	"github.com/samber/lo"
)

// FindOrCreateCustomer finds the customer by external id or creates it.
func (s *workflowRunService) FindOrCreateCustomer(ctx context.Context, runID, stepID string, in actions.FindOrCreateCustomerInput) (*actions.FindOrCreateCustomerOutput, error) {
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

const workflowDefinitionCustomerLockTimeout = 10 * time.Second

// workflowDefinitionCustomerLockKey is the advisory lock key that serializes ensure_subscription per customer.
func workflowDefinitionCustomerLockKey(tenantID, environmentID, customerID string) string {
	return fmt.Sprintf("workflows:customer:%s:%s:%s", tenantID, environmentID, customerID)
}

// EnsureSubscription creates, changes or keeps the customer's one billing subscription so it is on the plan.
func (s *workflowRunService) EnsureSubscription(ctx context.Context, runID, stepID string, in workflowdef.EnsureSubscriptionInput) (*workflowdef.EnsureSubscriptionOutput, error) {
	p, err := s.PlanRepo.Get(ctx, in.PlanID)
	if err != nil && !ierr.IsNotFound(err) {
		return nil, err
	}
	if err != nil || p.Status != types.StatusPublished {
		return nil, &workflowdef.StepError{Code: workflowdef.ErrorCodePlanNotFound, Message: fmt.Sprintf("Plan %s was not found.", in.PlanID)}
	}

	var (
		out      *workflowdef.EnsureSubscriptionOutput
		applyErr error
	)
	lock := postgres.LockRequest{
		Key:     workflowDefinitionCustomerLockKey(types.GetTenantID(ctx), types.GetEnvironmentID(ctx), in.CustomerID),
		Timeout: lo.ToPtr(workflowDefinitionCustomerLockTimeout),
	}
	err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := s.DB.LockWithWait(txCtx, lock); err != nil {
			return err
		}

		// ctx, not txCtx: subscription create and plan change commit on their own and run their post-commit work.
		out, applyErr = s.decideAndApplySubscription(ctx, runID, stepID, in)
		return nil
	})
	if err != nil {
		return nil, err
	}

	return out, applyErr
}

func (s *workflowRunService) decideAndApplySubscription(ctx context.Context, runID, stepID string, in workflowdef.EnsureSubscriptionInput) (*workflowdef.EnsureSubscriptionOutput, error) {
	facts, err := s.subscriptionFacts(ctx, runID, stepID, in)
	if err != nil {
		return nil, err
	}

	outcome := workflowdef.DecideSubscription(facts)
	switch outcome.Kind {
	case workflowdef.OutcomeFail:
		return nil, outcome.Err
	case workflowdef.OutcomeCreate:
		return s.createWorkflowDefinitionSubscription(ctx, runID, stepID, in)
	case workflowdef.OutcomeChange:
		out, err := s.changeWorkflowDefinitionSubscription(ctx, runID, stepID, in, outcome)
		if err == nil || !(ierr.IsValidation(err) || ierr.IsNotFound(err)) {
			return out, err
		}
		return s.decideAfterRefusal(ctx, runID, stepID, in, err)
	default:
		return reportedSubscription(facts, outcome), nil
	}
}

// decideAfterRefusal decides once more after plan change v2 refused, for a state the facts didn't show.
func (s *workflowRunService) decideAfterRefusal(ctx context.Context, runID, stepID string, in workflowdef.EnsureSubscriptionInput, refusal error) (*workflowdef.EnsureSubscriptionOutput, error) {
	facts, err := s.subscriptionFacts(ctx, runID, stepID, in)
	if err != nil {
		return nil, err
	}
	facts.Recorded = nil

	outcome := workflowdef.DecideSubscription(facts)
	switch outcome.Kind {
	case workflowdef.OutcomeFail:
		return nil, outcome.Err
	case workflowdef.OutcomeUnchanged, workflowdef.OutcomeScheduled:
		return reportedSubscription(facts, outcome), nil
	default:
		return nil, &workflowdef.StepError{Code: workflowdef.ErrorCodePlanChangeRejected, Message: ierr.DisplayMessage(refusal)}
	}
}

func (s *workflowRunService) subscriptionFacts(ctx context.Context, runID, stepID string, in workflowdef.EnsureSubscriptionInput) (workflowdef.SubscriptionFacts, error) {
	facts := workflowdef.SubscriptionFacts{
		CustomerID: in.CustomerID,
		PlanID:     in.PlanID,
		ChangeAt:   in.Change.ChangeAt,
		OnNone:     in.OnNone,
	}

	run, err := s.WorkflowRunRepo.Get(ctx, runID)
	if err != nil {
		return facts, err
	}
	if recorded, ok := run.StepState[stepID]; ok {
		facts.Recorded = &recorded
	}

	filter := types.NewNoLimitSubscriptionFilter()
	filter.CustomerID = in.CustomerID
	filter.SubscriptionStatus = workflowdef.BillableSubscriptionStatuses
	filter.WithLineItems = true
	subs, err := s.SubRepo.List(ctx, filter)
	if err != nil {
		return facts, err
	}

	for _, sub := range subs {
		fact, err := s.subscriptionFact(ctx, sub)
		if err != nil {
			return facts, err
		}
		facts.Subscriptions = append(facts.Subscriptions, fact)
	}

	return facts, nil
}

func (s *workflowRunService) subscriptionFact(ctx context.Context, sub *subscription.Subscription) (workflowdef.SubscriptionFact, error) {
	fact := workflowdef.SubscriptionFact{
		ID:                  sub.ID,
		PlanID:              sub.PlanID,
		Status:              sub.SubscriptionStatus,
		PauseStatus:         sub.PauseStatus,
		PendingCancellation: sub.CancelAtPeriodEnd || sub.CancelAt != nil,
		CurrentPeriodEnd:    sub.CurrentPeriodEnd,
		HasPhases: lo.ContainsBy(sub.LineItems, func(item *subscription.SubscriptionLineItem) bool {
			return item.SubscriptionPhaseID != nil
		}),
	}

	cancellation, err := s.SubScheduleRepo.GetPendingBySubscriptionAndType(ctx, sub.ID, types.SubscriptionScheduleChangeTypeCancellation)
	if err != nil {
		return fact, err
	}
	if cancellation != nil {
		fact.PendingCancellation = true
	}

	change, err := s.SubScheduleRepo.GetPendingBySubscriptionAndType(ctx, sub.ID, types.SubscriptionScheduleChangeTypePlanChange)
	if err != nil || change == nil {
		return fact, err
	}

	config, err := change.GetPlanChangeV2Config()
	if err != nil {
		return fact, err
	}
	fact.PendingPlanChangeTo = config.TargetPlanID

	return fact, nil
}

func (s *workflowRunService) createWorkflowDefinitionSubscription(ctx context.Context, runID, stepID string, in workflowdef.EnsureSubscriptionInput) (*workflowdef.EnsureSubscriptionOutput, error) {
	if err := s.RecordStepDecision(ctx, runID, stepID, types.WorkflowStepDecision{Decision: workflowdef.DecisionCreated}); err != nil {
		return nil, err
	}

	create := lo.FromPtr(in.Create)
	currency := create.Currency
	if currency == "" {
		var err error
		if currency, err = s.planCurrency(ctx, in.PlanID); err != nil {
			return nil, err
		}
	}

	created, err := NewSubscriptionService(s.ServiceParams).CreateSubscription(ctx, dto.CreateSubscriptionRequest{
		CustomerID:    in.CustomerID,
		PlanID:        in.PlanID,
		Currency:      currency,
		BillingCycle:  lo.CoalesceOrEmpty(create.BillingCycle, types.BillingCycleAnniversary),
		BillingPeriod: create.BillingPeriod,
	})
	if err != nil {
		return nil, err
	}

	return &workflowdef.EnsureSubscriptionOutput{
		SubscriptionID:   created.ID,
		Decision:         workflowdef.DecisionCreated,
		CurrentPeriodEnd: lo.ToPtr(created.CurrentPeriodEnd),
	}, nil
}

// planCurrency is the one currency of the plan's prices.
func (s *workflowRunService) planCurrency(ctx context.Context, planID string) (string, error) {
	prices, err := NewPriceService(s.ServiceParams).GetPricesByPlanID(ctx, dto.GetPricesByPlanRequest{PlanID: planID})
	if err != nil {
		return "", err
	}

	currencies := lo.Uniq(lo.Map(prices.Items, func(p *dto.PriceResponse, _ int) string {
		return strings.ToLower(p.Currency)
	}))
	switch len(currencies) {
	case 1:
		return currencies[0], nil
	case 0:
		return "", &workflowdef.StepError{Code: workflowdef.ErrorCodeInvalidInput, Message: fmt.Sprintf("Plan %s has no prices.", planID)}
	default:
		return "", &workflowdef.StepError{Code: workflowdef.ErrorCodeInvalidInput, Message: fmt.Sprintf("Plan %s has prices in several currencies. Set create.currency in the workflow.", planID)}
	}
}

func (s *workflowRunService) changeWorkflowDefinitionSubscription(ctx context.Context, runID, stepID string, in workflowdef.EnsureSubscriptionInput, outcome workflowdef.SubscriptionOutcome) (*workflowdef.EnsureSubscriptionOutput, error) {
	decision := types.WorkflowStepDecision{
		Decision:       workflowdef.DecisionChanged,
		SubscriptionID: outcome.SubscriptionID,
		PreviousPlanID: outcome.PreviousPlanID,
	}
	if err := s.RecordStepDecision(ctx, runID, stepID, decision); err != nil {
		return nil, err
	}

	req := dto.SubscriptionChangeV2Request{
		TargetPlanID:      in.PlanID,
		ProrationBehavior: in.Change.ProrationBehavior,
		IdempotencyKey:    lo.ToPtr(runID + ":" + stepID),
	}
	if in.Change.ChangeAt != "" {
		req.ChangeAt = lo.ToPtr(in.Change.ChangeAt)
	}
	if outcome.Supersede {
		req.OnConflictPolicies = &dto.SubscriptionChangeConflictPolicies{OnPendingSchedule: types.OnPendingSchedulePolicySupersede}
	}

	resp, err := NewSubscriptionService(s.ServiceParams).ExecutePlanChange(ctx, outcome.SubscriptionID, req, clock.Now())
	if err != nil {
		return nil, err
	}

	if resp.IsScheduled {
		scheduled := types.WorkflowStepDecision{Decision: workflowdef.DecisionScheduled, SubscriptionID: outcome.SubscriptionID}
		if err := s.RecordStepDecision(ctx, runID, stepID, scheduled); err != nil {
			return nil, err
		}
	}

	sub, err := s.SubRepo.Get(ctx, outcome.SubscriptionID)
	if err != nil {
		return nil, err
	}

	if resp.IsScheduled {
		return &workflowdef.EnsureSubscriptionOutput{
			SubscriptionID:   sub.ID,
			Decision:         workflowdef.DecisionScheduled,
			CurrentPeriodEnd: lo.ToPtr(sub.CurrentPeriodEnd),
		}, nil
	}

	return &workflowdef.EnsureSubscriptionOutput{
		SubscriptionID:   sub.ID,
		PreviousPlanID:   outcome.PreviousPlanID,
		Decision:         workflowdef.DecisionChanged,
		CurrentPeriodEnd: lo.ToPtr(sub.CurrentPeriodEnd),
	}, nil
}

// reportedSubscription is the output of an outcome that writes nothing.
func reportedSubscription(facts workflowdef.SubscriptionFacts, outcome workflowdef.SubscriptionOutcome) *workflowdef.EnsureSubscriptionOutput {
	decisions := map[workflowdef.OutcomeKind]string{
		workflowdef.OutcomeCreated:   workflowdef.DecisionCreated,
		workflowdef.OutcomeChanged:   workflowdef.DecisionChanged,
		workflowdef.OutcomeUnchanged: workflowdef.DecisionUnchanged,
		workflowdef.OutcomeScheduled: workflowdef.DecisionScheduled,
	}

	out := &workflowdef.EnsureSubscriptionOutput{
		SubscriptionID: outcome.SubscriptionID,
		PreviousPlanID: outcome.PreviousPlanID,
		Decision:       decisions[outcome.Kind],
	}
	for _, sub := range facts.Subscriptions {
		if sub.ID == outcome.SubscriptionID {
			out.CurrentPeriodEnd = lo.ToPtr(sub.CurrentPeriodEnd)
		}
	}

	return out
}
