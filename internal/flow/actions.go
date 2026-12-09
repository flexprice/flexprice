package flow

import (
	"slices"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/invopop/jsonschema"
	"github.com/samber/lo"
)

const (
	DecisionCreated   = "created"
	DecisionExisting  = "existing"
	DecisionChanged   = "changed"
	DecisionScheduled = "scheduled"
	DecisionUnchanged = "unchanged"
)

const ReplaceAny = "any"

// EnsureCustomerInput is the input of ensure_customer.
type EnsureCustomerInput struct {
	ExternalID string `json:"external_id" validate:"required" jsonschema:"title=External customer id"`
	Name       string `json:"name,omitempty" jsonschema:"title=Name,description=Defaults to the external id"`
	Email      string `json:"email,omitempty" validate:"omitempty,email" jsonschema:"title=Email,format=email"`
}

func (in *EnsureCustomerInput) Validate() error {
	return validateStruct(in).Err()
}

// EnsureCustomerOutput is the output of ensure_customer.
type EnsureCustomerOutput struct {
	CustomerID string `json:"customer_id" jsonschema:"title=Customer id"`
	Decision   string `json:"decision" jsonschema:"title=Decision,enum=created,enum=existing"`
}

// EnsureSubscriptionInput is the input of ensure_subscription.
type EnsureSubscriptionInput struct {
	CustomerID string              `json:"customer_id" validate:"required" jsonschema:"title=Customer" jsonschema_extras:"x-entity=customer"`
	PlanID     string              `json:"plan_id" validate:"required" jsonschema:"title=Target plan" jsonschema_extras:"x-entity=plan"`
	Replace    string              `json:"replace,omitempty" validate:"omitempty,oneof=any" jsonschema:"title=Subscription to replace,enum=any,default=any"`
	Change     SubscriptionChange  `json:"change" jsonschema:"title=Change"`
	Create     *SubscriptionCreate `json:"create" validate:"required" jsonschema:"title=New subscription"`
}

// SubscriptionChange says how an existing subscription moves to the plan.
type SubscriptionChange struct {
	ChangeAt          types.ScheduleType      `json:"change_at,omitempty" jsonschema:"title=When,default=immediate"`
	ProrationBehavior types.ProrationBehavior `json:"proration_behavior" validate:"required" jsonschema:"title=Proration"`
}

// SubscriptionCreate says how a new subscription is created.
type SubscriptionCreate struct {
	Currency      string              `json:"currency" validate:"required,len=3" jsonschema:"title=Currency,minLength=3,maxLength=3" jsonschema_extras:"x-format=currency"`
	BillingCycle  types.BillingCycle  `json:"billing_cycle,omitempty" jsonschema:"title=Billing cycle,default=anniversary"`
	BillingPeriod types.BillingPeriod `json:"billing_period" validate:"required" jsonschema:"title=Billing period"`

	CollectionMethod types.CollectionMethod  `json:"collection_method,omitempty" jsonschema:"title=Collection method,default=charge_automatically"`
	PaymentTermsType *types.PaymentTermsType `json:"payment_terms_type,omitempty" jsonschema:"title=Payment terms,description=Omit to use the tenant's"`
	PaymentTermsDays *int                    `json:"payment_terms_days,omitempty" jsonschema:"title=Payment terms days,description=Only with DAYS,minimum=1,maximum=365"`
}

// subscriptionBillingPeriods leaves out ONETIME, which a subscription can't use.
var subscriptionBillingPeriods = lo.Without(types.BillingPeriodValues, types.BILLING_PERIOD_ONETIME)

func (in *EnsureSubscriptionInput) Validate() error {
	problems := validateStruct(in)

	problems = appendEnumProblem(problems, "change.change_at", in.Change.ChangeAt, types.ScheduleTypeValues)
	problems = appendEnumProblem(problems, "change.proration_behavior", in.Change.ProrationBehavior, types.ProrationBehaviorValues)

	if in.Change.ChangeAt == types.ScheduleTypePeriodEnd && in.Change.ProrationBehavior == types.ProrationBehaviorCreateProrations {
		problems = append(problems, NewProblem("change", "can't use change_at end_of_period with proration_behavior create_prorations."))
	}

	if in.Create != nil {
		problems = appendEnumProblem(problems, "create.billing_cycle", in.Create.BillingCycle, types.BillingCycleValues)
		problems = appendEnumProblem(problems, "create.billing_period", in.Create.BillingPeriod, subscriptionBillingPeriods)
		problems = appendEnumProblem(problems, "create.collection_method", in.Create.CollectionMethod, types.CollectionMethodValues)
		problems = appendPaymentTermsProblem(problems, in.Create)
	}

	return problems.Err()
}

// appendPaymentTermsProblem checks the payment terms the way subscription create does.
func appendPaymentTermsProblem(problems Problems, c *SubscriptionCreate) Problems {
	termsType := lo.FromPtr(c.PaymentTermsType)
	if termsType != "" && !slices.Contains(types.PaymentTermsTypeValues, termsType) {
		return appendEnumProblem(problems, "create.payment_terms_type", termsType, types.PaymentTermsTypeValues)
	}

	if _, err := types.ResolvePaymentTerms(nil, c.PaymentTermsType, c.PaymentTermsDays); err != nil {
		path := "create.payment_terms_days"
		if termsType == "" {
			path = "create.payment_terms_type"
		}
		return append(problems, NewProblem(path, "is invalid: "+errors.FlattenHints(err)+"."))
	}
	return problems
}

func (EnsureSubscriptionInput) JSONSchemaExtend(s *jsonschema.Schema) {
	create, ok := s.Properties.Get("create")
	if !ok {
		return
	}

	if period, ok := create.Properties.Get("billing_period"); ok {
		period.Enum = lo.Map(subscriptionBillingPeriods, func(p types.BillingPeriod, _ int) any { return p })
	}
}

// EnsureSubscriptionOutput is the output of ensure_subscription.
type EnsureSubscriptionOutput struct {
	SubscriptionID   string     `json:"subscription_id" jsonschema:"title=Subscription id"`
	PreviousPlanID   string     `json:"previous_plan_id,omitempty" jsonschema:"title=Previous plan id"`
	Decision         string     `json:"decision" jsonschema:"title=Decision,enum=created,enum=changed,enum=scheduled,enum=unchanged"`
	CurrentPeriodEnd *time.Time `json:"current_period_end,omitempty" jsonschema:"title=Current period end"`
}

// IfInput describes the fields of an if step for the dashboard.
type IfInput struct {
	Condition string `json:"condition" jsonschema:"title=Condition,description=CEL expression over input and steps"`
}
