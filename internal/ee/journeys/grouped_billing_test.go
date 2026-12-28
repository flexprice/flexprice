package journeys

import (
	"slices"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// Head office pays one bill for its own plan, its storage plan and a branch's plan. The group joins on July 11, renews
// for August, and leaves at the end of it.
func TestGroupedBilling_RenewThenCancelTheParent(t *testing.T) {
	journey(t, "2026-07-11", func(w *world) {
		tokens := w.meteredFeature("tokens")
		disk := w.storedFeature("disk")
		storage := w.plan("Storage", monthlyFee("31"), perUnit(disk, "1"))
		w.include(types.ENTITLEMENT_ENTITY_TYPE_PLAN, storage, disk, "100")
		office, branch := w.customer("Office"), w.customer("Branch")

		parent := w.subscribe(office.ID, w.plan("Platform", monthlyFee("310"), perUnit(tokens, "0.10")), groupOf(
			groupedPlan(branch, w.plan("Team", monthlyFee("155"), perUnit(tokens, "0.20"))),
			groupedPlan(office, storage),
		))
		opening := w.onlyInvoice(parent.ID, "2026-07-11")
		w.Require().Equal([]string{
			"Platform 2026-07-11 to 2026-08-01: 210",
			"Storage 2026-07-11 to 2026-08-01: 21",
			"Team 2026-07-11 to 2026-08-01: 105",
		}, billedLines(opening), "21 of 31 days of every fee")
		w.requireInvoice(opening, invoiced{Subtotal: "336", Due: "336", Payment: types.PaymentStatusPending})

		w.advanceTo("2026-07-20")
		w.use(office, tokens, "500")
		w.use(branch, tokens, "300")
		w.use(office, disk, "120")

		w.advanceTo("2026-08-02")
		renewal := w.invoiceDated(parent.ID, "2026-08-01")
		w.Require().Equal([]string{
			"Platform 2026-08-01 to 2026-09-01: 310",
			"Storage 2026-08-01 to 2026-09-01: 31",
			"Team 2026-08-01 to 2026-09-01: 155",
			"disk 2026-07-11 to 2026-08-01: 20",
			"tokens 2026-07-11 to 2026-08-01: 50",
			"tokens 2026-07-11 to 2026-08-01: 60",
		}, billedLines(renewal), "July's usage at each plan's rate, and August's fees")
		w.requireInvoice(renewal, invoiced{Subtotal: "626", Due: "626", Payment: types.PaymentStatusPending})

		for _, child := range w.groupedChildren(parent.ID) {
			w.Require().Equal(types.SubscriptionStatusActive, child.SubscriptionStatus)
			w.Require().Equal(date("2026-08-01"), child.CurrentPeriodStart, "the children renew with the parent")
			w.Require().Equal(date("2026-09-01"), child.CurrentPeriodEnd)
			w.Require().Empty(w.invoices(child.ID), "the parent's invoice carries the children")
		}
		allowance := w.allowance(w.groupedChildren(parent.ID), storage)
		w.Require().Equal(date("2026-08-01"), allowance.ValidFrom, "a new allowance opens with nothing new stored")
		w.requireMoney("100", allowance.Quota, "August's allowance")

		w.use(office, tokens, "700")
		w.use(branch, tokens, "400")
		w.cancel(parent.ID, dto.CancelSubscriptionRequest{CancellationType: types.CancellationTypeEndOfPeriod})

		w.advanceTo("2026-09-02")
		for _, child := range w.groupedChildren(parent.ID) {
			w.Require().Equal(types.SubscriptionStatusCancelled, child.SubscriptionStatus, "the children leave with the parent")
			w.Require().Equal(date("2026-09-01"), lo.FromPtr(child.EndDate))
		}
		last := w.invoiceDated(parent.ID, "2026-09-01")
		w.Require().Equal([]string{
			"disk 2026-08-01 to 2026-09-01: 20",
			"tokens 2026-08-01 to 2026-09-01: 70",
			"tokens 2026-08-01 to 2026-09-01: 80",
		}, billedLines(last), "August's usage and what is still stored, with no September fee")
		w.requireInvoice(last, invoiced{Subtotal: "170", Due: "170", Payment: types.PaymentStatusPending})

		w.advanceTo("2026-11-02")
		w.Require().Len(w.invoices(parent.ID), 3, "nothing is billed after the end")
	})
}

// A branch commits to $100 of usage a month for the rest of the year. The $600 is owed once its rollout is accepted,
// and head office pays that too.
func TestGroupedBilling_InstalmentOwedByAChild(t *testing.T) {
	journey(t, "2026-07-01", func(w *world) {
		tokens := w.meteredFeature("tokens")
		office, branch := w.customer("Office"), w.customer("Branch")
		parent := w.subscribe(office.ID, w.plan("Platform", monthlyFee("310")), groupOf(
			groupedPlan(branch, w.plan("Team", monthlyFee("155"), perUnit(tokens, "0.20"))),
		))
		branchSub := w.groupedChildren(parent.ID)[0]
		deal := w.commitOnAcceptance(branchSub.ID, "100", "2027-01-01")

		w.advanceTo("2026-07-20")
		w.use(branch, tokens, "300")
		w.accept(deal)

		w.advanceTo("2026-08-02")
		renewal := w.invoiceDated(parent.ID, "2026-08-01")
		w.Require().Equal([]string{
			"Platform 2026-08-01 to 2026-09-01: 310",
			"Team 2026-08-01 to 2026-09-01: 155",
			"Yearly deal (covered by commitment) 2026-07-01 to 2026-08-01: 0",
			"Yearly deal - Instalment 1 of 1 2026-07-01 to 2027-01-01: 600",
		}, billedLines(renewal), "the deal covers July's $60 of usage")
		w.requireInvoice(renewal, invoiced{Subtotal: "1065", Due: "1065", Payment: types.PaymentStatusPending})

		w.use(branch, tokens, "800")
		w.advanceTo("2026-09-02")
		next := w.invoiceDated(parent.ID, "2026-09-01")
		w.requireMoney("525", next.Subtotal, "both fees, and the $60 of August's $160 of usage above the deal")
	})
}

// groupOf bills the children on the subscription's own invoice, by calendar month.
func groupOf(children ...dto.GroupedInvoicingChildRequest) dto.CreateSubscriptionRequest {
	return dto.CreateSubscriptionRequest{
		BillingCycle:      types.BillingCycleCalendar,
		ProrationBehavior: types.ProrationBehaviorCreateProrations,
		Inheritance:       &dto.SubscriptionInheritanceConfig{GroupedInvoicingChildrenToCreate: children},
	}
}

func groupedPlan(of *customer.Customer, planID string) dto.GroupedInvoicingChildRequest {
	return dto.GroupedInvoicingChildRequest{
		PlanID:             planID,
		ExternalCustomerID: of.ExternalID,
		ProrationBehavior:  types.ProrationBehaviorCreateProrations,
	}
}

func (w *world) groupedChildren(parentID string) []*subscription.Subscription {
	w.T().Helper()
	filter := types.NewNoLimitSubscriptionFilter()
	filter.ParentSubscriptionIDs = []string{parentID}
	filter.SubscriptionStatus = []types.SubscriptionStatus{types.SubscriptionStatusActive, types.SubscriptionStatusCancelled}
	children, err := w.params.SubRepo.List(w.ctx, filter)
	w.Require().NoError(err)
	w.Require().NotEmpty(children)
	return children
}

// allowance reads what the subscription on the plan may use in its current period.
func (w *world) allowance(among []*subscription.Subscription, planID string) *dto.GrantAllowanceState {
	w.T().Helper()
	i := slices.IndexFunc(among, func(sub *subscription.Subscription) bool { return sub.PlanID == planID })
	w.Require().GreaterOrEqual(i, 0)
	entitlements, err := service.NewSubscriptionService(w.params).GetAggregatedSubscriptionEntitlements(w.ctx, among[i].ID, nil)
	w.Require().NoError(err)
	w.Require().Len(entitlements.Features, 1)

	granted := entitlements.Features[0].Entitlement.GrantState
	w.Require().NotNil(granted, "no allowance is open")
	w.Require().Len(granted.Allowances, 1)
	return granted.Allowances[0]
}

// commitOnAcceptance commits the subscription to spend at least the amount on usage every month until the day. The
// whole value is billed at once, when it is accepted.
func (w *world) commitOnAcceptance(subscriptionID, monthly, until string) string {
	created, err := service.NewCommitmentService(w.params).Create(w.ctx, dto.CreateCommitmentRequest{
		SubscriptionID:   subscriptionID,
		Name:             "Yearly deal",
		Scope:            dto.CommitmentScopeInput{EntityType: types.CommitmentScopeSubscription, EntityID: subscriptionID},
		Type:             types.COMMITMENT_TYPE_AMOUNT,
		Value:            dec(monthly),
		Measurement:      types.CommitmentMeasurementBillingPeriod,
		Binding:          lo.ToPtr(true),
		StartDate:        clock.Now(),
		EndDate:          lo.ToPtr(date(until)),
		CollectionMethod: lo.ToPtr(types.CommitmentCollectionBillingTerms),
		BillingTerms: []dto.BillingTermInput{{
			Kind:        types.BillingTermKindOnce,
			ValueType:   types.BillingTermValueRemainder,
			BillTrigger: lo.ToPtr(types.InstalmentBillTriggerManual),
		}},
	})
	w.Require().NoError(err)
	return created.ID
}

// accept makes the commitment's one instalment due now.
func (w *world) accept(commitmentID string) {
	commitments := service.NewCommitmentService(w.params)
	owed, err := commitments.ListInstalments(w.ctx, commitmentID, nil)
	w.Require().NoError(err)
	w.Require().Len(owed.Items, 1)
	_, err = commitments.TriggerInstalment(w.ctx, commitmentID, owed.Items[0].ID, dto.TriggerInstalmentRequest{BillOn: lo.ToPtr(clock.Now())})
	w.Require().NoError(err)
}
