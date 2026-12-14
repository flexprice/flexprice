package workflowdef

import (
	"slices"

	"github.com/cockroachdb/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/invopop/jsonschema"
	"github.com/samber/lo"
)

const ReplaceAny = "any"

type EnsureCustomerInput struct {
	ExternalID string `json:"external_id" validate:"required" jsonschema:"title=External customer id"`
	Name       string `json:"name,omitempty" jsonschema:"title=Name,description=Defaults to the external id"`
	Email      string `json:"email,omitempty" validate:"omitempty,email" jsonschema:"title=Email,format=email"`
}

func (in *EnsureCustomerInput) Validate() error {
	return validateStruct(in).Err()
}

type EnsureCustomerOutput struct {
	CustomerID string `json:"customer_id" jsonschema:"title=Customer id"`
}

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
	fieldErrors := validateStruct(in)

	fieldErrors = checkEnum(fieldErrors, "change.change_at", in.Change.ChangeAt, types.ScheduleTypeValues)
	fieldErrors = checkEnum(fieldErrors, "change.proration_behavior", in.Change.ProrationBehavior, types.ProrationBehaviorValues)

	if in.Change.ChangeAt == types.ScheduleTypePeriodEnd && in.Change.ProrationBehavior == types.ProrationBehaviorCreateProrations {
		fieldErrors = append(fieldErrors, NewFieldError("change", "can't use change_at end_of_period with proration_behavior create_prorations."))
	}

	if in.Create != nil {
		fieldErrors = checkEnum(fieldErrors, "create.billing_cycle", in.Create.BillingCycle, types.BillingCycleValues)
		fieldErrors = checkEnum(fieldErrors, "create.billing_period", in.Create.BillingPeriod, subscriptionBillingPeriods)
		fieldErrors = checkEnum(fieldErrors, "create.collection_method", in.Create.CollectionMethod, types.CollectionMethodValues)
		fieldErrors = checkPaymentTerms(fieldErrors, in.Create)
	}

	return fieldErrors.Err()
}

// checkPaymentTerms checks the payment terms the way subscription create does.
func checkPaymentTerms(fieldErrors FieldErrors, c *SubscriptionCreate) FieldErrors {
	termsType := lo.FromPtr(c.PaymentTermsType)

	// A type taken from a run input is checked at run time, but a day count outside the DAYS range fits no type.
	if termsType == "" && c.PaymentTermsDays != nil {
		if _, err := types.NewPaymentTerms(types.PaymentTermsTypeDays, c.PaymentTermsDays); err != nil {
			fieldErrors = append(fieldErrors, NewFieldError("create.payment_terms_days", errors.FlattenHints(err)))
		}
	}

	if termsType != "" && !slices.Contains(types.PaymentTermsTypeValues, termsType) {
		return checkEnum(fieldErrors, "create.payment_terms_type", termsType, types.PaymentTermsTypeValues)
	}

	if _, err := types.ResolvePaymentTerms(nil, c.PaymentTermsType, c.PaymentTermsDays); err != nil {
		path := "create.payment_terms_days"
		if termsType == "" {
			path = "create.payment_terms_type"
		}
		return append(fieldErrors, NewFieldError(path, errors.FlattenHints(err)))
	}
	return fieldErrors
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

type EnsureSubscriptionOutput struct {
	SubscriptionID string `json:"subscription_id" jsonschema:"title=Subscription id"`
}

// IfInput describes the fields of an if step for the dashboard.
type IfInput struct {
	Condition string `json:"condition" jsonschema:"title=Condition,description=CEL expression over input and steps"`
}
