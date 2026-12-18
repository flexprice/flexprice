package dto

import (
	"time"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
)

type PortalPlanOptionsResponse struct {
	SubscriptionID  string                     `json:"subscription_id"`
	CurrentPlanID   string                     `json:"current_plan_id"`
	ScheduledChange *PortalScheduledPlanChange `json:"scheduled_change,omitempty"`
	Options         []*PortalPlanOption        `json:"options"`
}

type PortalPlanOption struct {
	Plan          PlanSummary                    `json:"plan"`
	Prices        []*PriceResponse               `json:"prices"`
	Tier          *int                           `json:"tier,omitempty"`
	IsCurrent     bool                           `json:"is_current"`
	Direction     types.SubscriptionChangeType   `json:"direction,omitempty"`
	Timing        types.PlanChangeTiming         `json:"timing,omitempty"`
	BlockedReason *types.PlanChangeBlockedReason `json:"blocked_reason,omitempty"`
}

type PortalScheduledPlanChange struct {
	ScheduleID   string    `json:"schedule_id"`
	TargetPlanID string    `json:"target_plan_id,omitempty"`
	ScheduledAt  time.Time `json:"scheduled_at"`
	Cancellable  bool      `json:"cancellable"`
}

type PortalPlanChangePreviewRequest struct {
	TargetPlanID string `json:"target_plan_id" validate:"required"`
}

func (r *PortalPlanChangePreviewRequest) Validate() error {
	return validator.ValidateRequest(r)
}

type PortalPlanChangeRequest struct {
	TargetPlanID   string                `json:"target_plan_id" validate:"required"`
	IdempotencyKey *string               `json:"idempotency_key,omitempty"`
	Checkout       *PortalCheckoutParams `json:"checkout,omitempty"`
}

func (r *PortalPlanChangeRequest) Validate() error {
	if err := validator.ValidateRequest(r); err != nil {
		return err
	}
	if r.Checkout == nil {
		return nil
	}
	return r.Checkout.RedirectionParams.Validate()
}

type PortalPlanChangeResponse struct {
	Direction       types.SubscriptionChangeType   `json:"direction"`
	Timing          types.PlanChangeTiming         `json:"timing"`
	Change          *SubscriptionChangeV2Response  `json:"change"`
	CheckoutSession *PortalCheckoutSessionResponse `json:"checkout_session,omitempty"`
}
