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
	ChangeType    types.SubscriptionChangeType   `json:"change_type,omitempty"`
	Timing        types.PlanChangeTiming         `json:"timing,omitempty"`
	BlockedReason *types.PlanChangeBlockedReason `json:"blocked_reason,omitempty"`
}

type PortalScheduledPlanChange struct {
	ScheduleID   string    `json:"schedule_id"`
	TargetPlanID string    `json:"target_plan_id,omitempty"`
	ScheduledAt  time.Time `json:"scheduled_at"`
	Cancellable  bool      `json:"cancellable"`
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

type PortalRemovedAddon struct {
	AddonID string `json:"addon_id"`
	Name    string `json:"name"`
}

type PortalPlanChangeResponse struct {
	ChangeType          types.SubscriptionChangeType   `json:"change_type"`
	Timing              types.PlanChangeTiming         `json:"timing"`
	FromPlan            PlanSummary                    `json:"from_plan"`
	ToPlan              PlanSummary                    `json:"to_plan"`
	EffectiveAt         time.Time                      `json:"effective_at"`
	IsScheduled         bool                           `json:"is_scheduled"`
	ScheduleID          *string                        `json:"schedule_id,omitempty"`
	ScheduledAt         *time.Time                     `json:"scheduled_at,omitempty"`
	SupersededSchedules []string                       `json:"superseded_schedules,omitempty"`
	ChangedResources    ChangedResources               `json:"changed_resources"`
	RemovedAddons       []*PortalRemovedAddon          `json:"removed_addons,omitempty"`
	Warnings            []string                       `json:"warnings,omitempty"`
	CheckoutSession     *PortalCheckoutSessionResponse `json:"checkout_session,omitempty"`
}
