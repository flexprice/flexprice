package subscription

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"slices"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/domain/price"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

// ProjectedLineItemIDPrefix marks charges resolved from plan prices. A stored row carries it only
// once a plan change has closed the charge.
const ProjectedLineItemIDPrefix = "slp1_"

// ProjectedLineItemOwnerID extracts the subscription ID for a scoped lookup. Callers must
// match the entire ID against a resolved line before returning it.
func ProjectedLineItemOwnerID(id string) string {
	token, ok := strings.CutPrefix(id, ProjectedLineItemIDPrefix)
	if !ok || len(token) != 43 {
		return ""
	}

	idBytes, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil || len(idBytes) != 32 {
		return ""
	}

	return types.UUID_PREFIX_SUBSCRIPTION + "_" + ulid.ULID(idBytes[:16]).String()
}

// ProjectedLineItemID identifies a specific rate version, even after it leaves the current schedule.
// A return to an earlier plan bills the same rates again, so the time of a plan change is part of the ID.
func (s *Subscription) ProjectedLineItemID(priceID string) (string, error) {
	var idBytes [32]byte
	for i, part := range []struct{ id, prefix string }{{s.ID, types.UUID_PREFIX_SUBSCRIPTION}, {priceID, types.UUID_PREFIX_PRICE}} {
		id, err := ulid.ParseStrict(strings.TrimPrefix(part.id, part.prefix+"_"))
		if err != nil || part.id != part.prefix+"_"+id.String() {
			return "", ierr.NewError("invalid identifier for plan pricing").WithHint("Latest pricing requires standard subscription and price IDs.").Mark(ierr.ErrValidation)
		}
		copy(idBytes[16*i:], id[:])
	}

	if s.PlanStartedAt != nil {
		digest := sha256.Sum256(binary.BigEndian.AppendUint64(idBytes[16:], uint64(s.PlanStartedAt.UnixMicro())))
		copy(idBytes[16:], digest[:])
	}

	return ProjectedLineItemIDPrefix + base64.RawURLEncoding.EncodeToString(idBytes[:]), nil
}

// currentPlanStart is when the current plan's prices begin to apply.
func (s *Subscription) currentPlanStart() time.Time {
	if s.PlanStartedAt == nil {
		return s.StartDate
	}

	return *s.PlanStartedAt
}

// BillingPeriodAnchor aligns Latest prices and usage reports with renewals.
// For multi-day and multi-week cycles, the calendar anchor gives the clock
// and weekday. The first renewal sets the phase of the repeating cycle.
func (s *Subscription) BillingPeriodAnchor() (time.Time, error) {
	if s.PricingMode != types.SubscriptionPricingLatest ||
		s.BillingPeriod != types.BILLING_PERIOD_DAILY && s.BillingPeriod != types.BILLING_PERIOD_WEEKLY {
		return s.BillingAnchor, nil
	}
	if s.BillingPeriodCount <= 1 || s.BillingAnchor.Equal(s.StartDate) {
		// A plan change can put the anchor between two seconds. Renewals drop the fraction.
		return s.BillingAnchor.Truncate(time.Second), nil
	}

	// A plan change can restart the cycle, which leaves the signup date off its phase.
	cycleStart := s.StartDate
	if s.PlanStartedAt != nil {
		cycleStart = s.CurrentPeriodStart
	}

	params := types.NextBillingDateParams{
		CurrentPeriodStart: cycleStart,
		BillingAnchor:      s.BillingAnchor,
		Unit:               s.BillingPeriodCount,
		Period:             s.BillingPeriod,
		Timezone:           s.Timezone,
	}
	firstRenewal, err := types.NextBillingDate(&params)
	if err != nil {
		return time.Time{}, err
	}

	// A missing local time can shift the first renewal. Use the next regular
	// boundary as the grid origin so the shift does not repeat every cycle.
	loc := types.LoadTimezone(s.Timezone)
	if firstRenewal.In(loc).Format(time.TimeOnly) != s.BillingAnchor.In(loc).Format(time.TimeOnly) {
		params.CurrentPeriodStart = firstRenewal
		return types.NextBillingDate(&params)
	}

	return firstRenewal, nil
}

// LineItemsFromPlanPrices projects the eligible catalogue versions onto this subscription's
// billing calendar. A pending replacement cannot shorten a prepaid period.
func (s *Subscription) LineItemsFromPlanPrices(prices []*price.Price, planName string, meterNames map[string]string) ([]*SubscriptionLineItem, error) {
	anchor, err := s.BillingPeriodAnchor()
	if err != nil {
		return nil, err
	}

	grid, err := types.NewBillingPeriodGrid(anchor, s.BillingPeriod, max(s.BillingPeriodCount, 1), s.Timezone)
	if err != nil {
		return nil, err
	}

	planStart := s.currentPlanStart()
	periodStartOnOrAfter := func(t time.Time) time.Time {
		if !t.After(planStart) {
			return planStart
		}

		period := types.FullBillingPeriod(t, grid)
		if period.Start.Equal(t) {
			return t
		}

		return period.End
	}

	lines := make([]*SubscriptionLineItem, 0, len(prices))
	for _, p := range prices {
		if !s.MatchesPlanPrice(p) {
			continue
		}

		item, err := s.lineItemFromPlanPrice(p, planName, meterNames[p.MeterID], periodStartOnOrAfter)
		if err != nil {
			return nil, err
		}
		if item != nil {
			lines = append(lines, item)
		}
	}

	slices.SortFunc(lines, func(a, b *SubscriptionLineItem) int {
		if c := a.StartDate.Compare(b.StartDate); c != 0 {
			return c
		}

		return strings.Compare(a.ID, b.ID)
	})

	lastIndexByRootPriceID := make(map[string]int)
	for i, item := range lines {
		rootPriceID := item.Price.GetRootPriceID()
		if index, ok := lastIndexByRootPriceID[rootPriceID]; ok {
			previousItem := lines[index]
			if previousItem.EndDate.IsZero() || previousItem.EndDate.After(item.StartDate) {
				return nil, ierr.NewError("overlapping plan price versions").WithHint("End the previous rate before its successor begins.").Mark(ierr.ErrValidation)
			}

			lines[index] = NewSubscriptionLineItemBuilder(previousItem).WithSuccessorLineItemID(&item.ID).Build()
			lines[i] = NewSubscriptionLineItemBuilder(item).WithPredecessorLineItemID(&previousItem.ID).Build()
		}

		lastIndexByRootPriceID[rootPriceID] = i
	}

	return lines, nil
}

// PlanChargesUntil returns the current plan's charges from a full history, ended at t if they were
// still open. They keep their IDs, which invoices already refer to. A successor due at t or later
// never takes effect, so the link to it goes.
func (s *Subscription) PlanChargesUntil(history []*SubscriptionLineItem, t time.Time) []*SubscriptionLineItem {
	var charges []*SubscriptionLineItem
	for _, item := range history {
		if item.StartDate.Before(s.currentPlanStart()) || !item.StartDate.Before(t) {
			continue
		}
		if item.EndDate.IsZero() || !item.EndDate.Before(t) {
			item = NewSubscriptionLineItemBuilder(item).WithEndDate(t).WithSuccessorLineItemID(nil).Build()
		}
		charges = append(charges, item)
	}

	return charges
}

// MatchesPlanPrice checks whether a published plan price applies to this subscription.
func (s *Subscription) MatchesPlanPrice(p *price.Price) bool {
	return p.EntityType == types.PRICE_ENTITY_TYPE_PLAN && p.EntityID == s.PlanID && p.Status == types.StatusPublished &&
		p.TenantID == s.TenantID && p.EnvironmentID == s.EnvironmentID && types.IsMatchingCurrency(p.Currency, s.Currency) &&
		(p.BillingPeriod == types.BILLING_PERIOD_ONETIME || p.BillingPeriod == s.BillingPeriod && max(p.BillingPeriodCount, 1) == max(s.BillingPeriodCount, 1))
}

// Signup dates are whole seconds. A publication earlier in the signup second
// belongs to the first period, but a later publication must not reopen it.
func (s *Subscription) alignPriceDateToSignup(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}

	if !t.After(s.CreatedAt) && t.Truncate(time.Second).Equal(s.StartDate) {
		return s.StartDate
	}

	return *t
}

// ValidateLatestPlanPrice guards both enrollment and new catalogue versions.
// Rating, including tier, package and bucket boundaries, stays on each concrete price.
func ValidateLatestPlanPrice(p *price.Price) error {
	if p.TrialPeriodDays > 0 {
		return types.SubscriptionPricingLatest.RequireManual(types.ManualTrials)
	}
	if p.Type != types.PRICE_TYPE_USAGE {
		return nil
	}

	// The price API forbids a usage minimum in either mode. Reject legacy data too.
	if p.MinQuantity != nil {
		return ierr.NewError("min_quantity cannot be set for usage pricing").
			WithHint("Remove the minimum quantity from this usage price.").
			Mark(ierr.ErrValidation)
	}

	if p.BillingPeriod == types.BILLING_PERIOD_ONETIME {
		return ierr.NewError("one-time usage charges are unsupported").
			WithHint("Choose a recurring billing period for metered usage.").
			Mark(ierr.ErrValidation)
	}

	switch p.InvoiceCadence {
	case types.InvoiceCadenceArrear:
		return nil
	case types.InvoiceCadenceAdvance:
		return ierr.NewError("usage charges cannot be billed in advance").
			WithHint("Bill usage in arrears after the metering period closes.").
			Mark(ierr.ErrValidation)
	default:
		return ierr.NewError("invalid usage invoice cadence").WithHint("Set an invoice cadence for this usage price.").Mark(ierr.ErrValidation)
	}
}

func (s *Subscription) lineItemFromPlanPrice(p *price.Price, planName, meterName string, periodStartOnOrAfter func(time.Time) time.Time) (*SubscriptionLineItem, error) {
	oneTime := p.BillingPeriod == types.BILLING_PERIOD_ONETIME
	planStart := s.currentPlanStart()
	start := s.alignPriceDateToSignup(p.StartDate)
	end := s.alignPriceDateToSignup(p.EndDate)
	if !end.IsZero() && !end.After(planStart) || oneTime && start.After(planStart) {
		return nil, nil
	}

	if err := ValidateLatestPlanPrice(p); err != nil {
		return nil, err
	}

	if start.Before(planStart) {
		start = planStart
	}

	if oneTime {
		// Match stored setup fees so an already billed fee leaves the active charge list.
		end = start.Add(time.Second)
	} else if p.Type == types.PRICE_TYPE_FIXED && (p.InvoiceCadence == types.InvoiceCadenceAdvance || s.ProrationBehavior == types.ProrationBehaviorNone) {
		start = periodStartOnOrAfter(start)
		if !end.IsZero() {
			end = periodStartOnOrAfter(end)
		}
	}

	if s.EndDate != nil {
		if !start.Before(*s.EndDate) {
			return nil, nil
		}
		if end.IsZero() || end.After(*s.EndDate) {
			end = *s.EndDate
		}
	}

	if !end.IsZero() && !start.Before(end) {
		return nil, nil
	}

	id, err := s.ProjectedLineItemID(p.ID)
	if err != nil {
		return nil, err
	}

	item := &SubscriptionLineItem{
		ID:                 id,
		SubscriptionID:     s.ID,
		CustomerID:         s.CustomerID,
		EntityID:           s.PlanID,
		EntityType:         types.SubscriptionLineItemEntityTypePlan,
		PriceID:            p.ID,
		Price:              p,
		PriceType:          p.Type,
		Currency:           s.Currency,
		DisplayName:        p.GetDisplayName(planName, meterName),
		PlanDisplayName:    planName,
		MeterID:            p.MeterID,
		MeterDisplayName:   meterName,
		PriceUnitID:        p.PriceUnitID,
		PriceUnit:          p.PriceUnit,
		BillingPeriod:      p.BillingPeriod,
		BillingPeriodCount: max(1, p.BillingPeriodCount),
		InvoiceCadence:     p.InvoiceCadence,
		StartDate:          start,
		EndDate:            end,
		EnvironmentID:      s.EnvironmentID,
		BaseModel:          s.BaseModel,
	}

	if p.DisplayName != "" {
		item.DisplayName = p.DisplayName
	}

	if oneTime {
		item.InvoiceCadence = types.InvoiceCadenceAdvance
	}

	if p.Type == types.PRICE_TYPE_FIXED {
		item.Quantity = price.ApplyQuantityDefault(decimal.Zero, p)
	}

	return item, nil
}

// LineItemsSincePeriodStart drops charges that ended by the current period start, in place.
// Scheduled rates remain visible. A setup fee can expire while its price is still on sale.
func (s *Subscription) LineItemsSincePeriodStart(lines []*SubscriptionLineItem) []*SubscriptionLineItem {
	return slices.DeleteFunc(lines, func(line *SubscriptionLineItem) bool {
		return !line.EndDate.IsZero() && !line.EndDate.After(s.CurrentPeriodStart)
	})
}

// MatchesProjectionFilter applies charge filters after subscription selection.
// Projected line items have a price type and cannot carry commitments.
func (li *SubscriptionLineItem) MatchesProjectionFilter(f *types.SubscriptionLineItemFilter) bool {
	return (f.IDAfter == "" || li.ID > f.IDAfter) &&
		(len(f.SubscriptionLineItemIDs) == 0 || slices.Contains(f.SubscriptionLineItemIDs, li.ID)) &&
		(len(f.EntityIDs) == 0 || slices.Contains(f.EntityIDs, li.EntityID)) &&
		(len(f.PriceIDs) == 0 || slices.Contains(f.PriceIDs, li.PriceID)) &&
		(len(f.PriceTypes) == 0 || slices.Contains(f.PriceTypes, li.PriceType)) &&
		(len(f.MeterIDs) == 0 || slices.Contains(f.MeterIDs, li.MeterID)) &&
		(len(f.BillingPeriods) == 0 || slices.Contains(f.BillingPeriods, string(li.BillingPeriod))) &&
		(!f.ActiveFilter || f.CurrentPeriodStart == nil || li.EndDate.IsZero() || li.EndDate.After(*f.CurrentPeriodStart))
}

// sortLineItems orders a combined page before cutting the requested offset.
func sortLineItems(lines []*SubscriptionLineItem, f *types.SubscriptionLineItemFilter) {
	slices.SortFunc(lines, func(a, b *SubscriptionLineItem) int {
		var cmp int
		switch f.GetSort() {
		case "id":
			cmp = strings.Compare(a.ID, b.ID)
		case "start_date":
			cmp = a.StartDate.Compare(b.StartDate)
		case "end_date":
			cmp = a.EndDate.Compare(b.EndDate)
		case "updated_at":
			cmp = a.UpdatedAt.Compare(b.UpdatedAt)
		case "display_name":
			cmp = strings.Compare(a.DisplayName, b.DisplayName)
		case "quantity":
			cmp = a.Quantity.Cmp(b.Quantity)
		default:
			cmp = a.CreatedAt.Compare(b.CreatedAt)
		}
		if cmp == 0 {
			cmp = strings.Compare(a.ID, b.ID)
		}
		if f.GetOrder() == "desc" {
			return -cmp
		}

		return cmp
	})
}

// PaginateLineItems sorts an already filtered schedule and returns the requested window.
func PaginateLineItems(items []*SubscriptionLineItem, filter *types.SubscriptionLineItemFilter) []*SubscriptionLineItem {
	sortLineItems(items, filter)
	start := min(len(items), max(filter.GetOffset(), 0))
	end := len(items)
	if !filter.IsUnlimited() {
		end = start + min(max(filter.GetLimit(), 0), end-start)
	}

	return items[start:end]
}
