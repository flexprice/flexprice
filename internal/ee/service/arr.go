package service

import (
	"context"
	"encoding/json"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/arrfact"
	"github.com/flexprice/flexprice/internal/domain/commitment"
	"github.com/flexprice/flexprice/internal/domain/coupon_association"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/settings"

	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	pubsubRouter "github.com/flexprice/flexprice/internal/pubsub/router"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// arrFactDecimalScale matches numeric(38,9) in arr_facts so SameRate diffing is idempotent on repeating decimals.
const arrFactDecimalScale = 9

// ARRService computes and persists constant-rate ARR fact segments for subscriptions.
type ARRService interface {
	ComputeSubscription(ctx context.Context, subscriptionID string) error
	CalcVersion(ctx context.Context) (int, error)
	StartBackfill(ctx context.Context, force bool) (workflowID string, started bool, err error)
	StartReplay(ctx context.Context, windowEnd time.Time) (workflowID string, started bool, err error)
	// StartProductCompute recomputes every subscription on the product, once per runID; it does nothing when ARR is off.
	StartProductCompute(ctx context.Context, productID, runID string) error
	ListEnabledEnvironments(ctx context.Context) ([]types.TenantEnvironment, error)
	ResolveEventTarget(ctx context.Context, eventName types.WebhookEventName, payload json.RawMessage) (subscriptionID string, bulkScope types.ARRComputeScope, bulkScopeID string, err error)
	RegisterHandler(router *pubsubRouter.Router, cfg *config.Configuration)
	GetARRWaterfall(ctx context.Context, req *dto.ArrWaterfallRequest) (*dto.ArrWaterfallResponse, error)
}

type arrService struct {
	ServiceParams
	priceService    PriceService
	settingsService SettingsService
}

// NewARRService constructs an ARRService wired with ServiceParams.
func NewARRService(params ServiceParams) ARRService {
	return &arrService{
		ServiceParams:   params,
		priceService:    NewPriceService(params),
		settingsService: NewSettingsService(params),
	}
}

// CalcVersion returns the effective ARR calculation version for the ctx tenant and environment:
// per-environment arr_config.calc_version if set (> 0), otherwise global arr.calc_version.
func (s *arrService) CalcVersion(ctx context.Context) (int, error) {
	version, err := s.arrConfigCalcVersion(ctx)
	if err != nil {
		return 0, err
	}
	if version > 0 {
		return version, nil
	}
	if s.Config != nil && s.Config.ARR.CalcVersion > 0 {
		return s.Config.ARR.CalcVersion, nil
	}
	return 1, nil
}

// arrConfigCalcVersion reads the arr_config.calc_version override for the ctx tenant
// and environment; 0 means unset or invalid.
func (s *arrService) arrConfigCalcVersion(ctx context.Context) (int, error) {
	if s.SettingsRepo == nil {
		return 0, nil
	}
	setting, err := s.SettingsRepo.GetByKey(ctx, types.SettingKeyARRConfig)
	if err != nil {
		if ierr.IsNotFound(err) {
			return 0, nil
		}
		return 0, err
	}
	if setting == nil {
		return 0, nil
	}
	cfg, err := utils.ToStruct[settings.ARRConfig](setting.Value)
	if err != nil {
		return 0, err
	}
	if cfg.CalcVersion == nil || *cfg.CalcVersion <= 0 {
		return 0, nil
	}
	return *cfg.CalcVersion, nil
}

type arrSegmentKey struct {
	productID    string
	segmentStart string
}

type arrProductTotals struct {
	gross    decimal.Decimal
	discount decimal.Decimal
}

func (s *arrService) ComputeSubscription(ctx context.Context, subscriptionID string) error {
	if subscriptionID == "" {
		return ierr.NewError("subscription_id is required").
			WithHint("Subscription ID is required").
			Mark(ierr.ErrValidation)
	}

	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := s.DB.LockWithWait(txCtx, postgres.LockRequest{Key: "arr:" + subscriptionID}); err != nil {
			return err
		}

		existing, err := s.ARRFactRepo.ListBySubscription(txCtx, subscriptionID)
		if err != nil {
			return err
		}

		sub, err := s.SubRepo.Get(txCtx, subscriptionID)
		if err != nil {
			if ierr.IsNotFound(err) {
				return s.applyARRDiff(txCtx, existing, nil)
			}
			return err
		}

		activated, err := s.wasEverActive(txCtx, sub)
		if err != nil {
			return err
		}
		if !activated {
			return s.applyARRDiff(txCtx, existing, nil)
		}

		loc := types.LoadTimezone(sub.Timezone)
		subWin, ok := subscriptionWindow(sub, loc)
		if !ok {
			return s.applyARRDiff(txCtx, existing, nil)
		}

		commitments, err := s.CommitmentRepo.List(txCtx, &commitment.Filter{
			QueryFilter:     types.NewNoLimitQueryFilter(),
			SubscriptionIDs: []string{subscriptionID},
		})
		if err != nil {
			return err
		}

		lineItems, err := s.listARRLineItems(txCtx, sub, commitments)
		if err != nil {
			return err
		}

		pauses, err := s.SubRepo.ListPauses(txCtx, subscriptionID)
		if err != nil {
			return err
		}

		coupons, err := s.CouponAssociationRepo.List(txCtx, &types.CouponAssociationFilter{
			QueryFilter:     types.NewNoLimitQueryFilter(),
			SubscriptionIDs: []string{subscriptionID},
		})
		if err != nil {
			return err
		}
		if err := endRepeatedCoupons(sub, lineItems, coupons); err != nil {
			return err
		}

		pricesByID, metersByID, err := s.loadPricingContext(txCtx, lineItems, commitments)
		if err != nil {
			return err
		}

		desired := computeSubscriptionARRFacts(
			txCtx,
			s.priceService,
			sub,
			subWin,
			loc,
			lineItems,
			pauses,
			commitments,
			coupons,
			pricesByID,
			metersByID,
		)

		return s.applyARRDiff(txCtx, existing, desired)
	})
}

func (s *arrService) listARRLineItems(
	ctx context.Context,
	sub *subscription.Subscription,
	commitments []*commitment.Commitment,
) ([]*subscription.SubscriptionLineItem, error) {
	lineFilter := types.NewNoLimitSubscriptionLineItemFilter()
	lineFilter.SubscriptionIDs = []string{sub.ID}
	lineFilter.QueryFilter.Status = lo.ToPtr(types.StatusPublished)
	// Usage-only lines carry no ARR but give ARR from commitments, addons and subscription lines
	// the plan active that day, and window commitments need their bucket size.
	_, hasLegacySub := legacySubCommitmentGrossARR(sub)
	if hasLegacySub || lo.ContainsBy(commitments, func(c *commitment.Commitment) bool { return c != nil && c.Binding }) {
		return s.SubscriptionLineItemRepo.List(ctx, lineFilter)
	}

	lineFilter.PriceTypes = []types.PriceType{types.PRICE_TYPE_FIXED}
	lineFilter.IncludeCommitted = true
	lineItems, err := s.SubscriptionLineItemRepo.List(ctx, lineFilter)
	if err != nil {
		return nil, err
	}
	if !lo.ContainsBy(lineItems, func(li *subscription.SubscriptionLineItem) bool {
		return li.EntityType != types.SubscriptionLineItemEntityTypePlan
	}) {
		return lineItems, nil
	}
	lineFilter.PriceTypes = nil
	lineFilter.IncludeCommitted = false
	return s.SubscriptionLineItemRepo.List(ctx, lineFilter)
}

func (s *arrService) loadPricingContext(
	ctx context.Context,
	lineItems []*subscription.SubscriptionLineItem,
	commitments []*commitment.Commitment,
) (map[string]*price.Price, map[string]*meter.Meter, error) {
	priceIDSet := make(map[string]struct{}, len(lineItems))
	meterIDSet := make(map[string]struct{})

	for _, li := range lineItems {
		if li.PriceID != "" {
			priceIDSet[li.PriceID] = struct{}{}
		}
		if li.MeterID != "" {
			meterIDSet[li.MeterID] = struct{}{}
		}
		for _, b := range li.CommitmentTimeBuckets {
			if b.PriceID != "" {
				priceIDSet[b.PriceID] = struct{}{}
			}
		}
	}
	for _, c := range commitments {
		if c == nil || !c.Binding {
			continue
		}
		if c.CommittedPriceID != nil && *c.CommittedPriceID != "" {
			priceIDSet[*c.CommittedPriceID] = struct{}{}
		}
		if c.ScopeEntityType == types.CommitmentScopePrice && c.ScopeEntityID != "" {
			priceIDSet[c.ScopeEntityID] = struct{}{}
		}
	}

	pricesByID := make(map[string]*price.Price, len(priceIDSet))
	if len(priceIDSet) > 0 {
		// ListByIDs includes archived and expired prices so historical ARR segments stay intact.
		prices, err := s.PriceRepo.ListByIDs(ctx, lo.Keys(priceIDSet))
		if err != nil {
			return nil, nil, err
		}
		for _, p := range prices {
			pricesByID[p.ID] = p
		}
	}

	metersByID := make(map[string]*meter.Meter, len(meterIDSet))
	if len(meterIDSet) > 0 {
		f := types.NewNoLimitMeterFilter()
		f.MeterIDs = lo.Keys(meterIDSet)
		meters, err := s.MeterRepo.List(ctx, f)
		if err != nil {
			return nil, nil, err
		}
		for _, m := range meters {
			metersByID[m.ID] = m
		}
	}

	return pricesByID, metersByID, nil
}

func computeSubscriptionARRFacts(
	ctx context.Context,
	priceSvc PriceService,
	sub *subscription.Subscription,
	subWin arrDaySpan,
	loc *time.Location,
	lineItems []*subscription.SubscriptionLineItem,
	pauses []*subscription.SubscriptionPause,
	commitments []*commitment.Commitment,
	coupons []*coupon_association.CouponAssociation,
	pricesByID map[string]*price.Price,
	metersByID map[string]*meter.Meter,
) []*arrfact.ARRFact {
	activeSpans := subtractSpans(subWin, pauseSpans(pauses, loc))
	if len(activeSpans) == 0 {
		return nil
	}

	cutDays := collectARRCutDays(sub, lineItems, commitments, coupons, loc)
	atomicSpans := cutSpans(activeSpans, cutDays)

	var defaultPlanID *string
	if sub.PlanID != "" {
		defaultPlanID = lo.ToPtr(sub.PlanID)
	}
	tenantID := sub.TenantID
	if tenantID == "" {
		tenantID = types.GetTenantID(ctx)
	}
	envID := sub.EnvironmentID
	if envID == "" {
		envID = types.GetEnvironmentID(ctx)
	}

	legacySubGross, hasLegacySub := legacySubCommitmentGrossARR(sub)

	var facts []*arrfact.ARRFact
	for _, sp := range atomicSpans {
		segPlanID := segmentPlanID(lineItems, sp.start, loc, defaultPlanID)
		totalsByProduct := priceSpanByProduct(
			ctx, priceSvc, sub, sp, loc, lineItems, commitments, coupons, pricesByID, metersByID, legacySubGross, hasLegacySub,
		)
		for productID, totals := range totalsByProduct {
			if !totals.gross.IsPositive() {
				continue
			}
			facts = append(facts, arrfact.NewBuilder(nil).
				WithTenantID(tenantID).
				WithEnvironmentID(envID).
				WithCustomerID(sub.CustomerID).
				WithSubscriptionID(sub.ID).
				WithPlanID(segPlanID).
				WithProductID(productID).
				WithSegmentStart(sp.start).
				WithSegmentEnd(sp.end).
				WithCurrency(sub.Currency).
				WithGrossAmount(totals.gross.Round(arrFactDecimalScale)).
				WithDiscount(totals.discount.Round(arrFactDecimalScale)).
				Build())
		}
	}

	return mergeAdjacentARRFacts(facts)
}

func priceSpanByProduct(
	ctx context.Context,
	priceSvc PriceService,
	sub *subscription.Subscription,
	sp arrDaySpan,
	loc *time.Location,
	lineItems []*subscription.SubscriptionLineItem,
	commitments []*commitment.Commitment,
	coupons []*coupon_association.CouponAssociation,
	pricesByID map[string]*price.Price,
	metersByID map[string]*meter.Meter,
	legacySubGross decimal.Decimal,
	hasLegacySub bool,
) map[string]*arrProductTotals {
	totalsByProduct := make(map[string]*arrProductTotals)
	addTotal := func(productID string, gross, discount decimal.Decimal) {
		t, ok := totalsByProduct[productID]
		if !ok {
			t = &arrProductTotals{}
			totalsByProduct[productID] = t
		}
		t.gross = t.gross.Add(gross)
		t.discount = t.discount.Add(discount)
	}

	fixedLines := make([]*arrFixedLine, 0, len(lineItems))
	for _, li := range lineItems {
		var liEnd *time.Time
		if !li.EndDate.IsZero() {
			liEnd = &li.EndDate
		}
		if !lineActiveOnDay(li.StartDate, liEnd, sp.start, loc) {
			continue
		}
		p := pricesByID[li.PriceID]
		if gross, ok := fixedLineGrossARR(ctx, priceSvc, li, p); ok {
			fixedLines = append(fixedLines, newARRFixedLine(li, p, gross))
			continue
		}
		if gross, ok := legacyLineItemCommitmentGrossARR(ctx, priceSvc, li, p, metersByID[li.MeterID], pricesByID); ok {
			addTotal(p.ProductID, gross, decimal.Zero)
		}
	}

	applyRecurringCoupons(fixedLines, coupons, sub, sp.start, loc)
	for _, fl := range fixedLines {
		addTotal(fl.productID, fl.gross, fl.discount)
	}

	for _, c := range commitments {
		if !lineActiveOnDay(c.StartDate, c.EffectiveEnd(), sp.start, loc) {
			continue
		}
		if gross, ok := commitmentGrossARR(ctx, priceSvc, sub, c, lineItems, pricesByID, metersByID); ok {
			addTotal(lo.FromPtr(c.ProductID), gross, decimal.Zero)
		}
	}

	if hasLegacySub {
		addTotal("", legacySubGross, decimal.Zero)
	}
	return totalsByProduct
}

// wasEverActive tells a failed renewal or a real cancellation from a subscription whose first payment never went
// through. Subscriptions activated before activated_at existed have no date, so their invoices decide.
func (s *arrService) wasEverActive(ctx context.Context, sub *subscription.Subscription) (bool, error) {
	cancelled := sub.SubscriptionStatus == types.SubscriptionStatusCancelled
	if sub.ActivatedAt != nil || (!cancelled && sub.SubscriptionStatus != types.SubscriptionStatusIncomplete) {
		return true, nil
	}
	if cancelled && !types.PaymentBehavior(sub.PaymentBehavior).IsIncompleteType() {
		return true, nil
	}

	cancelledAt := lo.FromPtr(sub.CancelledAt)
	if sub.CancelAt != nil && sub.CancelAt.After(cancelledAt) {
		cancelledAt = *sub.CancelAt
	}

	hasOpeningInvoice := false
	subscriptionIDs := []string{sub.ID}
	if sub.SubscriptionType == types.SubscriptionTypeInherited || sub.SubscriptionType == types.SubscriptionTypeGroupedInvoicing {
		// A child is billed on its parent's invoice.
		subscriptionIDs = append(subscriptionIDs, lo.FromPtr(sub.ParentSubscriptionID))
	}
	for _, subscriptionID := range lo.Compact(subscriptionIDs) {
		filter := types.NewNoLimitInvoiceFilter()
		filter.SubscriptionID = subscriptionID
		filter.SkipLineItems = true
		// Skipped invoices are left out unless asked for.
		filter.InvoiceStatus = []types.InvoiceStatus{
			types.InvoiceStatusDraft, types.InvoiceStatusFinalized, types.InvoiceStatusVoided, types.InvoiceStatusSkipped,
		}
		invoices, err := s.InvoiceRepo.List(ctx, filter)
		if err != nil {
			return false, err
		}
		for _, inv := range invoices {
			reason := types.InvoiceBillingReason(inv.BillingReason)
			opening := reason == types.InvoiceBillingReasonSubscriptionCreate || reason == types.InvoiceBillingReasonSubscriptionTrialEnd
			// Paying a draft, or after the cancellation, activates nothing.
			paid := inv.InvoiceStatus != types.InvoiceStatusDraft && inv.PaymentStatus.IsSettled() && (!cancelled || inv.PaidAt == nil || !inv.PaidAt.After(cancelledAt)) &&
				(opening || reason == types.InvoiceBillingReasonSubscriptionUpdate || reason == types.InvoiceBillingReasonSubscriptionCycle)
			nothingDue := opening && inv.InvoiceStatus == types.InvoiceStatusSkipped
			if paid || nothingDue {
				return true, nil
			}
			hasOpeningInvoice = hasOpeningInvoice || opening
		}
	}
	// Older zero-amount openings left no invoice at all.
	return cancelled && sub.TrialEnd == nil && !hasOpeningInvoice, nil
}

// segmentPlanID derives the plan ID active on day from published plan line items so in-place
// plan swaps preserve the previous plan ID on historical segments.
func segmentPlanID(lineItems []*subscription.SubscriptionLineItem, day time.Time, loc *time.Location, fallback *string) *string {
	for _, li := range lineItems {
		if li == nil || li.EntityType != types.SubscriptionLineItemEntityTypePlan || li.EntityID == "" {
			continue
		}
		var liEnd *time.Time
		if !li.EndDate.IsZero() {
			liEnd = &li.EndDate
		}
		if lineActiveOnDay(li.StartDate, liEnd, day, loc) {
			return lo.ToPtr(li.EntityID)
		}
	}
	return fallback
}

func newARRFixedLine(li *subscription.SubscriptionLineItem, p *price.Price, gross decimal.Decimal) *arrFixedLine {
	period, count := lineItemBillingCadence(li, p)
	return &arrFixedLine{
		lineID:        li.ID,
		productID:     p.ProductID,
		billingPeriod: period,
		billingCount:  count,
		gross:         gross,
	}
}

func collectARRCutDays(
	sub *subscription.Subscription,
	lineItems []*subscription.SubscriptionLineItem,
	commitments []*commitment.Commitment,
	coupons []*coupon_association.CouponAssociation,
	loc *time.Location,
) []time.Time {
	var cuts []time.Time
	addDay := func(t time.Time) {
		if !t.IsZero() {
			cuts = append(cuts, utils.LocalDay(t, loc))
		}
	}
	addOptionalDay := func(t *time.Time) {
		if t != nil && !t.IsZero() {
			cuts = append(cuts, utils.LocalDay(*t, loc))
		}
	}

	for _, li := range lineItems {
		addDay(li.StartDate)
		addDay(li.EndDate)
	}
	for _, c := range commitments {
		if c == nil || !c.Binding {
			continue
		}
		addDay(c.StartDate)
		addOptionalDay(c.EffectiveEnd())
	}
	for _, ca := range coupons {
		if ca == nil || ca.Coupon == nil {
			continue
		}
		if ca.Coupon.Cadence != types.CouponCadenceRepeated && ca.Coupon.Cadence != types.CouponCadenceForever {
			continue
		}
		addDay(ca.StartDate)
		if endDay := couponEndDay(ca, loc); endDay != nil {
			cuts = append(cuts, *endDay)
		}
	}
	return cuts
}

func lineActiveOnDay(start time.Time, end *time.Time, day time.Time, loc *time.Location) bool {
	if !start.IsZero() && utils.LocalDay(start, loc).After(day) {
		return false
	}
	if end != nil && !end.IsZero() && !utils.LocalDay(*end, loc).After(day) {
		return false
	}
	return true
}

func (s *arrService) applyARRDiff(ctx context.Context, existing, desired []*arrfact.ARRFact) error {
	existingByKey := make(map[arrSegmentKey]*arrfact.ARRFact, len(existing))
	for _, f := range existing {
		key := arrSegmentKey{
			productID:    f.ProductID(),
			segmentStart: f.SegmentStart().Format(time.DateOnly),
		}
		existingByKey[key] = f
	}

	var upserts []*arrfact.ARRFact
	for _, d := range desired {
		key := arrSegmentKey{
			productID:    d.ProductID(),
			segmentStart: d.SegmentStart().Format(time.DateOnly),
		}
		if ex, ok := existingByKey[key]; ok {
			delete(existingByKey, key)
			if ex.SameRate(d) {
				continue
			}
			upserts = append(upserts, arrfact.NewBuilder(d).WithID(ex.ID()).Build())
			continue
		}
		upserts = append(upserts, d)
	}

	deleteIDs := make([]string, 0, len(existingByKey))
	for _, ex := range existingByKey {
		deleteIDs = append(deleteIDs, ex.ID())
	}

	if len(upserts) == 0 && len(deleteIDs) == 0 {
		return nil
	}
	return s.ARRFactRepo.ApplyDiff(ctx, upserts, deleteIDs)
}
