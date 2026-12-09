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
	flowdef "github.com/flexprice/flexprice/internal/flow"
	"github.com/flexprice/flexprice/internal/postgres"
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

const flowCustomerLockTimeout = 10 * time.Second

// flowCustomerLockKey is the advisory lock key that serializes ensure_subscription per customer.
func flowCustomerLockKey(tenantID, environmentID, customerID string) string {
	return fmt.Sprintf("flows:customer:%s:%s:%s", tenantID, environmentID, customerID)
}

// EnsureSubscription creates, changes or keeps the customer's one billing subscription so it is on the plan.
func (s *flowRunService) EnsureSubscription(ctx context.Context, runID, stepID string, in flowdef.EnsureSubscriptionInput) (*flowdef.EnsureSubscriptionOutput, error) {
	p, err := s.PlanRepo.Get(ctx, in.PlanID)
	if err != nil && !ierr.IsNotFound(err) {
		return nil, err
	}
	if err != nil || p.Status != types.StatusPublished {
		return nil, &flowdef.StepError{Code: flowdef.ErrorCodePlanNotFound, Message: fmt.Sprintf("Plan %s was not found.", in.PlanID)}
	}

	var (
		out      *flowdef.EnsureSubscriptionOutput
		applyErr error
	)
	lock := postgres.LockRequest{
		Key:     flowCustomerLockKey(types.GetTenantID(ctx), types.GetEnvironmentID(ctx), in.CustomerID),
		Timeout: lo.ToPtr(flowCustomerLockTimeout),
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

func (s *flowRunService) decideAndApplySubscription(ctx context.Context, runID, stepID string, in flowdef.EnsureSubscriptionInput) (*flowdef.EnsureSubscriptionOutput, error) {
	facts, err := s.subscriptionFacts(ctx, runID, stepID, in)
	if err != nil {
		return nil, err
	}

	outcome := flowdef.DecideSubscription(facts)
	switch outcome.Kind {
	case flowdef.OutcomeFail:
		return nil, outcome.Err
	case flowdef.OutcomeCreate:
		return s.createFlowSubscription(ctx, runID, stepID, in)
	case flowdef.OutcomeChange:
		out, err := s.changeFlowSubscription(ctx, runID, stepID, in, outcome)
		if err == nil || !(ierr.IsValidation(err) || ierr.IsNotFound(err)) {
			return out, err
		}
		return s.decideAfterRefusal(ctx, runID, stepID, in, err)
	default:
		return reportedSubscription(facts, outcome), nil
	}
}

// decideAfterRefusal decides once more after plan change v2 refused, for a state the facts didn't show.
func (s *flowRunService) decideAfterRefusal(ctx context.Context, runID, stepID string, in flowdef.EnsureSubscriptionInput, refusal error) (*flowdef.EnsureSubscriptionOutput, error) {
	facts, err := s.subscriptionFacts(ctx, runID, stepID, in)
	if err != nil {
		return nil, err
	}
	facts.Recorded = nil

	outcome := flowdef.DecideSubscription(facts)
	switch outcome.Kind {
	case flowdef.OutcomeFail:
		return nil, outcome.Err
	case flowdef.OutcomeUnchanged, flowdef.OutcomeScheduled:
		out := reportedSubscription(facts, outcome)
		decision := types.FlowStepDecision{Decision: out.Decision, SubscriptionID: out.SubscriptionID}
		if _, err := s.RecordStepDecision(ctx, runID, stepID, decision); err != nil {
			return nil, err
		}
		return out, nil
	default:
		return nil, &flowdef.StepError{Code: flowdef.ErrorCodePlanChangeRejected, Message: ierr.DisplayMessage(refusal)}
	}
}

func (s *flowRunService) subscriptionFacts(ctx context.Context, runID, stepID string, in flowdef.EnsureSubscriptionInput) (flowdef.SubscriptionFacts, error) {
	facts := flowdef.SubscriptionFacts{
		CustomerID: in.CustomerID,
		PlanID:     in.PlanID,
		ChangeAt:   in.Change.ChangeAt,
		OnNone:     in.OnNone,
	}

	run, err := s.FlowRunRepo.Get(ctx, runID)
	if err != nil {
		return facts, err
	}
	if recorded, ok := run.StepState[stepID]; ok {
		facts.Recorded = &recorded
	}

	filter := types.NewNoLimitSubscriptionFilter()
	filter.CustomerID = in.CustomerID
	filter.SubscriptionStatus = flowdef.BillableSubscriptionStatuses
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

func (s *flowRunService) subscriptionFact(ctx context.Context, sub *subscription.Subscription) (flowdef.SubscriptionFact, error) {
	fact := flowdef.SubscriptionFact{
		ID:                  sub.ID,
		PlanID:              sub.PlanID,
		Status:              sub.SubscriptionStatus,
		PauseStatus:         sub.PauseStatus,
		PendingCancellation: sub.CancelAtPeriodEnd || sub.CancelAt != nil,
		CurrentPeriodEnd:    sub.CurrentPeriodEnd,
	}
	for _, item := range sub.LineItems {
		if item.SubscriptionPhaseID != nil {
			fact.HasPhases = true
			break
		}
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

func (s *flowRunService) createFlowSubscription(ctx context.Context, runID, stepID string, in flowdef.EnsureSubscriptionInput) (*flowdef.EnsureSubscriptionOutput, error) {
	create := lo.FromPtr(in.Create)
	currency := create.Currency
	if currency == "" {
		var err error
		if currency, err = s.planCurrency(ctx, in.PlanID); err != nil {
			return nil, err
		}
	}

	if _, err := s.RecordStepDecision(ctx, runID, stepID, types.FlowStepDecision{Decision: flowdef.DecisionCreated}); err != nil {
		return nil, err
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

	return &flowdef.EnsureSubscriptionOutput{
		SubscriptionID:   created.ID,
		Decision:         flowdef.DecisionCreated,
		CurrentPeriodEnd: lo.ToPtr(created.CurrentPeriodEnd),
	}, nil
}

// planCurrency is the one currency of the plan's prices.
func (s *flowRunService) planCurrency(ctx context.Context, planID string) (string, error) {
	prices, err := NewPriceService(s.ServiceParams).GetPricesByPlanID(ctx, dto.GetPricesByPlanRequest{PlanID: planID})
	if err != nil {
		return "", err
	}

	currencies := make([]string, 0, 1)
	for _, p := range prices.Items {
		currency := strings.ToLower(p.Currency)
		if !lo.Contains(currencies, currency) {
			currencies = append(currencies, currency)
		}
	}

	switch len(currencies) {
	case 1:
		return currencies[0], nil
	case 0:
		return "", &flowdef.StepError{Code: flowdef.ErrorCodeInvalidInput, Message: fmt.Sprintf("Plan %s has no prices.", planID)}
	default:
		return "", &flowdef.StepError{Code: flowdef.ErrorCodeInvalidInput, Message: fmt.Sprintf("Plan %s has prices in several currencies. Set create.currency in the flow.", planID)}
	}
}

func (s *flowRunService) changeFlowSubscription(ctx context.Context, runID, stepID string, in flowdef.EnsureSubscriptionInput, outcome flowdef.SubscriptionOutcome) (*flowdef.EnsureSubscriptionOutput, error) {
	decision := types.FlowStepDecision{
		Decision:       flowdef.DecisionChanged,
		SubscriptionID: outcome.SubscriptionID,
		PreviousPlanID: outcome.PreviousPlanID,
	}
	if _, err := s.RecordStepDecision(ctx, runID, stepID, decision); err != nil {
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
		scheduled := types.FlowStepDecision{Decision: flowdef.DecisionScheduled, SubscriptionID: outcome.SubscriptionID}
		if _, err := s.RecordStepDecision(ctx, runID, stepID, scheduled); err != nil {
			return nil, err
		}
	}

	sub, err := s.SubRepo.Get(ctx, outcome.SubscriptionID)
	if err != nil {
		return nil, err
	}

	if resp.IsScheduled {
		return &flowdef.EnsureSubscriptionOutput{
			SubscriptionID:   sub.ID,
			Decision:         flowdef.DecisionScheduled,
			CurrentPeriodEnd: lo.ToPtr(sub.CurrentPeriodEnd),
		}, nil
	}

	return &flowdef.EnsureSubscriptionOutput{
		SubscriptionID:   sub.ID,
		PreviousPlanID:   outcome.PreviousPlanID,
		Decision:         flowdef.DecisionChanged,
		CurrentPeriodEnd: lo.ToPtr(sub.CurrentPeriodEnd),
	}, nil
}

// reportedSubscription is the output of an outcome that writes nothing.
func reportedSubscription(facts flowdef.SubscriptionFacts, outcome flowdef.SubscriptionOutcome) *flowdef.EnsureSubscriptionOutput {
	out := &flowdef.EnsureSubscriptionOutput{
		SubscriptionID: outcome.SubscriptionID,
		PreviousPlanID: outcome.PreviousPlanID,
		Decision:       string(outcome.Kind),
	}
	for _, sub := range facts.Subscriptions {
		if sub.ID == outcome.SubscriptionID {
			out.CurrentPeriodEnd = lo.ToPtr(sub.CurrentPeriodEnd)
		}
	}

	return out
}
