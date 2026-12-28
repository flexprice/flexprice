package journeys

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// A customer whose plan includes disk but no tokens buys the same pack twice in June, returns one, then upgrades to a
// plan that includes both. Tokens start again every month. Disk is what they still keep.
func TestAllowance_PacksUpgradeAndRenewal(t *testing.T) {
	journey(t, "2026-06-01", func(w *world) {
		acme := w.customer("Acme")
		tokens, disk := w.meteredFeature("tokens"), w.storedFeature("disk")
		starter := w.plan("Starter", perUnit(tokens, "0.10"), perUnit(disk, "1"))
		w.include(types.ENTITLEMENT_ENTITY_TYPE_PLAN, starter, disk, "100")
		pro := w.plan("Pro", perUnit(tokens, "0.05"), perUnit(disk, "1"))
		w.include(types.ENTITLEMENT_ENTITY_TYPE_PLAN, pro, disk, "250")
		w.include(types.ENTITLEMENT_ENTITY_TYPE_PLAN, pro, tokens, "600")
		pack := w.addon("Pack", monthlyFee("30"))
		w.include(types.ENTITLEMENT_ENTITY_TYPE_ADDON, pack, disk, "50")
		w.include(types.ENTITLEMENT_ENTITY_TYPE_ADDON, pack, tokens, "250")
		sub := w.subscribe(acme.ID, starter, dto.CreateSubscriptionRequest{})

		w.advanceTo("2026-06-05")
		w.use(acme, tokens, "50")
		w.use(acme, disk, "80")

		// 24 of June's 30 days are left, so each pack brings 200 tokens and 40 GB.
		w.advanceTo("2026-06-07")
		first := w.attach(sub.ID, pack)
		w.attach(sub.ID, pack)
		w.Require().Equal("0 of 400, active", w.allowanceOf(sub.ID, tokens), "two packs")
		w.Require().Equal("80 of 180, active", w.allowanceOf(sub.ID, disk), "the plan and two packs")

		w.advanceTo("2026-06-16")
		w.returnPack(first)
		w.Require().Equal("0 of 400, active", w.allowanceOf(sub.ID, tokens), "tokens already given are kept")
		w.Require().Equal("80 of 150, active", w.allowanceOf(sub.ID, disk), "the plan and one pack")
		w.requireMoney("15", w.balance(acme.ID).Balance, "half a month of the returned pack")

		w.use(acme, tokens, "400")
		w.advanceTo("2026-06-18")
		w.Require().Equal("400 of 400, exhausted since 2026-06-18", w.allowanceOf(sub.ID, tokens))

		w.advanceTo("2026-06-21")
		_, err := service.NewSubscriptionService(w.params).ExecutePlanChange(w.ctx, sub.ID, dto.SubscriptionChangeV2Request{
			TargetPlanID:      pro,
			ProrationBehavior: types.ProrationBehaviorNone,
		}, clock.Now())
		w.Require().NoError(err)
		w.Require().Equal("0 of 600, active", w.allowanceOf(sub.ID, tokens), "Pro's tokens on top of the 400 used")
		w.Require().Equal("80 of 300, active", w.allowanceOf(sub.ID, disk), "Pro and one pack")
		w.use(acme, tokens, "650")
		w.use(acme, disk, "240")

		w.advanceTo("2026-07-02")
		w.requireInvoice(w.onlyInvoice(sub.ID, "2026-06-01"), invoiced{
			// $30 for July's pack, 50 tokens before the packs at $0.10, 50 beyond Pro's at $0.05, and 20 GB too many
			Subtotal: "57.5",
			Credits:  "15",
			Due:      "42.5",
			Payment:  types.PaymentStatusPending,
		})
		w.Require().Equal("0 of 850, active", w.allowanceOf(sub.ID, tokens), "July's tokens, all unused")
		w.Require().Equal("320 of 300, exhausted since 2026-07-01", w.allowanceOf(sub.ID, disk), "the disk still kept")

		w.use(acme, tokens, "950")
		w.advanceTo("2026-08-02")
		w.requireInvoice(w.onlyInvoice(sub.ID, "2026-07-01"), invoiced{
			Subtotal: "55", // $30 for August's pack, 100 tokens at $0.05, and 20 GB
			Due:      "55",
			Payment:  types.PaymentStatusPending,
		})
	})
}

func (w *world) returnPack(addedID string) {
	w.Require().NoError(service.NewSubscriptionService(w.params).RemoveAddonFromSubscription(w.ctx, &dto.RemoveAddonRequest{
		AddonAssociationID: addedID,
		ProrationBehavior:  types.ProrationBehaviorCreateProrations,
		ChangeAt:           lo.ToPtr(types.ScheduleTypeImmediate),
	}))
}

// allowanceOf reads the open allowance of the feature as the customer's dashboard shows it: what is used, of how much.
func (w *world) allowanceOf(subscriptionID string, feature *dto.FeatureResponse) string {
	w.T().Helper()
	got, err := service.NewSubscriptionService(w.params).GetAggregatedSubscriptionEntitlements(w.ctx, subscriptionID,
		&dto.GetSubscriptionEntitlementsRequest{FeatureIDs: []string{feature.ID}, RefreshGrants: true})
	w.Require().NoError(err)
	w.Require().Len(got.Features, 1)
	w.Require().NotNil(got.Features[0].Entitlement.GrantState)

	allowances := got.Features[0].Entitlement.GrantState.Allowances
	open := slices.IndexFunc(allowances, func(a *dto.GrantAllowanceState) bool { return a.IsActive })
	w.Require().GreaterOrEqual(open, 0, "no allowance is open")
	shown := fmt.Sprintf("%s of %s, %s", allowances[open].Usage, allowances[open].Quota, allowances[open].Status)
	if crossed := allowances[open].QuotaCrossedAt; crossed != nil {
		shown += " since " + crossed.Format(time.DateOnly)
	}
	return shown
}
