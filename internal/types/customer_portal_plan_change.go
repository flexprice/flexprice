package types

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/validator"
	"github.com/samber/lo"
)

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

type CustomerPortalPlanChange struct {
	Enabled              *bool                               `json:"enabled" validate:"required"`
	Plans                []CustomerPortalPlanOffer           `json:"plans" validate:"omitempty,dive"`
	Upgrade              PlanChangeTiming                    `json:"upgrade" validate:"required"`
	Downgrade            PlanChangeTiming                    `json:"downgrade" validate:"required"`
	Switch               PlanChangeTiming                    `json:"switch" validate:"required"`
	Exceptions           []CustomerPortalPlanChangeException `json:"exceptions" validate:"omitempty,dive"`
	OnScheduledChange    ScheduledPlanChangePolicy           `json:"on_scheduled_change" validate:"required"`
	AllowCancelScheduled *bool                               `json:"allow_cancel_scheduled" validate:"required"`
	AddonsOnSwitch       PlanSwitchAddonPolicy               `json:"addons_on_switch" validate:"required"`
}

type CustomerPortalPlanOffer struct {
	PlanID string `json:"plan_id" validate:"required"`
	Tier   *int   `json:"tier,omitempty"`
}

type CustomerPortalPlanChangeException struct {
	FromPlanID string           `json:"from_plan_id" validate:"required"`
	ToPlanID   string           `json:"to_plan_id" validate:"required"`
	Rule       PlanChangeTiming `json:"rule" validate:"required"`
}

func DefaultCustomerPortalPlanChange() CustomerPortalPlanChange {
	return CustomerPortalPlanChange{
		Enabled:              lo.ToPtr(false),
		Plans:                []CustomerPortalPlanOffer{},
		Upgrade:              PlanChangeTimingNowProrated,
		Downgrade:            PlanChangeTimingAtRenewal,
		Switch:               PlanChangeTimingAtRenewal,
		Exceptions:           []CustomerPortalPlanChangeException{},
		OnScheduledChange:    ScheduledPlanChangePolicyReplace,
		AllowCancelScheduled: lo.ToPtr(true),
		AddonsOnSwitch:       PlanSwitchAddonPolicyKeep,
	}
}

func (c CustomerPortalPlanChange) PlanIDs() []string {
	return lo.Map(c.Plans, func(p CustomerPortalPlanOffer, _ int) string { return p.PlanID })
}

func (c CustomerPortalPlanChange) Validate() error {
	if c.Enabled != nil && !*c.Enabled {
		return nil
	}

	if err := validator.ValidateRequest(c); err != nil {
		return err
	}

	directionTimings := []struct {
		field   string
		timing  PlanChangeTiming
		allowed bool
	}{
		{field: "upgrade", timing: c.Upgrade, allowed: c.Upgrade.IsUpgradeTiming()},
		{field: "downgrade", timing: c.Downgrade, allowed: c.Downgrade.IsDowngradeTiming()},
		{field: "switch", timing: c.Switch, allowed: c.Switch.IsSwitchTiming()},
	}
	for _, d := range directionTimings {
		if err := d.timing.Validate(); err != nil {
			return err
		}
		if !d.allowed {
			return ierr.NewErrorf("%s cannot be %q", d.field, d.timing).
				WithHintf("Choose a timing that %s supports", d.field).
				Mark(ierr.ErrValidation)
		}
	}

	if err := c.OnScheduledChange.Validate(); err != nil {
		return err
	}
	if err := c.AddonsOnSwitch.Validate(); err != nil {
		return err
	}

	planIDs := c.PlanIDs()
	if duplicates := lo.FindDuplicates(planIDs); len(duplicates) > 0 {
		return ierr.NewError("plan_change lists a plan more than once").
			WithHint("Each plan can be offered only once").
			WithReportableDetails(map[string]any{"duplicate_plan_ids": duplicates}).
			Mark(ierr.ErrValidation)
	}

	offered := lo.Keyify(planIDs)
	for _, exception := range c.Exceptions {
		if err := exception.Rule.Validate(); err != nil {
			return err
		}
		_, fromOffered := offered[exception.FromPlanID]
		_, toOffered := offered[exception.ToPlanID]
		if !fromOffered || !toOffered {
			return ierr.NewError("plan_change exception names a plan that is not on offer").
				WithHint("Add both plans of an exception to the plans on offer").
				WithReportableDetails(map[string]any{
					"from_plan_id": exception.FromPlanID,
					"to_plan_id":   exception.ToPlanID,
				}).
				Mark(ierr.ErrValidation)
		}
	}

	return nil
}
