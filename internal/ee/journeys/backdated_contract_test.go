package journeys

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// A yearly contract that began on April 10 is entered on July 20, with a negotiated $250 fee and a $40 support add-on.
// It catches up on the months already served, then runs to its last day.
func TestBackdatedContract_CatchesUpAndEndsOnItsDate(t *testing.T) {
	journey(t, "2026-07-20", func(w *world) {
		tokens := w.meteredFeature("tokens")
		annual := w.plan("Annual", monthlyFee("300"), perUnit(tokens, "0.10"))
		acme := w.customer("Acme")
		contract := w.subscribe(acme.ID, annual, dto.CreateSubscriptionRequest{
			StartDate: lo.ToPtr(date("2026-04-10")),
			EndDate:   lo.ToPtr(date("2027-04-10")),
			SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
				OverrideLineItems: negotiated(w.planPrice(annual, types.PRICE_TYPE_FIXED), "250"),
				Addons:            []dto.AddAddonToSubscriptionRequest{{AddonID: w.addon("Support", monthlyFee("40"))}},
			},
		})
		w.use(acme, tokens, "500")

		w.advanceTo("2026-07-21")
		w.Require().Equal([]string{
			"2026-04-10, for 2026-04-10 to 2026-05-10: 290",
			"2026-05-10, for 2026-04-10 to 2026-05-10: 290",
			"2026-06-10, for 2026-05-10 to 2026-06-10: 290",
			"2026-07-10, for 2026-06-10 to 2026-07-10: 290",
		}, w.issuedInvoices(contract.ID), "one invoice for each fee owed so far, dated the day it was owed")

		w.advanceTo("2026-08-11")
		w.Require().Equal("2026-08-10, for 2026-07-10 to 2026-08-10: 340", lo.LastOrEmpty(w.issuedInvoices(contract.ID)), "$50 of usage joins the fees")

		// The last month is entered on March 10 and served in full.
		w.advanceTo("2027-03-20")
		w.Require().Equal(types.SubscriptionStatusActive, w.subscription(contract.ID).SubscriptionStatus)
		w.use(acme, tokens, "100")

		w.advanceTo("2027-04-11")
		ended := w.subscription(contract.ID)
		w.Require().Equal(types.SubscriptionStatusCancelled, ended.SubscriptionStatus)
		w.Require().Equal(date("2027-04-10"), lo.FromPtr(ended.CancelledAt))
		w.Require().Equal("2027-04-10, for 2027-03-10 to 2027-04-10: 10", lo.LastOrEmpty(w.issuedInvoices(contract.ID)), "the last month's usage and no fee")

		w.advanceTo("2027-07-12")
		w.Require().Len(w.issuedInvoices(contract.ID), 13, "the opening invoice and twelve months, then nothing")
	})
}

// A contract is drafted on July 20 and agreed two days later, with a training fee added on the way. It is activated from
// April 10, so the prices agreed in July apply from then.
func TestBackdatedContract_NegotiatedAsADraft(t *testing.T) {
	journey(t, "2026-07-20", func(w *world) {
		annual := w.plan("Annual", monthlyFee("300"))
		contract := w.subscribe(w.customer("Acme").ID, annual, dto.CreateSubscriptionRequest{
			EndDate:            lo.ToPtr(date("2027-04-10")),
			SubscriptionStatus: types.SubscriptionStatusDraft,
			SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
				OverrideLineItems: negotiated(w.planPrice(annual, types.PRICE_TYPE_FIXED), "250"),
			},
		})

		w.advanceTo("2026-07-22")
		w.Require().Empty(w.issuedInvoices(contract.ID), "a draft bills nothing")
		subscriptions := service.NewSubscriptionService(w.params)
		_, err := subscriptions.AddSubscriptionLineItem(w.ctx, contract.ID, dto.CreateSubscriptionLineItemRequest{
			DisplayName: "Training",
			Price:       ownMonthlyFee("60"),
		})
		w.Require().NoError(err)
		_, err = subscriptions.ActivateDraftSubscription(w.ctx, contract.ID, dto.ActivateDraftSubscriptionRequest{
			StartDate: lo.ToPtr(date("2026-04-10")),
		})
		w.Require().NoError(err)

		w.advanceTo("2026-07-23")
		w.Require().Equal([]string{
			"2026-04-10, for 2026-04-10 to 2026-05-10: 310",
			"2026-05-10, for 2026-04-10 to 2026-05-10: 310",
			"2026-06-10, for 2026-05-10 to 2026-06-10: 310",
			"2026-07-10, for 2026-06-10 to 2026-07-10: 310",
		}, w.issuedInvoices(contract.ID), "both agreed fees, from the start of the contract")
		w.Require().Equal(date("2027-04-10"), lo.FromPtr(w.subscription(contract.ID).EndDate), "activation keeps the end date")
	})
}

// ownMonthlyFee is a flat monthly fee, billed in advance, that belongs to one subscription.
func ownMonthlyFee(amount string) *dto.SubscriptionPriceCreateRequest {
	return &dto.SubscriptionPriceCreateRequest{
		Amount:             lo.ToPtr(dec(amount)),
		Type:               types.PRICE_TYPE_FIXED,
		PriceUnitType:      types.PRICE_UNIT_TYPE_FIAT,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
	}
}

// issuedInvoices lists the subscription's invoices as "issue date, for period: subtotal", oldest first.
func (w *world) issuedInvoices(subscriptionID string) []string {
	w.T().Helper()
	invoices := w.invoices(subscriptionID)
	slices.SortFunc(invoices, func(a, b *invoice.Invoice) int { return a.IssueDate.Compare(*b.IssueDate) })

	issued := make([]string, 0, len(invoices))
	for _, inv := range invoices {
		w.Require().Equal(types.InvoiceStatusFinalized, inv.InvoiceStatus)
		issued = append(issued, fmt.Sprintf("%s, for %s to %s: %s",
			inv.IssueDate.Format(time.DateOnly),
			inv.PeriodStart.Format(time.DateOnly),
			inv.PeriodEnd.Format(time.DateOnly),
			inv.Subtotal,
		))
	}
	return issued
}
