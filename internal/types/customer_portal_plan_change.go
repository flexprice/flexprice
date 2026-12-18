package types

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
)

// Plan-change enums live in types so every layer can share them. The portal
// plan-change entity itself lives in domain/settings.

type PlanChangeTiming string

const (
	PlanChangeTimingNowProrated   PlanChangeTiming = "now_prorated"
	PlanChangeTimingNow           PlanChangeTiming = "now"
	PlanChangeTimingNowWithCredit PlanChangeTiming = "now_with_credit"
	PlanChangeTimingAtRenewal     PlanChangeTiming = "at_renewal"
	PlanChangeTimingNotAllowed    PlanChangeTiming = "not_allowed"
)

func (t PlanChangeTiming) Validate() error {
	switch t {
	case PlanChangeTimingNowProrated,
		PlanChangeTimingNow,
		PlanChangeTimingNowWithCredit,
		PlanChangeTimingAtRenewal,
		PlanChangeTimingNotAllowed:
		return nil
	}
	return ierr.NewErrorf("invalid plan change timing %q", t).
		WithHint("Timing must be one of now_prorated, now, now_with_credit, at_renewal or not_allowed").
		Mark(ierr.ErrValidation)
}

func (t PlanChangeTiming) IsUpgradeTiming() bool {
	switch t {
	case PlanChangeTimingNowProrated, PlanChangeTimingNow, PlanChangeTimingAtRenewal, PlanChangeTimingNotAllowed:
		return true
	}
	return false
}

func (t PlanChangeTiming) IsDowngradeTiming() bool {
	switch t {
	case PlanChangeTimingNowWithCredit, PlanChangeTimingAtRenewal, PlanChangeTimingNotAllowed:
		return true
	}
	return false
}

func (t PlanChangeTiming) IsSwitchTiming() bool {
	switch t {
	case PlanChangeTimingNowProrated, PlanChangeTimingAtRenewal, PlanChangeTimingNotAllowed:
		return true
	}
	return false
}

func (t PlanChangeTiming) IsAllowed() bool {
	return t != PlanChangeTimingNotAllowed
}

func (t PlanChangeTiming) IsDeferred() bool {
	return t == PlanChangeTimingAtRenewal
}

func (t PlanChangeTiming) ChangeAt() ScheduleType {
	if t.IsDeferred() {
		return ScheduleTypePeriodEnd
	}
	return ScheduleTypeImmediate
}

func (t PlanChangeTiming) ProrationBehavior() ProrationBehavior {
	switch t {
	case PlanChangeTimingNowProrated, PlanChangeTimingNowWithCredit:
		return ProrationBehaviorCreateProrations
	}
	return ProrationBehaviorNone
}

type ScheduledPlanChangePolicy string

const (
	ScheduledPlanChangePolicyReplace     ScheduledPlanChangePolicy = "replace"
	ScheduledPlanChangePolicyCancelFirst ScheduledPlanChangePolicy = "cancel_first"
)

func (p ScheduledPlanChangePolicy) Validate() error {
	return validateEnum("on_scheduled_change", p, []ScheduledPlanChangePolicy{
		ScheduledPlanChangePolicyReplace,
		ScheduledPlanChangePolicyCancelFirst,
	})
}

func (p ScheduledPlanChangePolicy) OnPendingSchedule() OnPendingSchedulePolicy {
	if p == ScheduledPlanChangePolicyCancelFirst {
		return OnPendingSchedulePolicyReject
	}
	return OnPendingSchedulePolicySupersede
}

type PlanSwitchAddonPolicy string

const (
	PlanSwitchAddonPolicyKeep   PlanSwitchAddonPolicy = "keep"
	PlanSwitchAddonPolicyRemove PlanSwitchAddonPolicy = "remove"
)

func (p PlanSwitchAddonPolicy) Validate() error {
	return validateEnum("addons_on_switch", p, []PlanSwitchAddonPolicy{
		PlanSwitchAddonPolicyKeep,
		PlanSwitchAddonPolicyRemove,
	})
}

func (p PlanSwitchAddonPolicy) EntityChangeBehaviour() EntityChangeBehaviour {
	if p == PlanSwitchAddonPolicyRemove {
		return EntityChangeBehaviourDrop
	}
	return EntityChangeBehaviourCarry
}

type PlanChangeBlockedReason string

const (
	PlanChangeBlockedReasonNotAllowed      PlanChangeBlockedReason = "not_allowed"
	PlanChangeBlockedReasonChangeScheduled PlanChangeBlockedReason = "change_scheduled"
	PlanChangeBlockedReasonNotEligible     PlanChangeBlockedReason = "subscription_not_eligible"
)

func (r PlanChangeBlockedReason) Validate() error {
	return validateEnum("blocked_reason", r, []PlanChangeBlockedReason{
		PlanChangeBlockedReasonNotAllowed,
		PlanChangeBlockedReasonChangeScheduled,
		PlanChangeBlockedReasonNotEligible,
	})
}
