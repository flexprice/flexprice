package journeys

import (
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/temporal/workflows"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// A customer prepaid $100 as 200 credits of $0.50. Every month 200 tokens are free and the rest cost 20% less than
// listed. They watch the real-time balance, so it must already show what the coming invoice will take.
func TestRealtimeBalance_PredictsTheInvoice(t *testing.T) {
	journey(t, "2026-01-01", func(w *world) {
		acme := w.customer("Acme")
		w.wallet(acme.ID, types.WalletTypePrePaid, "200", "0.5")
		w.alertBelow("70")
		w.percentCoupon("LAUNCH", "20")

		tokens, storage := w.meteredFeature("tokens"), w.meteredFeature("storage")
		plan := w.plan("Pay as you go", perUnit(tokens, "0.10"))
		w.freeEveryMonth(plan, tokens, 200)
		sub := w.subscribe(acme.ID, plan, dto.CreateSubscriptionRequest{
			SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
				SubscriptionCoupons: []dto.SubscriptionCouponInput{{CouponCode: "LAUNCH"}},
			},
		})
		w.subscribe(acme.ID, w.plan("Storage", perUnit(storage, "1")), dto.CreateSubscriptionRequest{})

		w.advanceTo("2026-01-10")
		w.use(acme, tokens, "150")
		w.requireMoney("100", lo.FromPtr(w.balance(acme.ID).RealTimeBalance), "150 tokens are free")
		w.Require().Zero(w.lowBalanceAlerts(acme))

		w.use(acme, tokens, "550")
		w.requireMoney("60", lo.FromPtr(w.balance(acme.ID).RealTimeBalance), "500 tokens at $0.10 less 20%%")
		w.requireMoney("120", lo.FromPtr(w.balance(acme.ID).RealTimeCreditBalance), "$60 in credits")
		w.Require().Equal(1, w.lowBalanceAlerts(acme), "$60 is below $70, though 120 credits are left")
		w.Require().Equal(1, w.lowBalanceAlerts(acme), "the customer is told once")

		w.use(acme, storage, "-30")
		w.requireMoney("60", lo.FromPtr(w.balance(acme.ID).RealTimeBalance), "a storage correction does not pay for tokens")

		w.advanceTo("2026-02-02")
		january := w.onlyInvoice(sub.ID, "2026-01-01")
		w.requireMoney("10", january.TotalDiscount, "20%% of $50")
		w.requireInvoice(january, invoiced{Subtotal: "50", Credits: "40", Due: "0", Payment: types.PaymentStatusSucceeded})
		w.requireMoney("60", w.balance(acme.ID).Balance, "January took what the balance had shown")

		// 1,100 tokens cost $72 after the allowance and discount, more than the $60 left.
		w.use(acme, tokens, "1100")
		w.requireMoney("-12", lo.FromPtr(w.balance(acme.ID).RealTimeBalance), "February's usage exceeds the balance")
		w.advanceTo("2026-03-02")
		february := w.onlyInvoice(sub.ID, "2026-02-01")
		w.requireInvoice(february, invoiced{Subtotal: "90", Credits: "60", Due: "12", Payment: types.PaymentStatusPending})
		w.requireMoney("0", w.balance(acme.ID).Balance, "February took the rest")
	})
}

// alertBelow warns every customer whose real-time balance falls below the amount.
func (w *world) alertBelow(amount string) {
	_, err := service.NewSettingsService(w.params).UpdateSettingByKey(w.ctx, types.SettingKeyWalletBalanceAlertConfig, &dto.UpdateSettingRequest{
		Value: map[string]any{
			"alert_enabled": true,
			"critical":      map[string]any{"threshold": amount, "condition": string(types.AlertConditionBelow)},
		},
	})
	w.Require().NoError(err)
}

// lowBalanceAlerts evaluates the customer's alerts, as new usage does, and counts the low balance webhooks sent so far.
func (w *world) lowBalanceAlerts(customer *customer.Customer) int {
	w.run(workflows.UsageAlertWorkflow, models.UsageAlertWorkflowInput{
		TenantID:            types.GetTenantID(w.ctx),
		EnvironmentID:       types.GetEnvironmentID(w.ctx),
		CustomerID:          customer.ID,
		WalletAlertsEnabled: true,
	})
	sent := 0
	for _, event := range w.GetPublishedWebhooks() {
		if event.EventName == types.WebhookEventWalletOngoingBalanceDropped {
			sent++
		}
	}
	return sent
}

// freeEveryMonth includes units of the feature in the plan each month.
func (w *world) freeEveryMonth(planID string, feature *dto.FeatureResponse, units int64) {
	_, err := service.NewEntitlementService(w.params).CreateEntitlement(w.ctx, dto.CreateEntitlementRequest{
		EntityType:       types.ENTITLEMENT_ENTITY_TYPE_PLAN,
		EntityID:         planID,
		FeatureID:        feature.ID,
		FeatureType:      types.FeatureTypeMetered,
		IsEnabled:        true,
		UsageLimit:       lo.ToPtr(units),
		UsageResetPeriod: types.ENTITLEMENT_USAGE_RESET_PERIOD_MONTHLY,
	})
	w.Require().NoError(err)
}
