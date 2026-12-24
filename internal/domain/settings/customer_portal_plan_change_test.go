package settings

import (
	"testing"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCustomerPortalPlanChange_Validate(t *testing.T) {
	withPlans := func(mutate func(c *CustomerPortalPlanChange)) CustomerPortalPlanChange {
		c := DefaultCustomerPortalPlanChange()
		c.Enabled = lo.ToPtr(true)
		c.Plans = []CustomerPortalPlanOffer{
			{PlanID: "plan_starter", Tier: lo.ToPtr(1)},
			{PlanID: "plan_pro", Tier: lo.ToPtr(2)},
		}
		if mutate != nil {
			mutate(&c)
		}
		return c
	}

	tests := []struct {
		name    string
		cfg     CustomerPortalPlanChange
		wantErr bool
	}{
		{name: "default is valid", cfg: DefaultCustomerPortalPlanChange()},
		{name: "enabled with plans", cfg: withPlans(nil)},
		{name: "exception between offered plans", cfg: withPlans(func(c *CustomerPortalPlanChange) {
			c.Exceptions = []CustomerPortalPlanChangeException{{FromPlanID: "plan_pro", ToPlanID: "plan_starter", Rule: types.PlanChangeTimingNotAllowed}}
		})},
		{name: "duplicate plan", wantErr: true, cfg: withPlans(func(c *CustomerPortalPlanChange) {
			c.Plans = append(c.Plans, CustomerPortalPlanOffer{PlanID: "plan_starter"})
		})},
		{name: "empty plan id", wantErr: true, cfg: withPlans(func(c *CustomerPortalPlanChange) {
			c.Plans = append(c.Plans, CustomerPortalPlanOffer{PlanID: ""})
		})},
		{name: "exception from a plan not on offer", wantErr: true, cfg: withPlans(func(c *CustomerPortalPlanChange) {
			c.Exceptions = []CustomerPortalPlanChangeException{{FromPlanID: "plan_enterprise", ToPlanID: "plan_starter", Rule: types.PlanChangeTimingNotAllowed}}
		})},
		{name: "exception to a plan not on offer", wantErr: true, cfg: withPlans(func(c *CustomerPortalPlanChange) {
			c.Exceptions = []CustomerPortalPlanChangeException{{FromPlanID: "plan_pro", ToPlanID: "plan_enterprise", Rule: types.PlanChangeTimingAtRenewal}}
		})},
		{name: "unknown exception rule", wantErr: true, cfg: withPlans(func(c *CustomerPortalPlanChange) {
			c.Exceptions = []CustomerPortalPlanChangeException{{FromPlanID: "plan_pro", ToPlanID: "plan_starter", Rule: "later"}}
		})},
		{name: "upgrade with credit", wantErr: true, cfg: withPlans(func(c *CustomerPortalPlanChange) { c.Upgrade = types.PlanChangeTimingNowWithCredit })},
		{name: "downgrade now prorated", wantErr: true, cfg: withPlans(func(c *CustomerPortalPlanChange) { c.Downgrade = types.PlanChangeTimingNowProrated })},
		{name: "switch now without proration", wantErr: true, cfg: withPlans(func(c *CustomerPortalPlanChange) { c.Switch = types.PlanChangeTimingNow })},
		{name: "missing upgrade", wantErr: true, cfg: withPlans(func(c *CustomerPortalPlanChange) { c.Upgrade = "" })},
		{name: "missing enabled", wantErr: true, cfg: withPlans(func(c *CustomerPortalPlanChange) { c.Enabled = nil })},
		{name: "disabled needs no rules", cfg: CustomerPortalPlanChange{Enabled: lo.ToPtr(false)}},
		{name: "missing allow cancel scheduled", wantErr: true, cfg: withPlans(func(c *CustomerPortalPlanChange) { c.AllowCancelScheduled = nil })},
		{name: "unknown scheduled change policy", wantErr: true, cfg: withPlans(func(c *CustomerPortalPlanChange) { c.OnScheduledChange = "merge" })},
		{name: "unknown addons policy", wantErr: true, cfg: withPlans(func(c *CustomerPortalPlanChange) { c.AddonsOnSwitch = "swap" })},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.Validate()
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestCustomerPortalPlanChange_RuleFor(t *testing.T) {
	cfg := DefaultCustomerPortalPlanChange()
	cfg.Enabled = lo.ToPtr(true)
	cfg.Upgrade = types.PlanChangeTimingNow
	cfg.Downgrade = types.PlanChangeTimingNowWithCredit
	cfg.Switch = types.PlanChangeTimingNotAllowed
	cfg.Plans = []CustomerPortalPlanOffer{
		{PlanID: "plan_basic", Tier: lo.ToPtr(1)},
		{PlanID: "plan_pro", Tier: lo.ToPtr(2)},
		{PlanID: "plan_pro_eu", Tier: lo.ToPtr(2)},
		{PlanID: "plan_enterprise", Tier: lo.ToPtr(3)},
		{PlanID: "plan_custom"},
	}
	cfg.Exceptions = []CustomerPortalPlanChangeException{
		{FromPlanID: "plan_basic", ToPlanID: "plan_enterprise", Rule: types.PlanChangeTimingNotAllowed},
		{FromPlanID: "plan_pro", ToPlanID: "plan_pro_eu", Rule: types.PlanChangeTimingAtRenewal},
	}

	tests := []struct {
		name           string
		from           string
		to             string
		wantChangeType types.SubscriptionChangeType
		wantTiming     types.PlanChangeTiming
	}{
		{"higher tier is an upgrade", "plan_basic", "plan_pro", types.SubscriptionChangeTypeUpgrade, types.PlanChangeTimingNow},
		{"lower tier is a downgrade", "plan_enterprise", "plan_pro", types.SubscriptionChangeTypeDowngrade, types.PlanChangeTimingNowWithCredit},
		{"equal tiers are a switch", "plan_pro_eu", "plan_pro", types.SubscriptionChangeTypeLateral, types.PlanChangeTimingNotAllowed},
		{"a plan without a tier is a switch", "plan_custom", "plan_enterprise", types.SubscriptionChangeTypeLateral, types.PlanChangeTimingNotAllowed},
		{"a current plan not on offer is a switch", "plan_legacy", "plan_pro", types.SubscriptionChangeTypeLateral, types.PlanChangeTimingNotAllowed},
		{"an exception overrides the upgrade rule", "plan_basic", "plan_enterprise", types.SubscriptionChangeTypeUpgrade, types.PlanChangeTimingNotAllowed},
		{"an exception overrides the switch rule", "plan_pro", "plan_pro_eu", types.SubscriptionChangeTypeLateral, types.PlanChangeTimingAtRenewal},
		{"an exception applies in one direction only", "plan_pro_eu", "plan_pro", types.SubscriptionChangeTypeLateral, types.PlanChangeTimingNotAllowed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rule := cfg.RuleFor(tt.from, tt.to)
			assert.Equal(t, tt.wantChangeType, rule.ChangeType)
			assert.Equal(t, tt.wantTiming, rule.Timing)
			assert.Equal(t, tt.wantTiming != types.PlanChangeTimingNotAllowed, rule.Allowed)
			if tt.wantTiming == types.PlanChangeTimingAtRenewal {
				assert.Equal(t, types.ScheduleTypePeriodEnd, rule.ChangeAt)
			} else {
				assert.Equal(t, types.ScheduleTypeImmediate, rule.ChangeAt)
			}
			if tt.wantTiming == types.PlanChangeTimingNowWithCredit {
				assert.Equal(t, types.ProrationBehaviorCreateProrations, rule.ProrationBehavior)
			} else {
				assert.Equal(t, types.ProrationBehaviorNone, rule.ProrationBehavior)
			}
		})
	}
}
