package workflowdef

import (
	"fmt"
	"time"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// OutcomeKind is what ensure_subscription does with the customer's subscriptions.
type OutcomeKind string

const (
	OutcomeCreate    OutcomeKind = "create"
	OutcomeChange    OutcomeKind = "change"
	OutcomeUnchanged OutcomeKind = "unchanged"
	OutcomeScheduled OutcomeKind = "scheduled"
	OutcomeFail      OutcomeKind = "fail"
	// OutcomeCreated and OutcomeChanged report a recorded create or change that already applied.
	OutcomeCreated OutcomeKind = "created"
	OutcomeChanged OutcomeKind = "changed"
)

// BillableSubscriptionStatuses are the statuses ensure_subscription counts; others are ignored.
var BillableSubscriptionStatuses = []types.SubscriptionStatus{
	types.SubscriptionStatusActive,
	types.SubscriptionStatusTrialing,
	types.SubscriptionStatusPaused,
	types.SubscriptionStatusIncomplete,
}

// SubscriptionFacts is what ensure_subscription decides from.
type SubscriptionFacts struct {
	CustomerID    string
	Subscriptions []SubscriptionFact
	Recorded      *types.WorkflowStepDecision
	PlanID        string
	ChangeAt      types.ScheduleType
	OnNone        string
}

// SubscriptionFact is one subscription of the customer.
type SubscriptionFact struct {
	ID                  string
	PlanID              string
	Status              types.SubscriptionStatus
	PauseStatus         types.PauseStatus
	HasPhases           bool
	PendingCancellation bool
	// PendingPlanChangeTo is the target plan of a pending plan change, "" when none.
	PendingPlanChangeTo string
	CurrentPeriodEnd    time.Time
}

// SubscriptionOutcome is the decision of ensure_subscription.
type SubscriptionOutcome struct {
	Kind           OutcomeKind
	SubscriptionID string
	PreviousPlanID string
	// Supersede cancels a pending change to the same plan so the change applies now.
	Supersede bool
	Err       *StepError
}

// DecideSubscription decides what ensure_subscription does. A recorded create or change that already applied is
// reported, never applied again.
func DecideSubscription(f SubscriptionFacts) SubscriptionOutcome {
	var subs []SubscriptionFact
	for _, sub := range f.Subscriptions {
		if lo.Contains(BillableSubscriptionStatuses, sub.Status) {
			subs = append(subs, sub)
		}
	}

	if outcome, ok := recordedOutcome(f, subs); ok {
		return outcome
	}

	if len(subs) == 0 {
		if f.OnNone == OnNoneCreate {
			return SubscriptionOutcome{Kind: OutcomeCreate}
		}
		return failOutcome(ErrorCodeNoSubscription, fmt.Sprintf("Customer %s has no active subscription.", f.CustomerID))
	}

	if len(subs) > 1 {
		return failOutcome(ErrorCodeAmbiguousSubscription, fmt.Sprintf("Customer %s has more than one active, trialing, paused or incomplete subscription.", f.CustomerID))
	}

	return decideOne(f, subs[0])
}

func decideOne(f SubscriptionFacts, sub SubscriptionFact) SubscriptionOutcome {
	paused := sub.Status == types.SubscriptionStatusPaused ||
		sub.PauseStatus == types.PauseStatusActive ||
		sub.PauseStatus == types.PauseStatusScheduled
	if paused {
		return failOutcome(ErrorCodeSubscriptionPaused, fmt.Sprintf("Subscription %s is paused. Resume it, then run the workflow again.", sub.ID))
	}

	if sub.Status == types.SubscriptionStatusIncomplete {
		return failOutcome(ErrorCodeSubscriptionNotActive, fmt.Sprintf("Subscription %s is incomplete. Complete its first payment, then run the workflow again.", sub.ID))
	}

	pending := sub.PendingCancellation || sub.PendingPlanChangeTo != ""
	if sub.PlanID == f.PlanID && !pending {
		return SubscriptionOutcome{Kind: OutcomeUnchanged, SubscriptionID: sub.ID}
	}

	supersede := false
	if pending {
		if sub.PendingCancellation || sub.PendingPlanChangeTo != f.PlanID {
			return failOutcome(ErrorCodePendingChange, fmt.Sprintf("Subscription %s has a scheduled change or cancellation. Cancel it, then run the workflow again.", sub.ID))
		}

		if f.ChangeAt == types.ScheduleTypePeriodEnd {
			return SubscriptionOutcome{Kind: OutcomeScheduled, SubscriptionID: sub.ID}
		}
		supersede = true
	}

	if sub.HasPhases {
		return failOutcome(ErrorCodeSubscriptionHasPhases, fmt.Sprintf("Subscription %s has phases and can't change plan in a workflow.", sub.ID))
	}

	return SubscriptionOutcome{Kind: OutcomeChange, SubscriptionID: sub.ID, PreviousPlanID: sub.PlanID, Supersede: supersede}
}

// recordedOutcome reports a recorded decision once the subscriptions show it applied.
func recordedOutcome(f SubscriptionFacts, subs []SubscriptionFact) (SubscriptionOutcome, bool) {
	if f.Recorded == nil || len(subs) != 1 {
		return SubscriptionOutcome{}, false
	}
	sub := subs[0]

	switch f.Recorded.Decision {
	case DecisionCreated:
		if sub.PlanID == f.PlanID {
			return SubscriptionOutcome{Kind: OutcomeCreated, SubscriptionID: sub.ID}, true
		}
	case DecisionChanged:
		if sub.ID == f.Recorded.SubscriptionID && sub.PlanID == f.PlanID {
			return SubscriptionOutcome{Kind: OutcomeChanged, SubscriptionID: sub.ID, PreviousPlanID: f.Recorded.PreviousPlanID}, true
		}
	case DecisionScheduled:
		if sub.ID == f.Recorded.SubscriptionID && sub.PendingPlanChangeTo == f.PlanID {
			return SubscriptionOutcome{Kind: OutcomeScheduled, SubscriptionID: sub.ID}, true
		}
	}

	return SubscriptionOutcome{}, false
}

func failOutcome(code ErrorCode, message string) SubscriptionOutcome {
	return SubscriptionOutcome{Kind: OutcomeFail, Err: &StepError{Code: code, Message: message}}
}
