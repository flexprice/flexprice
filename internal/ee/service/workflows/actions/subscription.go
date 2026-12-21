package actions

import (
	"fmt"
	"slices"

	"github.com/cockroachdb/errors"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/invopop/jsonschema"
	"github.com/samber/lo"
)

func subscriptionActions() []*Action {
	return []*Action{
		{
			Name:         "change_plan",
			Kind:         types.WorkflowActionKindAction,
			Category:     types.WorkflowActionCategorySubscription,
			Title:        "Change plan",
			Description:  "Puts the customer on the plan: creates, changes or leaves the subscription as it is.",
			ActivityName: "ChangePlanActivity",
			StartToClose: defaultStartToClose,
			Retry:        defaultRetry,
			Entities:     []types.Entity{types.EntitySubscription},
			input:        func() any { return &ChangePlanInput{} },
			output:       func() any { return &ChangePlanOutput{} },
		},
	}
}

const ReplaceAny = "any"

// ChangePlanInput is flat: currency to payment terms apply only when the customer has no subscription.
type ChangePlanInput struct {
	CustomerID        string                  `json:"customer_id" validate:"required" jsonschema:"title=Customer" jsonschema_extras:"x-entity=customer"`
	PlanID            string                  `json:"plan_id" validate:"required" jsonschema:"title=Target plan" jsonschema_extras:"x-entity=plan"`
	Replace           string                  `json:"replace,omitempty" validate:"omitempty,oneof=any" jsonschema:"title=Subscription to replace,enum=any,default=any"`
	ChangeAt          types.ScheduleType      `json:"change_at,omitempty" jsonschema:"title=When,default=immediate"`
	ProrationBehavior types.ProrationBehavior `json:"proration_behavior" validate:"required" jsonschema:"title=Proration"`

	Currency         string                  `json:"currency" validate:"required,len=3" jsonschema:"title=Currency,description=For a new subscription,minLength=3,maxLength=3" jsonschema_extras:"x-format=currency"`
	BillingCycle     types.BillingCycle      `json:"billing_cycle,omitempty" jsonschema:"title=Billing cycle,description=For a new subscription,default=anniversary"`
	BillingPeriod    types.BillingPeriod     `json:"billing_period" validate:"required" jsonschema:"title=Billing period,description=For a new subscription"`
	CollectionMethod types.CollectionMethod  `json:"collection_method,omitempty" jsonschema:"title=Collection method,description=For a new subscription,default=charge_automatically"`
	PaymentTermsType *types.PaymentTermsType `json:"payment_terms_type,omitempty" jsonschema:"title=Payment terms,description=For a new subscription; omit to use the tenant's"`
	PaymentTermsDays *int                    `json:"payment_terms_days,omitempty" jsonschema:"title=Payment terms days,description=Only with DAYS,minimum=1,maximum=365"`
}

func (in *ChangePlanInput) Validate() error {
	fieldErrors := validateStruct(in)

	fieldErrors = checkEnum(fieldErrors, "change_at", in.ChangeAt, types.ScheduleTypeValues)
	fieldErrors = checkEnum(fieldErrors, "proration_behavior", in.ProrationBehavior, types.ProrationBehaviorValues)

	if in.ChangeAt == types.ScheduleTypePeriodEnd && in.ProrationBehavior == types.ProrationBehaviorCreateProrations {
		fieldErrors = append(fieldErrors, ierr.NewFieldError("proration_behavior", "can't be create_prorations with change_at end_of_period."))
	}

	fieldErrors = checkEnum(fieldErrors, "billing_cycle", in.BillingCycle, types.BillingCycleValues)
	fieldErrors = checkEnum(fieldErrors, "billing_period", in.BillingPeriod, types.SubscriptionBillingPeriodValues)
	fieldErrors = checkEnum(fieldErrors, "collection_method", in.CollectionMethod, types.CollectionMethodValues)
	fieldErrors = checkPaymentTerms(fieldErrors, in)

	return fieldErrors.Err()
}

// checkPaymentTerms checks the payment terms the way subscription create does.
func checkPaymentTerms(fieldErrors ierr.FieldErrors, in *ChangePlanInput) ierr.FieldErrors {
	termsType := lo.FromPtr(in.PaymentTermsType)

	// A type taken from a run input is checked at run time, but a day count outside the DAYS range fits no type.
	if termsType == "" && in.PaymentTermsDays != nil {
		if _, err := types.NewPaymentTerms(types.PaymentTermsTypeDays, in.PaymentTermsDays); err != nil {
			fieldErrors = append(fieldErrors, ierr.NewFieldError("payment_terms_days", errors.FlattenHints(err)))
		}
	}

	if termsType != "" && !slices.Contains(types.PaymentTermsTypeValues, termsType) {
		return checkEnum(fieldErrors, "payment_terms_type", termsType, types.PaymentTermsTypeValues)
	}

	if _, err := types.ResolvePaymentTerms(nil, in.PaymentTermsType, in.PaymentTermsDays); err != nil {
		path := "payment_terms_days"
		if termsType == "" {
			path = "payment_terms_type"
		}
		return append(fieldErrors, ierr.NewFieldError(path, errors.FlattenHints(err)))
	}
	return fieldErrors
}

func (ChangePlanInput) JSONSchemaExtend(s *jsonschema.Schema) {
	if period, ok := s.Properties.Get("billing_period"); ok {
		period.Enum = lo.Map(types.SubscriptionBillingPeriodValues, func(p types.BillingPeriod, _ int) any { return p })
	}
}

type ChangePlanOutput struct {
	SubscriptionID string `json:"subscription_id" jsonschema:"title=Subscription id"`
}

// OutcomeKind is what change_plan does with the customer's subscriptions.
type OutcomeKind string

const (
	OutcomeCreate    OutcomeKind = "create"
	OutcomeChange    OutcomeKind = "change"
	OutcomeUnchanged OutcomeKind = "unchanged"
	OutcomeScheduled OutcomeKind = "scheduled"
	OutcomeFail      OutcomeKind = "fail"
)

// SubscriptionFacts is what change_plan decides from.
type SubscriptionFacts struct {
	CustomerID    string
	Subscriptions []SubscriptionFact
	PlanID        string
	ChangeAt      types.ScheduleType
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
}

// SubscriptionOutcome is the decision of change_plan.
type SubscriptionOutcome struct {
	Kind           OutcomeKind
	SubscriptionID string
	// Supersede cancels a pending change to the same plan so the change applies now.
	Supersede bool
	Err       *StepError
}

// DecideSubscription decides what change_plan does; a retry decides again from the current subscriptions.
func DecideSubscription(f SubscriptionFacts) SubscriptionOutcome {
	var subs []SubscriptionFact
	for _, sub := range f.Subscriptions {
		if lo.Contains(types.BillableSubscriptionStatuses(), sub.Status) {
			subs = append(subs, sub)
		}
	}

	if len(subs) == 0 {
		return SubscriptionOutcome{Kind: OutcomeCreate}
	}

	if len(subs) > 1 {
		return failOutcome(fmt.Sprintf("Customer %s has more than one active, trialing, paused or incomplete subscription. Cancel all but one, then run the workflow again.", f.CustomerID))
	}

	return decideOne(f, subs[0])
}

func decideOne(f SubscriptionFacts, sub SubscriptionFact) SubscriptionOutcome {
	if sub.Status == types.SubscriptionStatusPaused || sub.PauseStatus == types.PauseStatusActive {
		return failOutcome(fmt.Sprintf("Subscription %s is paused. Resume it, then run the workflow again.", sub.ID))
	}
	if sub.PauseStatus == types.PauseStatusScheduled {
		return failOutcome(fmt.Sprintf("Subscription %s has a scheduled pause. Cancel it, then run the workflow again.", sub.ID))
	}

	if sub.Status == types.SubscriptionStatusIncomplete {
		return failOutcome(fmt.Sprintf("Subscription %s is incomplete. Complete its first payment, then run the workflow again.", sub.ID))
	}

	pending := sub.PendingCancellation || sub.PendingPlanChangeTo != ""
	if sub.PlanID == f.PlanID && !pending {
		return SubscriptionOutcome{Kind: OutcomeUnchanged, SubscriptionID: sub.ID}
	}

	supersede := false
	if pending {
		if sub.PendingCancellation || sub.PendingPlanChangeTo != f.PlanID {
			return failOutcome(fmt.Sprintf("Subscription %s has a scheduled change or cancellation. Cancel it, then run the workflow again.", sub.ID))
		}

		if f.ChangeAt == types.ScheduleTypePeriodEnd {
			return SubscriptionOutcome{Kind: OutcomeScheduled, SubscriptionID: sub.ID}
		}
		supersede = true
	}

	if sub.HasPhases {
		return failOutcome(fmt.Sprintf("Subscription %s has phases and can't change plan in a workflow.", sub.ID))
	}

	return SubscriptionOutcome{Kind: OutcomeChange, SubscriptionID: sub.ID, Supersede: supersede}
}

func failOutcome(message string) SubscriptionOutcome {
	return SubscriptionOutcome{Kind: OutcomeFail, Err: &StepError{Message: message}}
}
