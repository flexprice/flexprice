package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/api/dto"
	domainCheckout "github.com/flexprice/flexprice/internal/domain/checkout"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
	webhookPublisher "github.com/flexprice/flexprice/internal/webhook/publisher"
)

func (s *SubscriptionChangeV2Suite) payFirstParams() ServiceParams {
	params := s.serviceParams()
	params.EntityIntegrationMappingRepo = s.GetStores().EntityIntegrationMappingRepo
	return params
}

func (s *SubscriptionChangeV2Suite) payFirstService() *subscriptionService {
	return &subscriptionService{ServiceParams: s.payFirstParams()}
}

func (s *SubscriptionChangeV2Suite) payFirstContext() context.Context {
	ctx := context.WithValue(s.GetContext(), types.CtxCustomerID, s.td.customer.ID)
	return types.SetActor(ctx, types.Actor{Type: types.ActorTypeCustomer, ID: s.td.customer.ID}, types.SourceCustomerPortal)
}

func (s *SubscriptionChangeV2Suite) enablePayFirstCheckout() {
	s.GetIntegrationFactory().SetCheckoutProvider(&fakeCheckoutProvider{})
	seedCheckoutConnections(&s.BaseServiceTestSuite)
}

func (s *SubscriptionChangeV2Suite) payFirstCheckout() *dto.CheckoutParams {
	return &dto.CheckoutParams{
		PaymentParams: dto.PaymentParams{PaymentProvider: types.CheckoutPaymentProviderRazorpay},
	}
}

type failCheckoutCompletionOnce struct {
	domainCheckout.Repository
	failed bool
}

func (r *failCheckoutCompletionOnce) MarkCompleted(ctx context.Context, id string, at time.Time, result *types.CheckoutProviderResult) (bool, error) {
	if !r.failed {
		r.failed = true
		return false, ierr.NewError("completion write failed").Mark(ierr.ErrDatabase)
	}
	return r.Repository.MarkCompleted(ctx, id, at, result)
}

type failPlanChangePublicationOnce struct {
	webhookPublisher.WebhookPublisher
	failed bool
}

func (p *failPlanChangePublicationOnce) PublishWebhook(ctx context.Context, event *types.WebhookEvent) error {
	if err := p.WebhookPublisher.PublishWebhook(ctx, event); err != nil {
		return err
	}
	if event.EventName == types.WebhookEventSubscriptionPlanChanged && !p.failed {
		p.failed = true
		return ierr.NewError("publish acknowledgement lost").Mark(ierr.ErrInternal)
	}
	return nil
}

func (s *SubscriptionChangeV2Suite) subPlanID() string {
	sub, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), s.td.sub.ID)
	s.Require().NoError(err)
	return sub.PlanID
}

func (s *SubscriptionChangeV2Suite) startUpgradeCheckout() (string, string) {
	s.enablePayFirstCheckout()
	result, err := s.payFirstService().executePlanChangePayFirst(
		s.payFirstContext(), s.td.sub.ID,
		s.changeRequest(s.td.pro.ID, types.ProrationBehaviorCreateProrations),
		s.payFirstCheckout(), s.td.starter.ID,
	)
	s.Require().NoError(err)
	s.Require().NotNil(result.checkoutSession, "a prorated upgrade with a charge is paid first")
	return result.checkoutSession.ID, lo.FromPtr(result.checkoutSession.CheckoutInvoiceID)
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_ChargedUpgradeWaitsForPayment() {
	ctx := s.GetContext()
	invoicesBefore := s.countInvoices()

	sessionID, invoiceID := s.startUpgradeCheckout()

	s.Equal(s.td.starter.ID, s.subPlanID(), "an unpaid upgrade is never applied")
	s.Len(s.liveLineItems(), 1)
	s.Equal(s.td.starterBase.ID, s.liveLineItems()[0].PriceID)

	draft, err := s.GetStores().InvoiceRepo.Get(ctx, invoiceID)
	s.Require().NoError(err)
	s.Equal(types.InvoiceStatusDraft, draft.InvoiceStatus)
	s.True(draft.Total.IsPositive())
	s.Equal(invoicesBefore+1, s.countInvoices())

	session, err := s.GetStores().CheckoutSessionRepo.Get(ctx, sessionID)
	s.Require().NoError(err)
	s.Equal(types.CheckoutActionChangePlan, session.Action)
	params := session.Configuration.ChangePlanParams
	s.Require().NotNil(params)
	s.Equal(s.td.starter.ID, params.FromPlanID)
	s.Equal(types.SourceCustomerPortal, params.Source)

	_, err = s.payFirstService().executePlanChangePayFirst(
		s.payFirstContext(), s.td.sub.ID,
		s.changeRequest(s.td.pro.ID, types.ProrationBehaviorCreateProrations),
		s.payFirstCheckout(), s.td.starter.ID,
	)
	s.True(ierr.IsAlreadyExists(err), "a second payment-gated change waits for the open checkout: %v", err)
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_OpenCheckoutDoesNotReduceMerchantDowngradeCredit() {
	for name, request := range map[string]func(string) dto.SubscriptionChangeV2Request{
		"same billing period": func(planID string) dto.SubscriptionChangeV2Request {
			return s.changeRequest(planID, types.ProrationBehaviorCreateProrations)
		},
		"billing period reset": s.resetRequest,
	} {
		s.Run(name, func() {
			s.SetupTest()
			ctx := s.GetContext()
			s.recordBilled(s.td.baseLine.ID, s.td.starterBase.Amount)
			basic := s.createPlan("Basic", "basic")
			s.createFixedPrice(basic.ID, "base_fee", 5)
			req := request(basic.ID)

			before, err := s.payFirstService().PreviewPlanChange(ctx, s.td.sub.ID, req)
			s.Require().NoError(err)
			expected := s.walletCredit(before)

			s.startUpgradeCheckout()

			during, err := s.payFirstService().PreviewPlanChange(ctx, s.td.sub.ID, req)
			s.Require().NoError(err)
			s.InDelta(expected.InexactFloat64(), s.walletCredit(during).InexactFloat64(), 0.01, "preview credit moved")

			applied, err := s.payFirstService().ExecutePlanChange(ctx, s.td.sub.ID, req, time.Now().UTC())
			s.Require().NoError(err)
			s.InDelta(expected.InexactFloat64(), s.walletCredit(applied).InexactFloat64(), 0.01, "applied credit moved")
		})
	}
}

func (s *SubscriptionChangeV2Suite) walletCredit(resp *dto.SubscriptionChangeV2Response) decimal.Decimal {
	s.Require().Len(resp.ChangedResources.Invoices, 1)
	changed := resp.ChangedResources.Invoices[0]
	s.Require().Equal(dto.ChangedInvoiceActionWalletCredit, changed.Action)
	s.Require().NotNil(changed.WalletTransaction)
	return changed.WalletTransaction.Amount
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_OnlyOpenPlanChangesLeaveCancellationCreditWhole() {
	ctx := s.GetContext()
	s.recordBilled(s.td.baseLine.ID, s.td.starterBase.Amount)
	credit := func() decimal.Decimal {
		result, err := NewProrationService(s.payFirstParams()).CalculateSubscriptionCancellationProration(
			ctx, s.td.sub, []*subscription.SubscriptionLineItem{s.td.baseLine},
			types.CancellationTypeImmediate, time.Now().UTC(), "cancelled", types.ProrationBehaviorCreateProrations)
		s.Require().NoError(err)
		return result.TotalProrationAmount.Abs()
	}

	before := credit()
	s.Require().True(before.IsPositive())
	sessionID, _ := s.startUpgradeCheckout()
	s.InDelta(before.InexactFloat64(), credit().InexactFloat64(), 0.01, "an open plan change reduced the credit")

	session, err := s.GetStores().CheckoutSessionRepo.Get(ctx, sessionID)
	s.Require().NoError(err)
	session.Action = types.CheckoutActionModifySubscription
	s.Require().NoError(s.GetStores().CheckoutSessionRepo.Update(ctx, session))
	s.True(credit().LessThan(before.Sub(decimal.NewFromInt(1))), "an open quantity change must keep its credit reserved")
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_RemovingAChargeKeepsTheOpenCheckoutCreditReserved() {
	ctx := s.GetContext()
	s.recordBilled(s.td.baseLine.ID, s.td.starterBase.Amount)
	_, invoiceID := s.startUpgradeCheckout()
	reserved := decimal.Zero
	lines, err := s.GetStores().InvoiceLineItemRepo.ListByInvoiceID(ctx, invoiceID)
	s.Require().NoError(err)
	for _, line := range lines {
		if line.Amount.IsNegative() {
			reserved = reserved.Add(line.Amount.Neg())
		}
	}
	s.Require().True(reserved.IsPositive())

	_, err = s.payFirstService().DeleteSubscriptionLineItem(ctx, s.td.baseLine.ID, dto.DeleteSubscriptionLineItemRequest{
		ProrationBehavior: types.ProrationBehaviorCreateProrations,
	})
	s.Require().NoError(err)

	wallets, err := s.GetStores().WalletRepo.GetWalletsByFilter(ctx, &types.WalletFilter{QueryFilter: types.NewNoLimitQueryFilter()})
	s.Require().NoError(err)
	s.Require().Len(wallets, 1)
	s.True(reserved.Add(wallets[0].Balance).LessThanOrEqual(s.td.starterBase.Amount),
		"%s reserved and %s credited exceed the %s billed", reserved, wallets[0].Balance, s.td.starterBase.Amount)
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_OpenCheckoutDoesNotReducePrepaidCancellationCredit() {
	ctx := s.GetContext()
	s.recordBilled(s.td.baseLine.ID, s.td.starterBase.Amount)
	sessionID, _ := s.startUpgradeCheckout()

	line := *s.td.baseLine
	line.Price = s.td.starterBase
	prepaid := func() *invoice.BilledAmounts {
		entries, err := (&prorationService{serviceParams: s.payFirstParams()}).prepaidPlanEntries(
			ctx, s.td.sub, []*subscription.SubscriptionLineItem{&line}, time.Now().UTC())
		s.Require().NoError(err)
		s.Require().Len(entries, 1)
		return entries[0].prepaid
	}

	open := prepaid()
	s.True(open.Charged().Equal(s.td.starterBase.Amount))
	s.True(open.Credited().IsZero(), "unpaid checkout counted as credit: %s", open.Credited())

	completed, err := s.GetStores().CheckoutSessionRepo.MarkCompleted(ctx, sessionID, time.Now().UTC(), nil)
	s.Require().NoError(err)
	s.Require().True(completed)
	s.True(prepaid().Credited().IsPositive(), "a paid checkout's credit must not be given twice")
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_RechecksPendingCheckoutAtExecution() {
	for _, deferred := range []bool{false, true} {
		s.Run(fmt.Sprint(deferred), func() {
			s.SetupTest()
			s.startUpgradeCheckout()
			lateral := s.createPlan("Lateral", "lateral")
			s.createFixedPrice(lateral.ID, "base_fee", 20)
			req := s.changeRequest(lateral.ID, types.ProrationBehaviorNone)
			if deferred {
				req = s.deferredRequest(lateral.ID)
			}

			_, err := s.payFirstService().executePlanChangeWithoutCheckout(s.payFirstContext(), s.td.sub.ID, req, time.Now().UTC(), s.td.starter.ID)

			s.True(ierr.IsAlreadyExists(err), "a checkout reserved after the initial read must block final execution: %v", err)
			s.Equal(s.td.starter.ID, s.subPlanID())
			s.Nil(s.pendingPlanChange())
		})
	}
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_FallbackRejectsChangedSource() {
	for _, deferred := range []bool{false, true} {
		s.Run(fmt.Sprint(deferred), func() {
			s.SetupTest()
			lateral := s.createPlan("Lateral", "lateral")
			s.createFixedPrice(lateral.ID, "base_fee", 20)
			_, err := s.svc.ExecutePlanChange(s.GetContext(), s.td.sub.ID,
				s.changeRequest(lateral.ID, types.ProrationBehaviorNone), time.Now().UTC())
			s.Require().NoError(err)
			invoicesBefore := s.countInvoices()
			req := s.changeRequest(s.td.pro.ID, types.ProrationBehaviorNone)
			if deferred {
				req = s.deferredRequest(s.td.pro.ID)
			}

			_, err = s.payFirstService().executePlanChangeWithoutCheckout(
				s.payFirstContext(), s.td.sub.ID, req, time.Now().UTC(), s.td.starter.ID)

			s.True(ierr.IsInvalidOperation(err), "fallback must reject policies prepared for another plan: %v", err)
			s.Equal(lateral.ID, s.subPlanID())
			s.Nil(s.pendingPlanChange())
			s.Equal(invoicesBefore, s.countInvoices())
		})
	}
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_ChargedUpgradeNeedsCheckout() {
	s.enablePayFirstCheckout()

	_, err := s.payFirstService().executePlanChangePayFirst(
		s.payFirstContext(), s.td.sub.ID,
		s.changeRequest(s.td.pro.ID, types.ProrationBehaviorCreateProrations),
		nil, s.td.starter.ID,
	)

	s.True(ierr.IsValidation(err), "error: %v", err)
	s.Equal(s.td.starter.ID, s.subPlanID())
	s.Equal(0, s.countInvoices())
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_RejectsAnchorAtEffectBeforeCheckout() {
	s.enablePayFirstCheckout()

	req := s.changeRequest(s.td.pro.ID, types.ProrationBehaviorCreateProrations)
	req.BillingPeriodBehaviour = types.BillingPeriodBehaviourAnchorAtEffect
	_, err := s.payFirstService().executePlanChangePayFirst(
		s.payFirstContext(), s.td.sub.ID, req, s.payFirstCheckout(), s.td.starter.ID,
	)

	s.True(ierr.IsValidation(err), "an anchored replay cannot reproduce the paid quote: %v", err)
	s.Equal(s.td.starter.ID, s.subPlanID())
	s.Equal(0, s.countInvoices())
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_RejectsAPreparedSourceThatMoved() {
	s.enablePayFirstCheckout()

	// The caller prepared a pro upgrade while the subscription was on starter;
	// by execution time the subscription has already moved to another plan.
	lateral := s.createPlan("Lateral", "lateral")
	s.createFixedPrice(lateral.ID, "base_fee", 20)
	_, err := s.svc.ExecutePlanChange(s.GetContext(), s.td.sub.ID,
		s.changeRequest(lateral.ID, types.ProrationBehaviorNone), time.Now().UTC())
	s.Require().NoError(err)

	invoicesBefore := s.countInvoices()

	_, err = s.payFirstService().executePlanChangePayFirst(
		s.payFirstContext(), s.td.sub.ID,
		s.changeRequest(s.td.pro.ID, types.ProrationBehaviorCreateProrations),
		s.payFirstCheckout(), s.td.starter.ID,
	)

	s.True(ierr.IsInvalidOperation(err), "a rule resolved for the old source plan must not apply: %v", err)
	s.Equal(lateral.ID, s.subPlanID())
	s.Equal(invoicesBefore, s.countInvoices())
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_PaidCheckoutAppliesTheChangeOnce() {
	ctx := s.GetContext()
	sessionID, invoiceID := s.startUpgradeCheckout()
	draft, err := s.GetStores().InvoiceRepo.Get(ctx, invoiceID)
	s.Require().NoError(err)
	invoicesBefore := s.countInvoices()
	s.GetWebhookPublisher().(interface{ Reset() }).Reset()
	checkoutSvc := &checkoutSessionService{ServiceParams: s.payFirstParams()}
	webhookCtx := types.SetActor(ctx, types.Actor{Type: types.ActorTypeSystem, ID: "razorpay"}, types.SourceWebhook)

	session, err := s.GetStores().CheckoutSessionRepo.Get(ctx, sessionID)
	s.Require().NoError(err)
	s.Require().NoError(s.payFirstService().applyPaidPlanChange(webhookCtx, session), "an earlier delivery applied the change and stopped before finalizing")

	s.Require().NoError(checkoutSvc.CompleteCheckoutSession(webhookCtx, sessionID, &types.CheckoutProviderResult{ProviderPaymentIntentID: "pi_plan_change"}),
		"the next delivery resumes at finalization instead of refusing its own change")
	err = checkoutSvc.CompleteCheckoutSession(webhookCtx, sessionID, &types.CheckoutProviderResult{ProviderPaymentIntentID: "pi_plan_change"})
	s.True(ierr.IsAlreadyExists(err), "a replayed completion stops at the session layer: %v", err)

	s.Equal(s.td.pro.ID, s.subPlanID())
	live := s.liveLineItems()
	s.Require().Len(live, 1, "the second completion must not swap the plan again")
	s.Equal(s.td.proBase.ID, live[0].PriceID)

	paid, err := s.GetStores().InvoiceRepo.Get(ctx, invoiceID)
	s.Require().NoError(err)
	s.Equal(types.InvoiceStatusFinalized, paid.InvoiceStatus)
	s.Equal(types.PaymentStatusSucceeded, paid.PaymentStatus)
	invoiceItems, err := s.GetStores().InvoiceLineItemRepo.ListByInvoiceID(ctx, invoiceID)
	s.Require().NoError(err)
	for _, item := range invoiceItems {
		if item.Amount.IsPositive() && item.SubscriptionLineItemID != nil {
			persisted, getErr := s.GetStores().SubscriptionLineItemRepo.Get(ctx, *item.SubscriptionLineItemID)
			s.Require().NoError(getErr, "a paid charge must reference a persisted subscription item")
			s.Equal(lo.FromPtr(item.PriceID), persisted.PriceID)
		}
	}
	s.True(paid.Total.Equal(draft.Total), "the customer pays exactly the quoted amount")
	s.Equal(invoicesBefore, s.countInvoices(), "the paid change issues no second invoice")

	planChanged := lo.Filter(s.GetPublishedWebhooks(), func(e *types.WebhookEvent, _ int) bool {
		return e.EventName == types.WebhookEventSubscriptionPlanChanged
	})
	s.Require().Len(planChanged, 1)
	var event webhookDto.InternalSubscriptionEvent
	s.Require().NoError(json.Unmarshal(planChanged[0].Payload, &event))
	s.Equal(types.SourceCustomerPortal, event.Source, "attributed to the initiator, not the provider webhook that completed it")
	s.Equal(&webhookDto.EventActor{Type: types.ActorTypeCustomer, ID: s.td.customer.ID}, event.Actor)
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_CompletionRetryDoesNotRepublishTransition() {
	ctx := s.GetContext()
	sessionID, _ := s.startUpgradeCheckout()
	s.GetWebhookPublisher().(interface{ Reset() }).Reset()
	params := s.payFirstParams()
	params.CheckoutSessionRepo = &failCheckoutCompletionOnce{Repository: params.CheckoutSessionRepo}
	checkoutSvc := &checkoutSessionService{ServiceParams: params}
	result := &types.CheckoutProviderResult{ProviderPaymentIntentID: "pi_retry"}

	s.Require().Error(checkoutSvc.CompleteCheckoutSession(ctx, sessionID, result))
	first := lo.Filter(s.GetPublishedWebhooks(), func(e *types.WebhookEvent, _ int) bool {
		return e.EventName == types.WebhookEventSubscriptionPlanChanged
	})
	s.Require().Len(first, 1)
	var payload struct {
		Subscription *dto.SubscriptionResponse `json:"subscription"`
	}
	s.Require().NoError(json.Unmarshal(first[0].Payload, &payload))
	s.Require().NotNil(payload.Subscription, "the event must retain the applied transition, not fetch a later state")
	s.Equal(s.td.pro.ID, payload.Subscription.PlanID)

	s.Require().NoError(checkoutSvc.CompleteCheckoutSession(ctx, sessionID, result))
	after := lo.Filter(s.GetPublishedWebhooks(), func(e *types.WebhookEvent, _ int) bool {
		return e.EventName == types.WebhookEventSubscriptionPlanChanged
	})
	s.Require().Len(after, 1, "retrying the completion write must not publish a second transition")
	s.Equal(first[0].ID, after[0].ID)
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_PublicationRetryKeepsEventIdentityAndSnapshot() {
	ctx := s.GetContext()
	sessionID, _ := s.startUpgradeCheckout()
	s.GetWebhookPublisher().(interface{ Reset() }).Reset()
	params := s.payFirstParams()
	params.WebhookPublisher = &failPlanChangePublicationOnce{WebhookPublisher: params.WebhookPublisher}
	checkoutSvc := &checkoutSessionService{ServiceParams: params}
	result := &types.CheckoutProviderResult{ProviderPaymentIntentID: "pi_publish_retry"}

	s.Require().Error(checkoutSvc.CompleteCheckoutSession(ctx, sessionID, result))
	first := lo.Filter(s.GetPublishedWebhooks(), func(e *types.WebhookEvent, _ int) bool {
		return e.EventName == types.WebhookEventSubscriptionPlanChanged
	})
	s.Require().Len(first, 1)
	_, err := s.svc.ExecutePlanChange(ctx, s.td.sub.ID, s.changeRequest(s.td.starter.ID, types.ProrationBehaviorNone), time.Now().UTC())
	s.Require().NoError(err)

	s.Require().NoError(checkoutSvc.CompleteCheckoutSession(ctx, sessionID, result))
	replayed := lo.Filter(s.GetPublishedWebhooks(), func(e *types.WebhookEvent, _ int) bool {
		return e.ID == first[0].ID
	})
	s.Require().Len(replayed, 2, "an uncertain publication retries the same transition identity")
	s.Equal(first[0].Payload, replayed[1].Payload)
	var payload struct {
		Subscription *dto.SubscriptionResponse `json:"subscription"`
	}
	s.Require().NoError(json.Unmarshal(replayed[1].Payload, &payload))
	s.Require().NotNil(payload.Subscription)
	s.Equal(s.td.pro.ID, payload.Subscription.PlanID)
	s.Equal(s.td.starter.ID, s.subPlanID(), "the later tenant change is not overwritten")
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_UnpaidCheckoutLeavesThePlan() {
	tests := []struct {
		name   string
		reason error
	}{
		{"abandoned", nil},
		{"payment failed", errors.New("card_declined")},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.SetupTest()
			ctx := s.GetContext()
			sessionID, invoiceID := s.startUpgradeCheckout()
			checkoutSvc := &checkoutSessionService{ServiceParams: s.payFirstParams()}
			session, err := s.GetStores().CheckoutSessionRepo.Get(ctx, sessionID)
			s.Require().NoError(err)

			s.Require().NoError(checkoutSvc.cleanupCheckoutSession(ctx, session, tt.reason, false))

			s.Equal(s.td.starter.ID, s.subPlanID())
			s.Equal(s.td.starterBase.ID, s.liveLineItems()[0].PriceID)
			draft, err := s.GetStores().InvoiceRepo.Get(ctx, invoiceID)
			s.Require().NoError(err)
			s.Equal(types.InvoiceStatusDraft, draft.InvoiceStatus, "the unpaid draft is never finalized")
			s.NotEqual(types.StatusPublished, draft.Status, "the unpaid draft is no longer collectable")
		})
	}
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_PaidCheckoutRefusesAStaleQuote() {
	tests := []struct {
		name     string
		meantime func(ctx context.Context)
	}{
		{
			name: "plan changed",
			meantime: func(ctx context.Context) {
				lateral := s.createPlan("Lateral", "lateral")
				s.createFixedPrice(lateral.ID, "base_fee", 20)
				_, err := s.svc.ExecutePlanChange(ctx, s.td.sub.ID, s.changeRequest(lateral.ID, types.ProrationBehaviorNone), time.Now().UTC())
				s.Require().NoError(err)
			},
		},
		{
			name: "plan changed and changed back",
			meantime: func(ctx context.Context) {
				middle := s.createPlan("Middle", "middle")
				s.createFixedPrice(middle.ID, "base_fee", 30)
				for _, planID := range []string{middle.ID, s.td.starter.ID} {
					_, err := s.svc.ExecutePlanChange(ctx, s.td.sub.ID, s.changeRequest(planID, types.ProrationBehaviorCreateProrations), time.Now().UTC())
					s.Require().NoError(err)
				}
			},
		},
		{
			name: "billing period renewed",
			meantime: func(ctx context.Context) {
				sub, err := s.GetStores().SubscriptionRepo.Get(ctx, s.td.sub.ID)
				s.Require().NoError(err)
				sub.CurrentPeriodStart = time.Now().UTC().Add(time.Hour)
				s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
			},
		},
		{
			name: "subscription cancelled",
			meantime: func(ctx context.Context) {
				sub := s.currentSub()
				sub.SubscriptionStatus = types.SubscriptionStatusCancelled
				s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
			},
		},
		{
			name: "cancellation scheduled",
			meantime: func(ctx context.Context) {
				sub := s.currentSub()
				sub.CancelAtPeriodEnd = true
				s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
			},
		},
		{
			name: "cancellation date set",
			meantime: func(ctx context.Context) {
				sub := s.currentSub()
				sub.CancelAt = lo.ToPtr(time.Now().UTC().Add(time.Hour))
				s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
			},
		},
		{
			name: "target price changed",
			meantime: func(ctx context.Context) {
				proBase, err := s.GetStores().PriceRepo.Get(ctx, s.td.proBase.ID)
				s.Require().NoError(err)
				proBase.Amount = proBase.Amount.Add(decimal.NewFromInt(50))
				s.Require().NoError(s.GetStores().PriceRepo.Update(ctx, proBase, false))
			},
		},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.SetupTest()
			ctx := s.GetContext()
			sessionID, _ := s.startUpgradeCheckout()
			tt.meantime(ctx)
			planBefore := s.subPlanID()
			checkoutSvc := &checkoutSessionService{ServiceParams: s.payFirstParams()}

			err := checkoutSvc.CompleteCheckoutSession(ctx, sessionID, &types.CheckoutProviderResult{ProviderPaymentIntentID: "pi_stale"})

			s.True(ierr.IsInvalidOperation(err), "error: %v", err)
			s.Equal(planBefore, s.subPlanID(), "a payment for a stale quote must not change the plan")
			session, getErr := s.GetStores().CheckoutSessionRepo.Get(ctx, sessionID)
			s.Require().NoError(getErr)
			s.True(session.CheckoutStatus.IsTerminal(), "a stale quote fails the session so a late capture can refund")
		})
	}
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_RejectsMissingQuotedUsagePrice() {
	ctx := s.GetContext()
	usage := s.createUsagePriceWithSequence(s.td.pro.ID, 1)
	sessionID, invoiceID := s.startUpgradeCheckout()
	session, err := s.GetStores().CheckoutSessionRepo.Get(ctx, sessionID)
	s.Require().NoError(err)
	s.Require().Contains(session.Configuration.ChangePlanParams.OpeningLineItemIDs, usage.ID)
	usage.Status = types.StatusArchived
	s.Require().NoError(s.GetStores().PriceRepo.Update(ctx, usage, false))
	checkoutSvc := &checkoutSessionService{ServiceParams: s.payFirstParams()}

	err = checkoutSvc.CompleteCheckoutSession(ctx, sessionID, &types.CheckoutProviderResult{ProviderPaymentIntentID: "pi_missing_usage"})

	s.True(ierr.IsInvalidOperation(err), "the same charge must not conceal a missing usage price: %v", err)
	s.Equal(s.td.starter.ID, s.subPlanID())
	session, err = s.GetStores().CheckoutSessionRepo.Get(ctx, sessionID)
	s.Require().NoError(err)
	s.True(session.CheckoutStatus.IsTerminal())
	inv, err := s.GetStores().InvoiceRepo.Get(ctx, invoiceID)
	s.Require().NoError(err)
	s.NotEqual(types.InvoiceStatusFinalized, inv.InvoiceStatus)
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_PauseRemainsRetriable() {
	ctx := s.GetContext()
	sessionID, _ := s.startUpgradeCheckout()
	subSvc := s.payFirstService()
	_, err := subSvc.PauseSubscription(ctx, s.td.sub.ID, &dto.PauseSubscriptionRequest{})
	s.Require().NoError(err)
	checkoutSvc := &checkoutSessionService{ServiceParams: s.payFirstParams()}
	result := &types.CheckoutProviderResult{ProviderPaymentIntentID: "pi_pause"}

	err = checkoutSvc.CompleteCheckoutSession(ctx, sessionID, result)

	s.True(ierr.IsValidation(err), "pause is recoverable: %v", err)
	session, err := s.GetStores().CheckoutSessionRepo.Get(ctx, sessionID)
	s.Require().NoError(err)
	s.False(session.CheckoutStatus.IsTerminal())
	s.Equal(s.td.starter.ID, s.subPlanID())
	_, err = subSvc.ResumeSubscription(ctx, s.td.sub.ID, &dto.ResumeSubscriptionRequest{})
	s.Require().NoError(err)
	s.Require().NoError(checkoutSvc.CompleteCheckoutSession(ctx, sessionID, result))
	s.Equal(s.td.pro.ID, s.subPlanID())
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_RejectsDelegatedPayerBeforeCheckout() {
	s.enablePayFirstCheckout()
	payer := &customer.Customer{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER), ExternalID: "different_payer",
		BaseModel: types.GetDefaultBaseModel(s.GetContext()),
	}
	s.Require().NoError(s.GetStores().CustomerRepo.Create(s.GetContext(), payer))
	sub := s.currentSub()
	sub.InvoicingCustomerID = &payer.ID
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(s.GetContext(), sub))

	_, err := s.payFirstService().executePlanChangePayFirst(
		s.payFirstContext(), s.td.sub.ID,
		s.changeRequest(s.td.pro.ID, types.ProrationBehaviorCreateProrations),
		s.payFirstCheckout(), s.td.starter.ID,
	)

	s.True(ierr.IsInvalidOperation(err), "delegated payer checkout must fail before creating a payment: %v", err)
	s.Equal(0, s.countInvoices())
	s.Equal(s.td.starter.ID, s.subPlanID())
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_AppliedCheckoutSurvivesTerminationAndExpiry() {
	for _, cancel := range []bool{false, true} {
		s.Run(fmt.Sprint(cancel), func() {
			s.SetupTest()
			ctx := s.GetContext()
			sessionID, invoiceID := s.startUpgradeCheckout()
			session, err := s.GetStores().CheckoutSessionRepo.Get(ctx, sessionID)
			s.Require().NoError(err)
			s.Require().NoError(s.payFirstService().applyPaidPlanChange(ctx, session))
			checkoutSvc := &checkoutSessionService{ServiceParams: s.payFirstParams()}

			_, err = checkoutSvc.terminateCheckoutSession(ctx, session, nil, cancel)
			s.True(ierr.IsInvalidOperation(err), "a stale session snapshot must not delete an applied checkout: %v", err)
			stored, err := s.GetStores().CheckoutSessionRepo.Get(ctx, sessionID)
			s.Require().NoError(err)
			stored.ExpiresAt = time.Now().UTC().Add(-time.Hour)
			s.Require().NoError(s.GetStores().CheckoutSessionRepo.Update(ctx, stored))
			s.Require().NoError(checkoutSvc.CompleteCheckoutSession(ctx, sessionID, &types.CheckoutProviderResult{ProviderPaymentIntentID: "pi_recovery"}))
			paid, err := s.GetStores().InvoiceRepo.Get(ctx, invoiceID)
			s.Require().NoError(err)
			s.Equal(types.InvoiceStatusFinalized, paid.InvoiceStatus)
			s.Equal(types.PaymentStatusSucceeded, paid.PaymentStatus)
			s.Equal(types.StatusPublished, paid.Status)
		})
	}
}
