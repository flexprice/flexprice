package ent

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/predicate"
	"github.com/flexprice/flexprice/ent/price"
	"github.com/flexprice/flexprice/ent/subscriptionlineitem"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// endedSourcePrice is a plan or add-on price that has ended, as price sync sees it.
type endedSourcePrice struct {
	EndDate  time.Time
	Sequence int64
}

// endLinesOnMarkedUpCopies ends the published line items that bill a subscription's marked-up copy of one of
// the ended prices, at the later of the line's start and the price's end. lineFilter narrows the line items
// (subscriptions, associations); shouldEnd says whether a line is due given the price its copy was made from.
// Lines are ended through ent with SaveReturning, so the activity log records each one.
func endLinesOnMarkedUpCopies(
	ctx context.Context,
	reader, writer *ent.Client,
	ended map[string]endedSourcePrice,
	lineFilter []predicate.SubscriptionLineItem,
	shouldEnd func(li *ent.SubscriptionLineItem, source endedSourcePrice) bool,
) (int, error) {
	if len(ended) == 0 {
		return 0, nil
	}
	tenantID, environmentID := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)

	copies, err := reader.Price.Query().
		Where(
			price.TenantID(tenantID),
			price.EnvironmentID(environmentID),
			price.Status(string(types.StatusPublished)),
			price.EntityType(types.PRICE_ENTITY_TYPE_SUBSCRIPTION),
			price.OverrideSource(types.PriceOverrideSourceMarkup),
			price.OverriddenPriceIDIn(lo.Keys(ended)...),
		).
		Select(price.FieldID, price.FieldEntityID, price.FieldOverriddenPriceID).
		All(ctx)
	if err != nil {
		return 0, ierr.WithError(err).WithHint("Failed to load marked-up prices").Mark(ierr.ErrDatabase)
	}
	if len(copies) == 0 {
		return 0, nil
	}
	copyByID := lo.SliceToMap(copies, func(p *ent.Price) (string, *ent.Price) { return p.ID, p })

	lines, err := reader.SubscriptionLineItem.Query().
		Where(append([]predicate.SubscriptionLineItem{
			subscriptionlineitem.TenantID(tenantID),
			subscriptionlineitem.EnvironmentID(environmentID),
			subscriptionlineitem.Status(string(types.StatusPublished)),
			subscriptionlineitem.PriceIDIn(lo.Keys(copyByID)...),
		}, lineFilter...)...).
		All(ctx)
	if err != nil {
		return 0, ierr.WithError(err).WithHint("Failed to load marked-up line items").Mark(ierr.ErrDatabase)
	}

	// Lines due to end on the same date are ended in one update.
	idsByEnd := make(map[time.Time][]string)
	for _, li := range lines {
		copied := copyByID[li.PriceID]
		if copied == nil || copied.EntityID != li.SubscriptionID || copied.OverriddenPriceID == nil {
			continue
		}

		source := ended[*copied.OverriddenPriceID]
		if li.EndDate != nil && !li.EndDate.After(source.EndDate) {
			continue
		}
		if !shouldEnd(li, source) {
			continue
		}

		endDate := source.EndDate
		if li.StartDate != nil && li.StartDate.After(endDate) {
			endDate = *li.StartDate
		}
		idsByEnd[endDate] = append(idsByEnd[endDate], li.ID)
	}

	userID := types.GetUserID(ctx)
	count := 0
	for endDate, ids := range idsByEnd {
		// Rechecked in the update: a removal that ended the line earlier since the read keeps its date.
		updated, err := writer.SubscriptionLineItem.Update().
			Where(append([]predicate.SubscriptionLineItem{
				subscriptionlineitem.TenantID(tenantID),
				subscriptionlineitem.EnvironmentID(environmentID),
				subscriptionlineitem.IDIn(ids...),
				subscriptionlineitem.Or(subscriptionlineitem.EndDateIsNil(), subscriptionlineitem.EndDateGT(endDate)),
			}, lineFilter...)...).
			SetEndDate(endDate).
			SetUpdatedBy(userID).
			SaveReturning(ctx)
		if err != nil {
			return count, ierr.WithError(err).WithHint("Failed to end marked-up line items").Mark(ierr.ErrDatabase)
		}
		count += len(updated)
	}
	return count, nil
}
