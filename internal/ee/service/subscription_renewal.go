package service

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

func (s *subscriptionService) RaiseDueRenewalInvoices(ctx context.Context) error {
	envs, err := s.SettingsRepo.ListEnvironmentsWithSetting(ctx, types.SettingKeySubscriptionConfig)
	if err != nil {
		return err
	}
	for _, env := range envs {
		if err := ctx.Err(); err != nil {
			return err
		}
		envCtx := types.SetEnvironmentID(types.SetTenantID(ctx, env.TenantID), env.EnvironmentID)
		if err := s.raiseEnvironmentRenewals(envCtx); err != nil {
			s.Logger.Error(envCtx, "failed to process environment renewals", "error", err)
		}
	}
	return ctx.Err()
}

func (s *subscriptionService) ApplyRenewalPaymentGateAtRollover(ctx context.Context, sub *subscription.Subscription) error {
	if sub.SubscriptionStatus != types.SubscriptionStatusActive ||
		!types.PaymentBehavior(sub.PaymentBehavior).IsIncompleteType() ||
		types.CollectionMethod(sub.CollectionMethod) != types.CollectionMethodChargeAutomatically {
		return nil
	}

	ctx = types.WithForceWriter(ctx)
	renewal, err := findRenewalInvoice(ctx, s.InvoiceRepo, sub.ID, sub.CurrentPeriodStart)
	if err != nil || renewal == nil || renewal.InvoiceStatus != types.InvoiceStatusFinalized ||
		!renewal.AmountRemaining.IsPositive() {
		return err
	}
	if renewal.PaymentStatus != types.PaymentStatusFailed {
		// A gateway can record an unsuccessful payment while the invoice remains pending.
		filter := types.NewNoLimitPaymentFilter()
		filter.Limit = lo.ToPtr(1)
		filter.DestinationType = lo.ToPtr(string(types.PaymentDestinationTypeInvoice))
		filter.DestinationID = &renewal.ID
		filter.PaymentStatus = lo.ToPtr(string(types.PaymentStatusFailed))
		failed, err := s.PaymentRepo.List(ctx, filter)
		if err != nil || len(failed) == 0 {
			return err
		}
	}
	return s.MarkSubscriptionIncomplete(ctx, renewal.ID)
}

func (s *subscriptionService) raiseEnvironmentRenewals(ctx context.Context) error {
	settings := NewSettingsService(s.ServiceParams).(*settingsService)
	config, err := GetSetting[types.SubscriptionConfig](settings, ctx, types.SettingKeySubscriptionConfig)
	if err != nil || config.RenewalInvoiceLeadDays <= 0 {
		return err
	}
	invoiceConfig, err := GetSetting[types.InvoiceConfig](settings, ctx, types.SettingKeyInvoiceConfig)
	if err != nil {
		return err
	}

	const pageSize = 50
	now := clock.Now()
	filter := &types.SubscriptionFilter{
		QueryFilter:        &types.QueryFilter{Limit: lo.ToPtr(pageSize)},
		CurrentPeriodEndGT: &now,
		TimeRangeFilter:    &types.TimeRangeFilter{EndTime: lo.ToPtr(now.AddDate(0, 0, config.RenewalInvoiceLeadDays))},
		SubscriptionStatus: []types.SubscriptionStatus{types.SubscriptionStatusActive},
		SubscriptionTypes:  []types.SubscriptionType{types.SubscriptionTypeStandalone, types.SubscriptionTypeParent},
		Sort: []*types.SortCondition{
			{Field: "current_period_end", Direction: types.SortDirectionAsc},
			{Field: "id", Direction: types.SortDirectionAsc},
		},
	}
	for offset := 0; ; offset += pageSize {
		filter.Offset = &offset
		subs, err := s.SubRepo.List(ctx, filter)
		if err != nil {
			return err
		}
		for _, sub := range subs {
			if err := ctx.Err(); err != nil {
				return err
			}
			subCtx := types.SetUserID(ctx, sub.CreatedBy)
			if err := s.raiseRenewalInvoice(subCtx, sub, config.RenewalInvoiceLeadDays, invoiceConfig.AutoFinalize); err != nil {
				s.Logger.Error(subCtx, "failed to raise renewal invoice", "subscription_id", sub.ID, "error", err)
			}
		}
		if len(subs) < pageSize {
			return nil
		}
	}
}

func (s *subscriptionService) raiseRenewalInvoice(ctx context.Context, sub *subscription.Subscription, leadDays int, autoFinalize bool) error {
	ctx = types.WithForceWriter(ctx)
	invoices := NewInvoiceService(s.ServiceParams)
	existing, err := findRenewalInvoice(ctx, s.InvoiceRepo, sub.ID, sub.CurrentPeriodEnd)
	if err != nil {
		return err
	}
	var draftID string
	needsCompute := true
	if existing == nil {
		draftID, err = s.createRenewalDraft(ctx, sub.ID, leadDays)
		if err != nil || draftID == "" {
			return err
		}
	} else {
		if existing.InvoiceStatus != types.InvoiceStatusDraft {
			return nil
		}
		draftID = existing.ID
		needsCompute = existing.LastComputedAt == nil
	}
	if needsCompute {
		_, skipped, err := invoices.ComputeInvoice(ctx, draftID, nil)
		if err != nil || skipped {
			return err
		}
	}
	if !autoFinalize {
		return nil
	}
	payment := dto.NewPaymentParametersFromSubscription(sub.CollectionMethod, sub.PaymentBehavior, sub.GatewayPaymentMethodID)
	return invoices.ProcessDraftInvoice(ctx, draftID, payment.NormalizePaymentParameters(), sub, types.InvoiceFlowRenewal)
}

func (s *subscriptionService) createRenewalDraft(ctx context.Context, subID string, leadDays int) (string, error) {
	var draftID string
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		sub, err := s.SubRepo.GetForUpdate(txCtx, subID)
		if err != nil {
			return err
		}
		start := sub.CurrentPeriodEnd
		leadStart := start.AddDate(0, 0, -leadDays)
		now := clock.Now()
		if now.Before(leadStart) || !now.Before(start) || !leadStart.After(sub.CurrentPeriodStart) ||
			sub.SubscriptionStatus != types.SubscriptionStatusActive ||
			(sub.SubscriptionType != types.SubscriptionTypeStandalone && sub.SubscriptionType != types.SubscriptionTypeParent) ||
			(sub.CancelAtPeriodEnd && (sub.CancelAt == nil || !sub.CancelAt.After(start))) ||
			(sub.EndDate != nil && !sub.EndDate.After(start)) {
			return nil
		}
		existing, err := findRenewalInvoice(txCtx, s.InvoiceRepo, subID, start)
		if err != nil || existing != nil {
			return err
		}
		end, err := types.NextBillingDate(&types.NextBillingDateParams{
			CurrentPeriodStart: start, BillingAnchor: sub.BillingAnchor, Unit: sub.BillingPeriodCount,
			Period: sub.BillingPeriod, SubscriptionEndDate: sub.EndDate, Timezone: sub.Timezone,
		})
		if err != nil {
			return ierr.WithError(err).WithHint("Failed to calculate next billing date").Mark(ierr.ErrSystem)
		}
		if !start.AddDate(0, 0, leadDays).Before(end) {
			return nil
		}
		items, err := listActiveLineItems(txCtx, s.SubscriptionLineItemRepo, subID, start)
		if err != nil {
			return err
		}
		for _, item := range items {
			if item.StartDate.Before(end) && (item.EndDate.IsZero() || item.EndDate.After(start)) &&
				item.InvoiceCadence != types.InvoiceCadenceAdvance {
				return nil
			}
		}
		req := dto.CreateSubscriptionInvoiceRequest{
			SubscriptionID: subID, PeriodStart: start, PeriodEnd: end,
			ReferencePoint: types.ReferencePointPeriodStart, BillingReason: types.InvoiceBillingReasonSubscriptionRenewal,
		}
		draftReq := req.ToDraftRequest(sub.GetInvoicingCustomerID(), subID, sub.Currency, string(sub.BillingPeriod))
		draftReq.SubscriptionCustomerID = &sub.CustomerID
		draft, err := NewInvoiceService(s.ServiceParams).CreateEmptyDraftInvoice(txCtx, draftReq)
		if err != nil {
			return err
		}
		draftID = draft.ID
		return nil
	})
	return draftID, err
}

func findRenewalInvoice(ctx context.Context, repo invoice.Repository, subID string, start time.Time) (*invoice.Invoice, error) {
	filter := renewalInvoiceFilter(subID)
	filter.PeriodStartGTE, filter.PeriodStartLTE = &start, &start
	return firstRenewalInvoice(ctx, repo, filter)
}

func renewalInvoiceFilter(subID string) *types.InvoiceFilter {
	filter := types.NewInvoiceFilter()
	filter.Limit = lo.ToPtr(1)
	filter.SubscriptionID = subID
	filter.InvoiceType = types.InvoiceTypeSubscription
	filter.BillingReason = types.InvoiceBillingReasonSubscriptionRenewal
	filter.InvoiceStatus = []types.InvoiceStatus{
		types.InvoiceStatusDraft, types.InvoiceStatusFinalized, types.InvoiceStatusSkipped, types.InvoiceStatusVoided,
	}
	filter.SkipLineItems = true
	filter.Sort = []*types.SortCondition{
		{Field: "period_start", Direction: types.SortDirectionDesc},
		{Field: "created_at", Direction: types.SortDirectionAsc},
	}
	return filter
}

func firstRenewalInvoice(ctx context.Context, repo invoice.Repository, filter *types.InvoiceFilter) (*invoice.Invoice, error) {
	invoices, err := repo.List(types.WithForceWriter(ctx), filter)
	if err != nil || len(invoices) == 0 {
		return nil, err
	}
	return invoices[0], nil
}

func renewalCoversPeriod(inv *invoice.Invoice) bool {
	return inv != nil && inv.LastComputedAt != nil && inv.InvoiceStatus != types.InvoiceStatusSkipped
}

func renewalComputationClosed(inv *invoice.Invoice) bool {
	return inv.BillingReason == string(types.InvoiceBillingReasonSubscriptionRenewal) &&
		inv.PeriodStart != nil && !clock.Now().Before(*inv.PeriodStart)
}
