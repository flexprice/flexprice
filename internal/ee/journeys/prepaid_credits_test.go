package journeys

import (
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// A customer gets $100 of credits every month that expire with the month. Usage draws them down; what they do not
// cover is paid.
func TestPrepaidCredits_AcrossTwoRenewals(t *testing.T) {
	journey(t, "2026-01-01", func(w *world) {
		acme := w.customer("Acme")
		tokens := w.meteredFeature("tokens")
		plan := w.plan("Pay as you go", perUnit(tokens, "0.10"))
		sub := w.subscribe(acme.ID, plan, dto.CreateSubscriptionRequest{
			CreditGrants: []dto.CreateCreditGrantRequest{monthlyCredits("100")},
		})
		w.requireMoney("100", w.balance(acme.ID).Balance, "January's credits")

		w.advanceTo("2026-01-10")
		w.use(acme, tokens, "600")
		w.requireMoney("100", w.balance(acme.ID).Balance, "usage is not charged before the invoice")
		w.requireMoney("40", lo.FromPtr(w.balance(acme.ID).RealTimeBalance), "real-time balance counts it")

		// January's $40 left over stays available until its invoice is paid, then expires.
		w.advanceTo("2026-02-01")
		w.renewalRun()
		w.requireMoney("200", w.balance(acme.ID).Balance, "February's credits, January's not settled yet")
		w.advanceTo("2026-02-02")
		january := w.onlyInvoice(sub.ID, "2026-01-01")
		w.requireInvoice(january, invoiced{Subtotal: "60", Credits: "60", Due: "0", Payment: types.PaymentStatusSucceeded})
		w.requireMoney("100", w.balance(acme.ID).Balance, "only February's credits are left")
		w.requireMoney("40", w.expiredCredits(acme.ID), "January's leftover expired")

		w.use(acme, tokens, "1300")
		w.requireMoney("-30", lo.FromPtr(w.balance(acme.ID).RealTimeBalance), "February's usage exceeds its credits")

		w.advanceTo("2026-03-02")
		february := w.onlyInvoice(sub.ID, "2026-02-01")
		w.requireInvoice(february, invoiced{Subtotal: "130", Credits: "100", Due: "30", Payment: types.PaymentStatusPending})
		w.pay(february, "30")
		w.requireInvoice(w.onlyInvoice(sub.ID, "2026-02-01"), invoiced{Subtotal: "130", Credits: "100", Due: "0", Payment: types.PaymentStatusSucceeded})

		w.requireMoney("100", w.balance(acme.ID).Balance, "only March's credits are left")
		w.requireMoney("40", w.expiredCredits(acme.ID), "February had nothing left to expire")
		w.Require().Len(w.invoices(sub.ID), 2)
	})
}
