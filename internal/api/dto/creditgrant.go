package dto

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/domain/creditgrant"
	domainCreditGrantApplication "github.com/flexprice/flexprice/internal/domain/creditgrantapplication"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
)

// CreateCreditGrantRequest represents the request to create a new credit grant
type CreateCreditGrantRequest struct {
	Name                   string                               `json:"name" binding:"required"`
	Scope                  types.CreditGrantScope               `json:"scope" binding:"required"`
	PlanID                 *string                              `json:"plan_id,omitempty"`
	SubscriptionID         *string                              `json:"subscription_id,omitempty"`
	AddonID                *string                              `json:"addon_id,omitempty"`
	Credits                decimal.Decimal                      `json:"credits" binding:"required" swaggertype:"string"`
	Cadence                types.CreditGrantCadence             `json:"cadence" binding:"required"`
	Period                 *types.CreditGrantPeriod             `json:"period,omitempty"`
	PeriodCount            *int                                 `json:"period_count,omitempty"`
	ExpirationType         types.CreditGrantExpiryType          `json:"expiration_type,omitempty"`
	ExpirationDuration     *int                                 `json:"expiration_duration,omitempty"`
	ExpirationDurationUnit *types.CreditGrantExpiryDurationUnit `json:"expiration_duration_unit,omitempty"`
	Priority               *int                                 `json:"priority,omitempty"`
	Metadata               types.Metadata                       `json:"metadata,omitempty"`
	CreditGrantAnchor      *time.Time                           `json:"-"`
	StartDate              *time.Time                           `json:"start_date,omitempty"`
	EndDate                *time.Time                           `json:"end_date,omitempty"`

	// ProrationBehavior applies to SUBSCRIPTION scope only. create_prorations scales the first
	// application to the rest of the current billing period and puts later ones on the
	// subscription's billing dates, when the grant recurs on the subscription's billing period.
	ProrationBehavior types.ProrationBehavior `json:"proration_behavior,omitempty"`

	// amount in the currency =  number of credits * conversion_rate
	// ex if conversion_rate is 1, then 1 USD = 1 credit
	// ex if conversion_rate is 2, then 1 USD = 0.5 credits
	// ex if conversion_rate is 0.5, then 1 USD = 2 credits
	ConversionRate *decimal.Decimal `json:"conversion_rate,omitempty" swaggertype:"string"`

	// topup_conversion_rate is the conversion rate for the topup to the currency
	// ex if topup_conversion_rate is 1, then 1 USD = 1 credit
	// ex if topup_conversion_rate is 2, then 1 USD = 0.5 credits
	// ex if topup_conversion_rate is 0.5, then 1 USD = 2 credits
	TopupConversionRate *decimal.Decimal `json:"topup_conversion_rate,omitempty" swaggertype:"string"`

	// FirstPeriodProration, when set, scales the first application's credits to the
	// portion of the billing period the grant actually covers.
	FirstPeriodProration *FirstPeriodProration `json:"-"`

	// FromTemplate marks a copy of a stored plan or addon grant, which may be older than a rule Validate now enforces.
	FromTemplate bool `json:"-"`
}

// NewSubscriptionScopedCreditGrantRequest maps a plan-scoped credit grant to the
// subscription-scoped request that materialises it. Subscription creation and plan
// change both build the request here so the two paths cannot drift apart.
func NewSubscriptionScopedCreditGrantRequest(
	cg *CreditGrantResponse,
	subscriptionID string,
	planID string,
) CreateCreditGrantRequest {
	return CreateCreditGrantRequest{
		Name:                   cg.Name,
		Scope:                  types.CreditGrantScopeSubscription,
		Credits:                cg.Credits,
		Cadence:                cg.Cadence,
		ExpirationType:         cg.ExpirationType,
		Priority:               cg.Priority,
		SubscriptionID:         lo.ToPtr(subscriptionID),
		Period:                 cg.Period,
		PlanID:                 lo.ToPtr(planID),
		ExpirationDuration:     cg.ExpirationDuration,
		ExpirationDurationUnit: cg.ExpirationDurationUnit,
		Metadata:               cg.Metadata,
		PeriodCount:            cg.PeriodCount,
		ConversionRate:         cg.ConversionRate,
		TopupConversionRate:    cg.TopupConversionRate,
		FromTemplate:           true,
	}
}

// FirstPeriodProration describes the billing period a mid-cycle grant lands in.
// It is consumed once, when the first credit grant application is created, and is
// deliberately never persisted on the grant: every later period is a whole period
// and must grant the full amount.
type FirstPeriodProration struct {
	// PeriodEnd is the end of the subscription billing period containing the grant.
	PeriodEnd time.Time

	// ProrationDate is when coverage begins, e.g. the addon attach date.
	ProrationDate time.Time

	// Source labels the trigger in audit metadata, e.g. "addon_attach".
	Source string

	// Prorate scales the first application to [ProrationDate, PeriodEnd). Without it the first
	// application grants in full and only the alignment to billing dates applies.
	Prorate bool
}

// UpdateCreditGrantRequest represents the request to update an existing credit grant
type UpdateCreditGrantRequest struct {
	Name     *string         `json:"name,omitempty"`
	Metadata *types.Metadata `json:"metadata,omitempty"`
	EndDate  *time.Time      `json:"end_date,omitempty"`
}

// Validate validates the update credit grant request
func (r *UpdateCreditGrantRequest) Validate() error {
	if err := validator.ValidateRequest(r); err != nil {
		return err
	}

	if r.EndDate != nil {
		if r.EndDate.Before(clock.Now()) {
			return errors.NewError("end_date cannot be in the past").
				WithHint("Please provide a valid end date").
				WithReportableDetails(map[string]interface{}{
					"end_date": r.EndDate,
				}).
				Mark(errors.ErrValidation)
		}
	}
	return nil
}

type CreditGrantResponse struct {
	*creditgrant.CreditGrant
}

// ListCreditGrantsResponse represents a paginated list of credit grants
type ListCreditGrantsResponse = types.ListResponse[*CreditGrantResponse] // @name ListCreditGrantsResponse

// Validate validates the create credit grant request
func (r *CreateCreditGrantRequest) Validate() error {
	if err := validator.ValidateRequest(r); err != nil {
		return err
	}

	if r.Name == "" {
		return errors.NewError("name is required").
			WithHint("Please provide a name for the credit grant").
			Mark(errors.ErrValidation)
	}

	if err := r.Scope.Validate(); err != nil {
		return err
	}

	// Validate based on scope
	switch r.Scope {
	case types.CreditGrantScopePlan:
		if r.PlanID == nil || *r.PlanID == "" {
			return errors.NewError("plan_id is required for PLAN-scoped grants").
				WithHint("Please provide a valid plan ID").
				WithReportableDetails(map[string]interface{}{
					"scope": r.Scope,
				}).
				Mark(errors.ErrValidation)
		}
		// For plan-scoped grants, StartDate and EndDate are not allowed
		if r.StartDate != nil || r.EndDate != nil {
			return errors.NewError("start_date and end_date are not allowed for PLAN-scoped grants").
				WithHint("Start date and end date are not allowed for PLAN-scoped grants").
				WithReportableDetails(map[string]interface{}{
					"scope": r.Scope,
				}).
				Mark(errors.ErrValidation)
		}
	case types.CreditGrantScopeSubscription:
		if r.SubscriptionID == nil || *r.SubscriptionID == "" {
			return errors.NewError("subscription_id is required for SUBSCRIPTION-scoped grants").
				WithHint("Please provide a valid subscription ID").
				WithReportableDetails(map[string]interface{}{
					"scope": r.Scope,
				}).
				Mark(errors.ErrValidation)
		}
		// StartDate is required for subscription-scoped grants
		if r.StartDate == nil {
			return errors.NewError("start_date is required for SUBSCRIPTION-scoped grants").
				WithHint("Please provide a start date for the credit grant").
				WithReportableDetails(map[string]interface{}{
					"scope": r.Scope,
				}).
				Mark(errors.ErrValidation)
		}

		// If EndDate is provided, it must be >= StartDate
		if r.EndDate != nil && r.EndDate.Before(lo.FromPtr(r.StartDate)) {
			return errors.NewError("end_date cannot be before start_date").
				WithHint("Credit grant end date must be on or after the start date").
				WithReportableDetails(map[string]interface{}{
					"start_date": r.StartDate,
					"end_date":   r.EndDate,
				}).
				Mark(errors.ErrValidation)
		}
		// Credit grant anchor cannot be before start date
		if r.CreditGrantAnchor != nil && r.StartDate != nil && r.CreditGrantAnchor.Before(*r.StartDate) {
			return errors.NewError("credit_grant_anchor cannot be before start_date").
				WithHint("Credit grant anchor must be on or after the start date").
				WithReportableDetails(map[string]interface{}{
					"start_date":          r.StartDate,
					"credit_grant_anchor": r.CreditGrantAnchor,
				}).
				Mark(errors.ErrValidation)
		}
	case types.CreditGrantScopeAddon:
		if r.AddonID == nil || *r.AddonID == "" {
			return errors.NewError("addon_id is required for ADDON-scoped grants").
				WithHint("Please provide a valid addon ID").
				WithReportableDetails(map[string]interface{}{
					"scope": r.Scope,
				}).
				Mark(errors.ErrValidation)
		}
		// ADDON-scoped grants are templates (like PLAN): start/end dates are not allowed
		if r.StartDate != nil || r.EndDate != nil {
			return errors.NewError("start_date and end_date are not allowed for ADDON-scoped grants").
				WithHint("Start date and end date are not allowed for ADDON-scoped grants").
				WithReportableDetails(map[string]interface{}{
					"scope": r.Scope,
				}).
				Mark(errors.ErrValidation)
		}
	default:
		return errors.NewError("invalid scope").
			WithHint("Scope must be one of PLAN, SUBSCRIPTION or ADDON").
			WithReportableDetails(map[string]interface{}{
				"scope": r.Scope,
			}).
			Mark(errors.ErrValidation)
	}

	if r.Credits.LessThanOrEqual(decimal.Zero) {
		return errors.NewError("credits must be greater than zero").
			WithHint("Please provide a positive credits").
			WithReportableDetails(map[string]interface{}{
				"credits": r.Credits,
			}).
			Mark(errors.ErrValidation)
	}

	if err := r.Cadence.Validate(); err != nil {
		return err
	}

	if err := r.ExpirationType.Validate(); err != nil {
		return err
	}

	// Validate based on cadence
	if r.Cadence == types.CreditGrantCadenceRecurring {
		if r.Period == nil || lo.FromPtr(r.Period) == "" {
			return errors.NewError("period is required for RECURRING cadence").
				WithHint("Please provide a valid period (e.g., MONTHLY, YEARLY)").
				WithReportableDetails(map[string]interface{}{
					"cadence": r.Cadence,
				}).
				Mark(errors.ErrValidation)
		}

		if err := r.Period.Validate(); err != nil {
			return err
		}

		if r.PeriodCount == nil || lo.FromPtr(r.PeriodCount) <= 0 {
			return errors.NewError("period_count is required for RECURRING cadence").
				WithHint("Please provide a valid period_count").
				WithReportableDetails(map[string]interface{}{
					"period_count": lo.FromPtr(r.PeriodCount),
				}).
				Mark(errors.ErrValidation)
		}
	}

	if err := r.ExpirationType.Validate(); err != nil {
		return err
	}

	if r.ExpirationType == types.CreditGrantExpiryTypeDuration {

		if r.ExpirationDurationUnit == nil {
			return errors.NewError("expiration_duration_unit is required for DURATION expiration type").
				WithHint("Please provide a valid expiration duration unit").
				WithReportableDetails(map[string]interface{}{
					"expiration_type": r.ExpirationType,
				}).
				Mark(errors.ErrValidation)
		}

		if err := r.ExpirationDurationUnit.Validate(); err != nil {
			return err
		}

		if r.ExpirationDuration == nil || lo.FromPtr(r.ExpirationDuration) <= 0 {
			return errors.NewError("expiration_duration is required for DURATION expiration type").
				WithHint("Please provide a valid expiration duration").
				WithReportableDetails(map[string]interface{}{
					"expiration_type": r.ExpirationType,
				}).
				Mark(errors.ErrValidation)
		}

	}

	if r.ConversionRate != nil {
		if r.ConversionRate.LessThanOrEqual(decimal.Zero) {
			return errors.NewError("conversion_rate must be greater than zero").
				WithHint("Please provide a positive conversion rate").
				Mark(errors.ErrValidation)
		}
	}

	if r.TopupConversionRate != nil {
		if r.TopupConversionRate.LessThanOrEqual(decimal.Zero) {
			return errors.NewError("topup_conversion_rate must be greater than zero").
				WithHint("Please provide a positive topup conversion rate").
				Mark(errors.ErrValidation)
		}
	}

	if !r.FromTemplate && r.Priority != nil && *r.Priority < 0 {
		return errors.NewError("priority must be greater than or equal to 0").
			WithHint("Priority must be a non-negative integer").
			Mark(errors.ErrValidation)
	}

	return nil
}

// ToCreditGrant converts CreateCreditGrantRequest to domain CreditGrant
func (r *CreateCreditGrantRequest) ToCreditGrant(ctx context.Context) *creditgrant.CreditGrant {
	cg := &creditgrant.CreditGrant{
		ID:             types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CREDIT_GRANT),
		Name:           r.Name,
		Scope:          r.Scope,
		Credits:        r.Credits,
		Cadence:        r.Cadence,
		ExpirationType: r.ExpirationType,
		EnvironmentID:  types.GetEnvironmentID(ctx),
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}

	// Set fields based on scope
	switch r.Scope {
	case types.CreditGrantScopePlan:
		cg.PlanID = r.PlanID
		// For PLAN scope, these fields must be nil
		cg.SubscriptionID = nil
		cg.StartDate = nil
		cg.EndDate = nil
		cg.CreditGrantAnchor = nil

	case types.CreditGrantScopeSubscription:
		cg.SubscriptionID = r.SubscriptionID
		cg.StartDate = r.StartDate
		// Set optional fields if provided
		if r.EndDate != nil {
			cg.EndDate = r.EndDate
		}
		if r.CreditGrantAnchor != nil {
			cg.CreditGrantAnchor = r.CreditGrantAnchor
		}
		// PlanID can be provided for subscription-scoped grants (provenance)
		if r.PlanID != nil {
			cg.PlanID = r.PlanID
		}
		// AddonID can be provided for subscription-scoped grants (provenance)
		if r.AddonID != nil {
			cg.AddonID = r.AddonID
		}

	case types.CreditGrantScopeAddon:
		cg.AddonID = r.AddonID
		// For ADDON scope (template), these fields must be nil
		cg.SubscriptionID = nil
		cg.PlanID = nil
		cg.StartDate = nil
		cg.EndDate = nil
		cg.CreditGrantAnchor = nil
	}

	// Set fields based on cadence
	if r.Cadence == types.CreditGrantCadenceRecurring {
		cg.Period = r.Period
		cg.PeriodCount = r.PeriodCount
	} else {
		// For ONETIME cadence, these fields must be nil
		cg.Period = nil
		cg.PeriodCount = nil
	}

	// Set fields based on expiration type
	if r.ExpirationType == types.CreditGrantExpiryTypeDuration {
		cg.ExpirationDuration = r.ExpirationDuration
		cg.ExpirationDurationUnit = r.ExpirationDurationUnit
	} else {
		// For NEVER or BILLING_CYCLE, these fields must be nil
		cg.ExpirationDuration = nil
		cg.ExpirationDurationUnit = nil
	}

	// Set optional fields only if provided
	if r.Priority != nil {
		cg.Priority = r.Priority
	}
	if len(r.Metadata) > 0 {
		cg.Metadata = r.Metadata
	}

	// Set conversion rates if provided
	if r.ConversionRate != nil {
		cg.ConversionRate = r.ConversionRate
	}
	if r.TopupConversionRate != nil {
		cg.TopupConversionRate = r.TopupConversionRate
	}

	return cg
}

type ProcessScheduledCreditGrantApplicationsResponse struct {
	SuccessApplicationsCount int `json:"success_applications_count"`
	FailedApplicationsCount  int `json:"failed_applications_count"`
	TotalApplicationsCount   int `json:"total_applications_count"`
}

// CreditGrantApplicationResponse represents the response for a credit grant application
type CreditGrantApplicationResponse struct {
	*domainCreditGrantApplication.CreditGrantApplication
}

// ListCreditGrantApplicationsResponse represents a paginated list of credit grant applications
type ListCreditGrantApplicationsResponse = types.ListResponse[*CreditGrantApplicationResponse] // @name ListCreditGrantApplicationsResponse

// CreateCreditGrantApplicationRequest represents the request to create a new credit grant application
type CreateCreditGrantApplicationRequest struct {
	CreditGrantID                   string                             `json:"credit_grant_id" binding:"required"`
	SubscriptionID                  string                             `json:"subscription_id"`
	ScheduledFor                    time.Time                          `json:"scheduled_for" binding:"required"`
	PeriodStart                     time.Time                          `json:"period_start" binding:"required"`
	PeriodEnd                       *time.Time                         `json:"period_end"`
	Credits                         decimal.Decimal                    `json:"credits" swaggertype:"string" binding:"required"`
	ApplicationReason               types.CreditGrantApplicationReason `json:"application_reason"`
	SubscriptionStatusAtApplication types.SubscriptionStatus           `json:"subscription_status_at_application"`
	IdempotencyKey                  string                             `json:"idempotency_key"`
	Metadata                        types.Metadata                     `json:"metadata,omitempty"`
}

// Validate validates the create credit grant application request
func (r *CreateCreditGrantApplicationRequest) Validate() error {

	if err := validator.ValidateRequest(r); err != nil {
		return err
	}

	if r.ScheduledFor.IsZero() {
		return errors.NewError("scheduled_for is required").
			WithHint("Please provide a valid scheduled date").
			Mark(errors.ErrValidation)
	}
	if r.PeriodStart.IsZero() {
		return errors.NewError("period_start is required").
			WithHint("Please provide a valid period start date").
			Mark(errors.ErrValidation)
	}
	if r.Credits.IsNegative() {
		return errors.NewError("credits cannot be negative").
			WithHint("Please provide a non-negative credits amount").
			Mark(errors.ErrValidation)
	}

	if err := r.ApplicationReason.Validate(); err != nil {
		return err
	}

	if err := r.SubscriptionStatusAtApplication.Validate(); err != nil {
		return err
	}

	if r.PeriodEnd != nil {
		if r.PeriodEnd.Before(r.PeriodStart) {
			return errors.NewError("period_end must be after period_start").
				WithReportableDetails(map[string]interface{}{
					"period_end":   r.PeriodEnd,
					"period_start": r.PeriodStart,
				}).
				WithHint("Please provide a valid period end and start").
				Mark(errors.ErrValidation)
		}
	}

	return nil
}

// ToCreditGrantApplication converts CreateCreditGrantApplicationRequest to domain CreditGrantApplication
func (r *CreateCreditGrantApplicationRequest) ToCreditGrantApplication(ctx context.Context) *domainCreditGrantApplication.CreditGrantApplication {
	return &domainCreditGrantApplication.CreditGrantApplication{
		ID:                              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CREDIT_GRANT_APPLICATION),
		CreditGrantID:                   r.CreditGrantID,
		SubscriptionID:                  r.SubscriptionID,
		ScheduledFor:                    r.ScheduledFor,
		PeriodStart:                     r.PeriodStart,
		PeriodEnd:                       r.PeriodEnd,
		ApplicationStatus:               types.ApplicationStatusPending,
		ApplicationReason:               r.ApplicationReason,
		SubscriptionStatusAtApplication: r.SubscriptionStatusAtApplication,
		Credits:                         r.Credits,
		IdempotencyKey:                  r.IdempotencyKey,
		Metadata:                        r.Metadata,
		RetryCount:                      0,
		FailureReason:                   nil,
		EnvironmentID:                   types.GetEnvironmentID(ctx),
		BaseModel:                       types.GetDefaultBaseModel(ctx),
	}
}

type CreateSubscriptionCreditGrantsRequest struct {
	Subscription *subscription.Subscription
	Grants       []CreateCreditGrantRequest
	StartDate    time.Time
	// EndDate caps recurring grants at a time-bounded (onetime) addon's boundary. Nil keeps
	// the subscription's own end.
	EndDate *time.Time
	// FirstPeriodProration scales the first grant to the part of the period it covers.
	FirstPeriodProration *FirstPeriodProration
}

func (r *CreateSubscriptionCreditGrantsRequest) Validate() error {
	if r.Subscription == nil {
		return errors.NewError("subscription is required to materialize credit grants").
			Mark(errors.ErrValidation)
	}

	return nil
}

// CancelFutureSubscriptionGrantsRequest represents the request to cancel future credit grants for a subscription
type CancelFutureSubscriptionGrantsRequest struct {
	SubscriptionID string     `json:"subscription_id" binding:"required"`
	EffectiveDate  *time.Time `json:"effective_date,omitempty"`
	// AddonIDs, when set, scopes cancellation to grants materialized from these addons
	// (via addon_id provenance). Leave empty to cancel all of the subscription's grants.
	AddonIDs []string `json:"addon_ids,omitempty"`
	// PlanID, when set, scopes cancellation to grants materialized from this plan
	// (via plan_id provenance), so a plan swap leaves addon-sourced grants alone.
	PlanID *string `json:"plan_id,omitempty"`
}

// Validate validates the cancel future subscription grants request
func (r *CancelFutureSubscriptionGrantsRequest) Validate() error {

	if err := validator.ValidateRequest(r); err != nil {
		return err
	}

	// EffectiveDate is optional; when omitted, DeleteCreditGrant defaults to now.
	// Past dates are valid (e.g. backdated immediate subscription cancellation).

	return nil
}

type DeleteCreditGrantRequest struct {
	// EffectiveDate is optional; when set (subscription scope) the grant end date is set to this time.
	EffectiveDate *time.Time `json:"effective_date,omitempty"`
	// CreditGrantID is set by the handler from the path param, not from the body.
	CreditGrantID string `json:"-"`
}

// Validate validates the delete credit grant request
func (r *DeleteCreditGrantRequest) Validate() error {

	if err := validator.ValidateRequest(r); err != nil {
		return err
	}

	if r.CreditGrantID == "" {
		return errors.NewError("credit_grant_id is required").
			WithHint("Please provide a valid credit grant ID").
			Mark(errors.ErrValidation)
	}

	return nil
}
