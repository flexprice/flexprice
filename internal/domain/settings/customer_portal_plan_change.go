package settings

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
	"github.com/samber/lo"
)

// CustomerPortalPlanChange is the tenant rules for browsing and switching plans in the portal.
type CustomerPortalPlanChange struct {
	Enabled              *bool                               `json:"enabled" validate:"required"`
	Plans                []CustomerPortalPlanOffer           `json:"plans" validate:"omitempty,dive"`
	Upgrade              types.PlanChangeTiming              `json:"upgrade" validate:"required"`
	Downgrade            types.PlanChangeTiming              `json:"downgrade" validate:"required"`
	Switch               types.PlanChangeTiming              `json:"switch" validate:"required"`
	Exceptions           []CustomerPortalPlanChangeException `json:"exceptions" validate:"omitempty,dive"`
	OnScheduledChange    types.ScheduledPlanChangePolicy     `json:"on_scheduled_change" validate:"required"`
	AllowCancelScheduled *bool                               `json:"allow_cancel_scheduled" validate:"required"`
	AddonsOnSwitch       types.PlanSwitchAddonPolicy         `json:"addons_on_switch" validate:"required"`
}

type CustomerPortalPlanOffer struct {
	PlanID string `json:"plan_id" validate:"required"`
	Tier   *int   `json:"tier,omitempty"`
}

type CustomerPortalPlanChangeException struct {
	FromPlanID string                 `json:"from_plan_id" validate:"required"`
	ToPlanID   string                 `json:"to_plan_id" validate:"required"`
	Rule       types.PlanChangeTiming `json:"rule" validate:"required"`
}

func DefaultCustomerPortalPlanChange() CustomerPortalPlanChange {
	return CustomerPortalPlanChange{
		Enabled:              lo.ToPtr(false),
		Plans:                []CustomerPortalPlanOffer{},
		Upgrade:              types.PlanChangeTimingNowProrated,
		Downgrade:            types.PlanChangeTimingAtRenewal,
		Switch:               types.PlanChangeTimingAtRenewal,
		Exceptions:           []CustomerPortalPlanChangeException{},
		OnScheduledChange:    types.ScheduledPlanChangePolicyReplace,
		AllowCancelScheduled: lo.ToPtr(true),
		AddonsOnSwitch:       types.PlanSwitchAddonPolicyKeep,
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
		timing  types.PlanChangeTiming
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

func (c CustomerPortalPlanChange) IsEnabled() bool {
	return lo.FromPtr(c.Enabled)
}

func (c CustomerPortalPlanChange) CanCancelScheduled() bool {
	return lo.FromPtr(c.AllowCancelScheduled)
}

func (c CustomerPortalPlanChange) Offers(planID string) bool {
	return lo.ContainsBy(c.Plans, func(p CustomerPortalPlanOffer) bool { return p.PlanID == planID })
}

// PlanChangeRule is the resolved direction and timing for one from→to pair.
type PlanChangeRule struct {
	ChangeType        types.SubscriptionChangeType
	Timing            types.PlanChangeTiming
	Allowed           bool
	ChangeAt          types.ScheduleType
	ProrationBehavior types.ProrationBehavior
}

func (c CustomerPortalPlanChange) RuleFor(fromPlanID, toPlanID string) PlanChangeRule {
	direction := c.direction(fromPlanID, toPlanID)
	timing := c.Switch
	switch direction {
	case types.SubscriptionChangeTypeUpgrade:
		timing = c.Upgrade
	case types.SubscriptionChangeTypeDowngrade:
		timing = c.Downgrade
	}

	for _, exception := range c.Exceptions {
		if exception.FromPlanID == fromPlanID && exception.ToPlanID == toPlanID {
			timing = exception.Rule
			break
		}
	}

	return PlanChangeRule{
		ChangeType:        direction,
		Timing:            timing,
		Allowed:           timing.IsAllowed(),
		ChangeAt:          timing.ChangeAt(),
		ProrationBehavior: timing.ProrationBehavior(),
	}
}

func (c CustomerPortalPlanChange) direction(fromPlanID, toPlanID string) types.SubscriptionChangeType {
	fromTier := c.tierOf(fromPlanID)
	toTier := c.tierOf(toPlanID)
	if fromTier == nil || toTier == nil {
		return types.SubscriptionChangeTypeLateral
	}

	switch {
	case *toTier > *fromTier:
		return types.SubscriptionChangeTypeUpgrade
	case *toTier < *fromTier:
		return types.SubscriptionChangeTypeDowngrade
	default:
		return types.SubscriptionChangeTypeLateral
	}
}

func (c CustomerPortalPlanChange) tierOf(planID string) *int {
	for _, offer := range c.Plans {
		if offer.PlanID == planID {
			return offer.Tier
		}
	}
	return nil
}
