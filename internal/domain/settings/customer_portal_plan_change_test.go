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
			c.Plans = append(c.Plans, CustomerPortalPlanOffer{PlanID: "plan_pro"})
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
	cfg.Plans = []CustomerPortalPlanOffer{
		{PlanID: "starter", Tier: lo.ToPtr(1)},
		{PlanID: "pro", Tier: lo.ToPtr(2)},
	}
	cfg.Exceptions = []CustomerPortalPlanChangeException{
		{FromPlanID: "pro", ToPlanID: "starter", Rule: types.PlanChangeTimingNotAllowed},
	}

	assert.Equal(t, types.SubscriptionChangeTypeUpgrade, cfg.RuleFor("starter", "pro").Direction)
	assert.Equal(t, types.PlanChangeTimingNowProrated, cfg.RuleFor("starter", "pro").Timing)
	assert.Equal(t, types.PlanChangeTimingNotAllowed, cfg.RuleFor("pro", "starter").Timing)
}
