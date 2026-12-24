package marketplace

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/usagerecord"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

func previousLocalDay(at time.Time, timezone string) (time.Time, time.Time, error) {
	if timezone == "" {
		timezone = types.DefaultTimezone
	}
	loc, err := time.LoadLocation(timezone)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	y, m, d := at.In(loc).Date()
	midnight := time.Date(y, m, d, 0, 0, 0, 0, loc)
	return midnight.AddDate(0, 0, -1).UTC(), midnight.UTC(), nil
}

// Compute usage outside the transaction. Serialize only the read/append step,
// including the first insert when there is no usage row to lock yet.
func (a *SnapshotActivities) recordDailyIncrease(ctx context.Context, rec *usagerecord.UsageRecord) error {
	return a.db.WithTx(ctx, func(tx context.Context) error {
		sub, err := a.subscriptionRepo.GetForUpdate(tx, rec.SubscriptionID)
		if err != nil {
			return err
		}
		if sub.SubscriptionStatus == types.SubscriptionStatusCancelled {
			return nil
		}
		filter := types.NewNoLimitUsageRecordFilter()
		filter.SubscriptionID = rec.SubscriptionID
		filter.PeriodStart, filter.PeriodEnd = &rec.PeriodStart, &rec.PeriodEnd
		rows, err := a.usageRecordRepo.List(tx, filter)
		if err != nil {
			return err
		}
		rec.UsagePolicy = types.MarketplaceUsagePolicyDaily
		rec.CumulativeAmount = rec.Amount.Truncate(types.GetCurrencyPrecision(rec.Currency))
		rec.Amount = dailyIncrease(tx, a.logger, rec.CumulativeAmount, rows, rec.SubscriptionID)
		if !rec.Amount.IsPositive() {
			return nil
		}
		return createDailyRecord(tx, a.usageRecordRepo, rec, rec.AWSUsageTime())
	})
}

// Count pending records too: the reporter retries them independently. Truncate
// the running total before subtraction so fractional cents can accumulate.
func dailyIncrease(ctx context.Context, log *logger.Logger, total decimal.Decimal, rows []*usagerecord.UsageRecord, subscriptionID string) decimal.Decimal {
	recorded := decimal.Zero
	for _, row := range rows {
		recorded = recorded.Add(row.Amount)
	}
	if total.LessThan(recorded) {
		log.Warn(ctx, "skipping negative marketplace adjustment", "subscription_id", subscriptionID, "total", total, "recorded", recorded)
		return decimal.Zero
	}
	return total.Sub(recorded)
}

// createOrGetDailyPolicyCancellationRecord combines the previous day's missing increase and today's
// partial charge into one AWS submission. The final record is immutable on
// retry, even if more events arrive after termination.
func (a *FlushActivities) createOrGetDailyPolicyCancellationRecord(ctx context.Context, subscriptionID string, end, agreementStart time.Time) (*usagerecord.UsageRecord, error) {
	filter := types.NewNoLimitUsageRecordFilter()
	filter.SubscriptionID, filter.PeriodEnd = subscriptionID, &end
	existing, err := a.usageRecordRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	for _, row := range existing {
		if isDailyPolicyCancellationRecord(row, end) {
			return row, nil
		}
	}

	sub, _, err := a.subscriptionRepo.GetWithLineItems(ctx, subscriptionID)
	if err != nil {
		return nil, err
	}
	cust, err := a.customerRepo.Get(ctx, sub.CustomerID)
	if err != nil {
		return nil, err
	}
	yesterday, today, err := previousLocalDay(end, cust.Timezone)
	if err != nil {
		return nil, err
	}
	rec := &usagerecord.UsageRecord{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_USAGE_RECORD),
		SubscriptionID:     sub.ID,
		PlanID:             sub.PlanID,
		CustomerID:         sub.CustomerID,
		CustomerExternalID: cust.ExternalID,
		EnvironmentID:      types.GetEnvironmentID(ctx),
		UsagePolicy:        types.MarketplaceUsagePolicyDaily,
		PeriodStart:        yesterday,
		PeriodEnd:          end,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	// Store the cancellation instant even when the workflow waited for usage.
	rec.CreatedAt = end
	if agreementStart.After(rec.PeriodStart) {
		rec.PeriodStart = agreementStart
	}
	for _, window := range [][2]time.Time{{yesterday, today}, {today, end}} {
		start, stop := window[0], window[1]
		if !stop.After(start) || !stop.After(agreementStart) {
			continue
		}
		filter.PeriodStart, filter.PeriodEnd = &start, &stop
		rows, err := a.usageRecordRepo.List(ctx, filter)
		if err != nil {
			return nil, err
		}
		if agreementStart.After(start) {
			start = agreementStart
		}
		usage, err := a.subscriptionService.GetMeterUsageBySubscription(ctx, &dto.GetUsageBySubscriptionRequest{
			SubscriptionID: subscriptionID,
			StartTime:      start,
			EndTime:        stop,
			Source:         string(types.UsageSourceInvoiceCreation),
		})
		if err != nil {
			return nil, err
		}
		_, total, err := a.billingService.CalculateMeterUsageCharges(ctx, sub, usage, start, stop, types.UsageSourceInvoiceCreation, nil)
		if err != nil {
			return nil, err
		}
		rec.Currency = usage.Currency
		total = total.Truncate(types.GetCurrencyPrecision(rec.Currency))
		rec.Amount = rec.Amount.Add(dailyIncrease(ctx, a.logger, total, rows, subscriptionID))
	}
	if !rec.Amount.IsPositive() {
		return nil, nil
	}

	if err := createDailyRecord(ctx, a.usageRecordRepo, rec, end.Add(-reportTimestampSafetyMargin)); err != nil {
		return nil, err
	}
	return rec, nil
}

// At midnight a scheduled increase may end at cancellation too. Only daily
// increases carry a positive cumulative amount.
func isDailyPolicyCancellationRecord(rec *usagerecord.UsageRecord, cancelAt time.Time) bool {
	return rec.UsagePolicy == types.MarketplaceUsagePolicyDaily && rec.PeriodEnd.Equal(cancelAt) &&
		rec.CreatedAt.Equal(cancelAt) && rec.CumulativeAmount.IsZero()
}

func createDailyRecord(ctx context.Context, repo usagerecord.Repository, rec *usagerecord.UsageRecord, reportAt time.Time) error {
	// AWS cannot amend an occupied metering hour, even when the amounts
	// happen to be identical. Surface the conflict instead of claiming success.
	hour := reportAt.UTC().Truncate(time.Hour)
	filter := types.NewNoLimitUsageRecordFilter()
	filter.SubscriptionID = rec.SubscriptionID
	filter.TimeRangeFilter = &types.TimeRangeFilter{StartTime: &hour}
	recent, err := repo.List(ctx, filter)
	if err != nil {
		return err
	}
	for _, row := range recent {
		if row.AWSUsageTime().UTC().Truncate(time.Hour).Equal(hour) {
			return ierr.NewError("AWS metering hour already occupied").
				WithReportableDetails(map[string]any{"subscription_id": rec.SubscriptionID, "usage_record_id": row.ID, "amount": rec.Amount}).
				Mark(ierr.ErrAlreadyExists)
		}
	}
	return repo.Create(ctx, rec)
}
