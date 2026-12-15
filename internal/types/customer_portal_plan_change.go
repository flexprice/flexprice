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

func planChangeUpgradeTimings() []PlanChangeTiming {
	return []PlanChangeTiming{
		PlanChangeTimingNowProrated,
		PlanChangeTimingNow,
		PlanChangeTimingAtRenewal,
		PlanChangeTimingNotAllowed,
	}
}

func planChangeDowngradeTimings() []PlanChangeTiming {
	return []PlanChangeTiming{
		PlanChangeTimingNowWithCredit,
		PlanChangeTimingAtRenewal,
		PlanChangeTimingNotAllowed,
	}
}

func planChangeSwitchTimings() []PlanChangeTiming {
	return []PlanChangeTiming{
		PlanChangeTimingNowProrated,
		PlanChangeTimingAtRenewal,
		PlanChangeTimingNotAllowed,
	}
}

func planChangeExceptionTimings() []PlanChangeTiming {
	return []PlanChangeTiming{
		PlanChangeTimingNowProrated,
		PlanChangeTimingNow,
		PlanChangeTimingNowWithCredit,
		PlanChangeTimingAtRenewal,
		PlanChangeTimingNotAllowed,
	}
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
	Enabled              bool                                `json:"enabled"`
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
		Enabled:              false,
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
	if err := validator.ValidateRequest(c); err != nil {
		return err
	}

	if err := validateEnum("upgrade", c.Upgrade, planChangeUpgradeTimings()); err != nil {
		return err
	}
	if err := validateEnum("downgrade", c.Downgrade, planChangeDowngradeTimings()); err != nil {
		return err
	}
	if err := validateEnum("switch", c.Switch, planChangeSwitchTimings()); err != nil {
		return err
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

	for _, exception := range c.Exceptions {
		if err := validateEnum("exceptions.rule", exception.Rule, planChangeExceptionTimings()); err != nil {
			return err
		}
		if !lo.Contains(planIDs, exception.FromPlanID) || !lo.Contains(planIDs, exception.ToPlanID) {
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
