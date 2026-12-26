package service

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/alertlogs"
	"github.com/flexprice/flexprice/internal/domain/entitlement"
	"github.com/flexprice/flexprice/internal/domain/entitlementgrant"
	eventsDomain "github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/meter"
	priceDomain "github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// -----------------------------------------------------------------------------
// Focused unit tests for adjustMeterUsageGrants. We construct a bare
// billingService with only the fields the helper touches (Logger); the
// grant slice + line item + matchingCharge is enough to drive every branch.
// -----------------------------------------------------------------------------

func makeGrant(quota, usage int64, measure types.EntitlementGrantMeasure) *entitlementgrant.EntitlementGrant {
	return &entitlementgrant.EntitlementGrant{
		ID:                  "eg_" + measure.String() + "_" + decimal.NewFromInt(quota).String(),
		EntitlementConfigID: "ec_x",
		CustomerID:          "cust_x",
		SubscriptionID:      "sub_x",
		ScopeEntityType:     types.EntitlementGrantScopeFeature,
		ScopeEntityID:       "feat_x",
		Measure:             measure,
		Quota:               decimal.NewFromInt(quota),
		Usage:               decimal.NewFromInt(usage),
		ValidFrom:           time.Now().Add(-time.Hour),
		ValidTo:             time.Now().Add(4 * time.Hour),
		GrantStatus:         types.EntitlementGrantStatusActive,
	}
}

// sequentialWindows tiles the grants into back-to-back one-hour windows. makeGrant
// hands every row the same span, which would read as overlapping slots — the shape
// the merged-window measurement exists for, not the sequential one these tests mean.
func sequentialWindows(grants ...*entitlementgrant.EntitlementGrant) []*entitlementgrant.EntitlementGrant {
	start := time.Now().Add(-time.Duration(len(grants)) * time.Hour)
	for i, g := range grants {
		g.ValidFrom = start.Add(time.Duration(i) * time.Hour)
		g.ValidTo = g.ValidFrom.Add(time.Hour)
	}
	return grants
}

// grantSpan is a single line window from the first grant's start to the last grant's end, so each grant
// bills its saved overage and, when the grants tile it, nothing falls outside them.
func grantSpan(grants []*entitlementgrant.EntitlementGrant) TimeInterval {
	var span TimeInterval
	for i, g := range grants {
		if i == 0 || g.ValidFrom.Before(span.Start) {
			span.Start = g.ValidFrom
		}
		if i == 0 || g.ValidTo.After(span.End) {
			span.End = g.ValidTo
		}
	}
	return span
}

func newTestPriceService() PriceService {
	return &priceService{ServiceParams: ServiceParams{Logger: newTestLogger()}}
}

func newTestLogger() *logger.Logger {
	cfg := &config.Configuration{
		Logging: config.LoggingConfig{Level: types.LogLevelInfo},
		Secrets: config.SecretsConfig{EncryptionKey: "test-key-billing-grants"},
	}
	l, _ := logger.NewLogger(cfg)
	return l
}

func newTestBillingService() *billingService {
	return &billingService{ServiceParams: ServiceParams{Logger: newTestLogger()}}
}

func linItem(withCommitment bool, withTrueUp bool) *subscription.SubscriptionLineItem {
	li := &subscription.SubscriptionLineItem{
		ID:      "sli_x",
		MeterID: "meter_x",
	}
	if withCommitment {
		amount := decimal.NewFromInt(500)
		li.CommitmentAmount = &amount
		li.CommitmentType = types.COMMITMENT_TYPE_AMOUNT
	}
	if withTrueUp {
		li.CommitmentTrueUpEnabled = true
	}
	return li
}

func charge(price *priceDomain.Price) *dto.SubscriptionUsageByMetersResponse {
	return &dto.SubscriptionUsageByMetersResponse{
		SubscriptionLineItemID: "sli_x",
		MeterID:                "meter_x",
		Quantity:               1000,
		Price:                  price,
	}
}

func flatPrice(unit float64) *priceDomain.Price {
	return &priceDomain.Price{
		ID:           "price_flat",
		Amount:       decimal.NewFromFloat(unit),
		Currency:     "usd",
		Type:         types.PRICE_TYPE_USAGE,
		BillingModel: types.BILLING_MODEL_FLAT_FEE,
		MeterID:      "meter_x",
	}
}

func tieredPrice() *priceDomain.Price {
	return &priceDomain.Price{
		ID:           "price_tier",
		Currency:     "usd",
		Type:         types.PRICE_TYPE_USAGE,
		BillingModel: types.BILLING_MODEL_TIERED,
		TierMode:     types.BILLING_TIER_VOLUME,
		MeterID:      "meter_x",
	}
}

func TestAdjustMeterUsageGrants_NoGrants(t *testing.T) {
	// Empty slice → applied=false, no matchingCharge mutation. The billing
	// loop must fall through to the legacy entitlement path in this case.
	bs := newTestBillingService()
	li := linItem(false, false)
	c := charge(flatPrice(0.01))
	_, applied, _ := bs.adjustMeterUsageGrants(context.Background(), li, c, nil, newTestPriceService(), nil, nil, nil, nil, TimeInterval{})
	if applied {
		t.Fatalf("empty grants should not be applied")
	}
	if c.Quantity != 1000 {
		t.Fatalf("matchingCharge.Quantity mutated on no-op")
	}
}

func makeSlotGrant(ecID string, quota, usage int64, measure types.EntitlementGrantMeasure) *entitlementgrant.EntitlementGrant {
	g := makeGrant(quota, usage, measure)
	g.ID = "eg_" + ecID + "_" + decimal.NewFromInt(quota).String()
	g.EntitlementConfigID = ecID
	return g
}

func TestAdjustMeterUsageGrants_QuantityLane_SumOfOverages(t *testing.T) {
	// All grants share one EC slot (sequential windows of the same bucket):
	// their windows partition distinct events, so overages SUM.
	bs := newTestBillingService()
	li := linItem(false, false)
	c := charge(flatPrice(0.5))
	grants := sequentialWindows(
		makeGrant(100, 40, types.EntitlementGrantMeasureQuantity),  // no overage
		makeGrant(100, 250, types.EntitlementGrantMeasureQuantity), // overage 150
		makeGrant(50, 60, types.EntitlementGrantMeasureQuantity),   // overage 10
	)

	res, applied, _ := bs.adjustMeterUsageGrants(context.Background(), li, c, grants, newTestPriceService(), nil, nil, nil, nil, grantSpan(grants))
	if !applied {
		t.Fatalf("expected applied=true for qty grants")
	}
	wantQty := decimal.NewFromInt(160) // 150 + 10
	if !res.Overage.Equal(wantQty) {
		t.Fatalf("Overage = %s; want %s", res.Overage, wantQty)
	}

	// matchingCharge.Quantity mutated to the billable qty; Amount recomputed
	// via priceService.CalculateCost(price, adjustedQty) = 0.5 * 160 = 80.
	if int(c.Quantity) != 160 {
		t.Fatalf("matchingCharge.Quantity = %v; want 160", c.Quantity)
	}
	if int(c.Amount) != 80 {
		t.Fatalf("matchingCharge.Amount = %v; want 80", c.Amount)
	}
}

func TestAdjustMeterUsageGrants_AmountLane_FlatPricingAccepted(t *testing.T) {
	// Amount grants short-circuit the pricer — overage is already priced,
	// so we plug the sum straight into Amount and zero out Quantity.
	bs := newTestBillingService()
	li := linItem(false, false)
	c := charge(flatPrice(0.01))
	grants := []*entitlementgrant.EntitlementGrant{
		makeGrant(100, 250, types.EntitlementGrantMeasureAmount), // overage 150
	}
	res, applied, _ := bs.adjustMeterUsageGrants(context.Background(), li, c, grants, newTestPriceService(), nil, nil, nil, nil, grantSpan(grants))
	if !applied {
		t.Fatalf("expected applied=true for flat-priced amount grants")
	}
	if !res.Overage.Equal(decimal.NewFromInt(150)) {
		t.Fatalf("Overage = %s; want 150", res.Overage)
	}
	if int(c.Amount) != 150 {
		t.Fatalf("matchingCharge.Amount = %v; want 150", c.Amount)
	}
	if c.Quantity != 0 {
		t.Fatalf("amount-lane must zero out matchingCharge.Quantity; got %v", c.Quantity)
	}
}

func TestAdjustMeterUsageGrants_AmountLane_TieredPriceGuardRejects(t *testing.T) {
	// Runtime guard: amount lane must NOT apply when the price is tiered.
	// The caller then falls back to the legacy entitlement adjustment.
	bs := newTestBillingService()
	li := linItem(false, false)
	c := charge(tieredPrice())
	grants := []*entitlementgrant.EntitlementGrant{
		makeGrant(100, 250, types.EntitlementGrantMeasureAmount),
	}
	_, applied, _ := bs.adjustMeterUsageGrants(context.Background(), li, c, grants, newTestPriceService(), nil, nil, nil, nil, grantSpan(grants))
	if applied {
		t.Fatalf("tiered price must reject amount-lane grants")
	}
	if c.Quantity != 1000 {
		t.Fatalf("matchingCharge should be untouched when guard trips")
	}
}

func TestAdjustMeterUsageGrants_AmountLane_LineItemCommitmentGuardRejects(t *testing.T) {
	// Same guard — line-item commitment breaks per-window pricing composability.
	bs := newTestBillingService()
	li := linItem(true, false)
	c := charge(flatPrice(0.01))
	grants := []*entitlementgrant.EntitlementGrant{
		makeGrant(100, 200, types.EntitlementGrantMeasureAmount),
	}
	_, applied, _ := bs.adjustMeterUsageGrants(context.Background(), li, c, grants, newTestPriceService(), nil, nil, nil, nil, grantSpan(grants))
	if applied {
		t.Fatalf("committed line item must reject amount-lane grants")
	}
}

func TestAdjustMeterUsageGrants_AmountLane_TrueUpGuardRejects(t *testing.T) {
	bs := newTestBillingService()
	li := linItem(false, true)
	c := charge(flatPrice(0.01))
	grants := []*entitlementgrant.EntitlementGrant{
		makeGrant(100, 200, types.EntitlementGrantMeasureAmount),
	}
	_, applied, _ := bs.adjustMeterUsageGrants(context.Background(), li, c, grants, newTestPriceService(), nil, nil, nil, nil, grantSpan(grants))
	if applied {
		t.Fatalf("true-up enabled must reject amount-lane grants")
	}
}

func TestAdjustMeterUsageGrants_QuantityLane_TieredPriceGuardRejects(t *testing.T) {
	// The quantity lane prices the overage standalone — on a tiered price that
	// would restart at tier 1 and misprice the marginal units. Guard rejects;
	// the caller falls back to the legacy path.
	bs := newTestBillingService()
	li := linItem(false, false)
	c := charge(tieredPrice())
	grants := []*entitlementgrant.EntitlementGrant{
		makeGrant(100, 250, types.EntitlementGrantMeasureQuantity),
	}
	_, applied, _ := bs.adjustMeterUsageGrants(context.Background(), li, c, grants, newTestPriceService(), nil, nil, nil, nil, grantSpan(grants))
	if applied {
		t.Fatalf("tiered price must reject quantity-lane grants too")
	}
	if c.Quantity != 1000 {
		t.Fatalf("matchingCharge should be untouched when guard trips")
	}
}

func TestAdjustMeterUsageGrants_NonAdditiveAggregationGuardRejects(t *testing.T) {
	// Snapshot sums and merged-window measurement assume usage is additive over
	// disjoint time windows; MAX/LATEST/AVG do not decompose that way.
	bs := newTestBillingService()
	li := linItem(false, false)
	c := charge(flatPrice(0.01))
	grants := []*entitlementgrant.EntitlementGrant{
		makeGrant(100, 250, types.EntitlementGrantMeasureQuantity),
	}
	m := &meter.Meter{ID: "meter_max", Aggregation: meter.Aggregation{Type: types.AggregationMax}}
	_, applied, _ := bs.adjustMeterUsageGrants(context.Background(), li, c, grants, newTestPriceService(), m, nil, nil, nil, grantSpan(grants))
	if applied {
		t.Fatalf("MAX aggregation must reject grant folding")
	}
	if c.Quantity != 1000 {
		t.Fatalf("matchingCharge should be untouched when guard trips")
	}
}

func TestAdjustMeterUsageGrants_BucketedMeterGuardRejects(t *testing.T) {
	// Bucketed meters price through their own bucketed cost path; window
	// measurement over raw usage would disagree with it.
	bs := newTestBillingService()
	li := linItem(false, false)
	c := charge(flatPrice(0.01))
	grants := []*entitlementgrant.EntitlementGrant{
		makeGrant(100, 250, types.EntitlementGrantMeasureQuantity),
	}
	m := &meter.Meter{ID: "meter_bucketed", Aggregation: meter.Aggregation{Type: types.AggregationSum, BucketSize: types.WindowSizeHour}}
	_, applied, _ := bs.adjustMeterUsageGrants(context.Background(), li, c, grants, newTestPriceService(), m, nil, nil, nil, grantSpan(grants))
	if applied {
		t.Fatalf("bucketed meter must reject grant folding")
	}
}

// ---------------------------------------------------------------------------
// Merged overage windows: grants pre-materialized (quota_crossed_at, as the
// evaluator writes it), fold measures usage inside the merged windows.
// ---------------------------------------------------------------------------

var unionT0 = time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)

// makeCrossedGrant builds a grant whose quota exhaustion the evaluator has
// already recorded.
func makeCrossedGrant(ecID string, quota, usage int64, from, to time.Time, crossedAt time.Time) *entitlementgrant.EntitlementGrant {
	g := makeGrant(quota, usage, types.EntitlementGrantMeasureQuantity)
	g.ID = "eg_" + ecID + "_" + from.Format("15:04:05")
	g.EntitlementConfigID = ecID
	g.ValidFrom = from
	g.ValidTo = to
	g.QuotaCrossedAt = &crossedAt
	return g
}

func newMergedWindowBillingService(t *testing.T, events []struct {
	at  time.Time
	qty int64
}) (*billingService, *meter.Meter) {
	t.Helper()
	store := testutil.NewInMemoryMeterUsageStore()
	rows := make([]*eventsDomain.MeterUsage, 0, len(events))
	for i, e := range events {
		rows = append(rows, &eventsDomain.MeterUsage{
			Event: eventsDomain.Event{
				ID:                 decimal.NewFromInt(int64(i)).String(),
				ExternalCustomerID: "cust_ext",
				EventName:          "api_call",
				Timestamp:          e.at,
			},
			MeterID:  "meter_x",
			QtyTotal: decimal.NewFromInt(e.qty),
		})
	}
	if err := store.BulkInsertMeterUsage(context.Background(), rows, 0); err != nil {
		t.Fatalf("seed failed: %v", err)
	}
	bs := &billingService{ServiceParams: ServiceParams{Logger: newTestLogger(), MeterUsageRepo: store}}
	m := &meter.Meter{ID: "meter_x", Aggregation: meter.Aggregation{Type: types.AggregationSum}}
	return bs, m
}

func TestAdjustMeterUsageGrants_MergedWindows_DisjointWindowsBothBill(t *testing.T) {
	// Two ECs exhausted at different times with non-overlapping overage
	// windows: usage after each exhaustion bills — 300 + 700 = 1000.
	dayCross := unionT0.Add(2 * time.Hour)
	weekCross := unionT0.Add(3 * 24 * time.Hour)
	bs, m := newMergedWindowBillingService(t, []struct {
		at  time.Time
		qty int64
	}{
		{unionT0.Add(1 * time.Hour), 3000},     // pre-exhaustion, never billed
		{unionT0.Add(4 * time.Hour), 300},      // after day EC exhausted
		{unionT0.Add(4 * 24 * time.Hour), 700}, // after week EC exhausted
	})

	grants := []*entitlementgrant.EntitlementGrant{
		makeCrossedGrant("ec_day", 2000, 3300, unionT0, unionT0.Add(24*time.Hour), dayCross),
		makeCrossedGrant("ec_week", 3500, 4000, unionT0, unionT0.Add(7*24*time.Hour), weekCross),
	}
	li := linItem(false, false)
	c := charge(flatPrice(1))

	res, applied, _ := bs.adjustMeterUsageGrants(context.Background(), li, c, grants, newTestPriceService(), m, nil, []string{"cust_ext"}, nil, grantSpan(grants))
	if !applied {
		t.Fatalf("expected applied=true")
	}
	if !res.Overage.Equal(decimal.NewFromInt(1000)) {
		t.Fatalf("Overage = %s; want 1000 (300 after day cross + 700 after week cross)", res.Overage)
	}
}

func TestAdjustMeterUsageGrants_MergedWindows_OverlapBillsOnce(t *testing.T) {
	// Both ECs in overage over an overlapping stretch: the windows merge, so
	// shared usage bills once — 50 (EC-a only region) + 100 (shared) = 150,
	// never 250.
	aCross := unionT0.Add(10 * time.Minute)
	bCross := unionT0.Add(30 * time.Minute)
	bs, m := newMergedWindowBillingService(t, []struct {
		at  time.Time
		qty int64
	}{
		{unionT0.Add(20 * time.Minute), 50},  // inside EC-a's window only
		{unionT0.Add(40 * time.Minute), 100}, // inside both windows
	})

	grants := []*entitlementgrant.EntitlementGrant{
		makeCrossedGrant("ec_a", 10, 160, unionT0, unionT0.Add(time.Hour), aCross),
		makeCrossedGrant("ec_b", 40, 150, unionT0, unionT0.Add(24*time.Hour), bCross),
	}
	li := linItem(false, false)
	c := charge(flatPrice(1))

	res, applied, _ := bs.adjustMeterUsageGrants(context.Background(), li, c, grants, newTestPriceService(), m, nil, []string{"cust_ext"}, nil, grantSpan(grants))
	if !applied {
		t.Fatalf("expected applied=true")
	}
	if !res.Overage.Equal(decimal.NewFromInt(150)) {
		t.Fatalf("Overage = %s; want 150 (shared usage bills once)", res.Overage)
	}
}

func TestAdjustMeterUsageGrants_MergedWindows_SignedUsage(t *testing.T) {
	for _, tt := range []struct {
		name       string
		correction int64
		want       int64
	}{
		{name: "positive net overage", correction: -20, want: 30},
		{name: "zero net overage", correction: -50, want: 0},
		{name: "negative net overage", correction: -80, want: 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cross := unionT0.Add(10 * time.Minute)
			bs, m := newMergedWindowBillingService(t, []struct {
				at  time.Time
				qty int64
			}{
				{unionT0.Add(20 * time.Minute), 50},
				{unionT0.Add(40 * time.Minute), tt.correction},
			})
			grants := []*entitlementgrant.EntitlementGrant{
				makeCrossedGrant("ec_a", 100, 150, unionT0, unionT0.Add(time.Hour), cross),
				makeCrossedGrant("ec_b", 120, 150, unionT0, unionT0.Add(time.Hour), cross),
			}
			c := charge(flatPrice(2))
			res, applied, err := bs.adjustMeterUsageGrants(context.Background(), linItem(false, false), c, grants, newTestPriceService(), m, nil, []string{"cust_ext"}, nil, grantSpan(grants))
			if err != nil || !applied {
				t.Fatalf("applied = %v, err = %v; want true, nil", applied, err)
			}
			if !res.Overage.Equal(decimal.NewFromInt(tt.want)) {
				t.Fatalf("Overage = %s; want %d", res.Overage, tt.want)
			}
			if c.Quantity != float64(tt.want) || c.Amount != float64(tt.want*2) {
				t.Fatalf("quantity = %v, amount = %v; want %d, %d", c.Quantity, c.Amount, tt.want, tt.want*2)
			}
		})
	}
}

func TestAdjustMeterUsageGrants_MeasurementFailurePropagates(t *testing.T) {
	// Money movement never bills a knowingly wrong number: when the merged
	// windows can't be measured (here: no usage repo), the error propagates
	// and the charge calculation fails instead of billing an approximation.
	bs := newTestBillingService() // nil MeterUsageRepo
	li := linItem(false, false)
	c := charge(flatPrice(1))
	cross := unionT0.Add(10 * time.Minute)
	grants := []*entitlementgrant.EntitlementGrant{
		makeCrossedGrant("ec_a", 10, 150, unionT0, unionT0.Add(time.Hour), cross),
		makeCrossedGrant("ec_b", 100, 150, unionT0, unionT0.Add(24*time.Hour), cross),
	}
	_, applied, err := bs.adjustMeterUsageGrants(context.Background(), li, c, grants, newTestPriceService(), nil, nil, nil, nil, grantSpan(grants))
	if err == nil {
		t.Fatalf("expected measurement error to propagate")
	}
	if applied {
		t.Fatalf("nothing must be applied on error")
	}
}

func TestAdjustMeterUsageGrants_MultiEC_NothingCrossed_QueryFree(t *testing.T) {
	// Multiple ECs, none exhausted (or exhaustion not yet recorded): zero
	// overage and zero queries — nil MeterUsageRepo proves ClickHouse is
	// never touched. A recording lag just delays billing to the next pass.
	bs := newTestBillingService()
	li := linItem(false, false)
	c := charge(flatPrice(1))
	grants := []*entitlementgrant.EntitlementGrant{
		makeSlotGrant("ec_a", 100, 150, types.EntitlementGrantMeasureQuantity), // over quota, crossing not recorded yet
		makeSlotGrant("ec_b", 200, 40, types.EntitlementGrantMeasureQuantity),
	}
	res, applied, _ := bs.adjustMeterUsageGrants(context.Background(), li, c, grants, newTestPriceService(), nil, nil, nil, nil, grantSpan(grants))
	if !applied {
		t.Fatalf("expected applied=true")
	}
	if !res.Overage.IsZero() {
		t.Fatalf("Overage = %s; want 0 (bills on the next pass once recorded)", res.Overage)
	}
	if !res.PerECOverage["ec_a"].Equal(decimal.NewFromInt(50)) {
		t.Fatalf("PerECOverage attribution wrong: %v", res.PerECOverage)
	}
}

func TestAdjustMeterUsageGrants_AllUnderQuota_ZerosBillable(t *testing.T) {
	// Every grant has usage <= quota → total overage is zero. Qty lane
	// pushes 0 into matchingCharge.Quantity (nothing billable this cycle).
	bs := newTestBillingService()
	li := linItem(false, false)
	c := charge(flatPrice(0.5))
	grants := []*entitlementgrant.EntitlementGrant{
		makeGrant(100, 40, types.EntitlementGrantMeasureQuantity),
		makeGrant(200, 100, types.EntitlementGrantMeasureQuantity),
	}
	res, applied, _ := bs.adjustMeterUsageGrants(context.Background(), li, c, grants, newTestPriceService(), nil, nil, nil, nil, grantSpan(grants))
	if !applied {
		t.Fatalf("expected applied=true (grants exist even if no overage)")
	}
	if !res.Overage.IsZero() {
		t.Fatalf("Overage should be zero, got %s", res.Overage)
	}
	if c.Amount != 0 || c.Quantity != 0 {
		t.Fatalf("under-quota grants should zero the charge, got amount=%v qty=%v", c.Amount, c.Quantity)
	}
}

func decs(vals ...string) []decimal.Decimal {
	return lo.Map(vals, func(v string, _ int) decimal.Decimal { return decimal.RequireFromString(v) })
}

func TestBilledAfterEntitlementGrant(t *testing.T) {
	tests := []struct {
		name    string
		gross   []decimal.Decimal
		granted string
		want    []decimal.Decimal
	}{
		{"prd example", decs("70", "50"), "30", decs("52.5", "37.5")},
		{"daily windows example", decs("30", "10"), "20", decs("15", "5")},
		{"grant covers everything", decs("70", "50"), "120", decs("0", "0")},
		{"grant above gross bills nothing", decs("70", "50"), "200", decs("0", "0")},
		{"no grant bills gross", decs("70", "50"), "0", decs("70", "50")},
		{"exact split", decs("10", "10", "20"), "30", decs("2.5", "2.5", "5")},
		{"thirds add up to the billable", decs("10", "10", "10.01"), "20.01", decs("3.33", "3.33", "3.34")},
		{"zero and negative lines get nothing", decs("0", "-5", "40"), "30", decs("0", "0", "10")},
		{"tiny shares never go negative", decs("0.02", "0.02", "0.02", "0.02"), "0.06", decs("0.01", "0.01", "0", "0")},
		{"rounded-down shares keep every cent", decs("0.01", "0.01", "0.01"), "0.01", decs("0.01", "0.01", "0")},
		{"sub-cent line still takes its rounded cent", decs("0.006"), "0", decs("0.01")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := billedAfterEntitlementGrant(tt.gross, decimal.RequireFromString(tt.granted), 2)
			require.Len(t, got, len(tt.want))
			for i := range tt.want {
				require.True(t, tt.want[i].Equal(got[i]), "line %d: want %s, got %s", i, tt.want[i], got[i])
			}
		})
	}
}

func (s *EntitlementGrantSuite) subGrantBilling() *billingService {
	return &billingService{ServiceParams: s.buildServiceParams()}
}

// seedSubGrantWindow stores a subscription entitlement grant window with its evaluated usage.
func (s *EntitlementGrantSuite) seedSubGrantWindow(id string, fx subGrantFixture, from, to time.Time, quota, usage int64, crossedAt *time.Time) *entitlementgrant.EntitlementGrant {
	g := &entitlementgrant.EntitlementGrant{
		ID:                  id,
		EntitlementConfigID: "ec_" + id,
		CustomerID:          fx.sub.CustomerID,
		SubscriptionID:      fx.sub.ID,
		ScopeEntityType:     types.EntitlementGrantScopeSubscription,
		ScopeEntityID:       fx.sub.ID,
		Measure:             types.EntitlementGrantMeasureAmount,
		Quota:               decimal.NewFromInt(quota),
		Usage:               decimal.NewFromInt(usage),
		QuotaCrossedAt:      crossedAt,
		ValidFrom:           from,
		ValidTo:             to,
		GrantStatus:         types.EntitlementGrantStatusActive,
		EnvironmentID:       types.GetEnvironmentID(s.GetContext()),
		BaseModel:           types.GetDefaultBaseModel(s.GetContext()),
	}
	_, err := s.GetStores().EntitlementGrantRepo.Create(s.GetContext(), g)
	s.Require().NoError(err)
	return g
}

// subGrantBlockers are the billing inputs that can stop subscription entitlement grants from applying.
type subGrantBlockers struct {
	featureGrants     map[string][]*entitlementgrant.EntitlementGrant
	commitmentLineIDs map[string]bool
}

// invoiceLines builds one invoice line per usage line with the given gross amounts.
func invoiceLines(fx subGrantFixture, calls, store string) []dto.CreateInvoiceLineItemRequest {
	return []dto.CreateInvoiceLineItemRequest{
		{SubscriptionLineItemID: lo.ToPtr(fx.callsLine), Amount: decimal.RequireFromString(calls), Quantity: decimal.NewFromInt(1)},
		{SubscriptionLineItemID: lo.ToPtr(fx.storeLine), Amount: decimal.RequireFromString(store), Quantity: decimal.NewFromInt(1)},
	}
}

func (s *EntitlementGrantSuite) applySubGrants(fx subGrantFixture, lines []dto.CreateInvoiceLineItemRequest, blockers subGrantBlockers) decimal.Decimal {
	b := s.subGrantBilling()
	start, end := fx.sub.CurrentPeriodStart, fx.sub.CurrentPeriodEnd
	// Billing hands in the lines it is billing.
	items, err := s.GetStores().SubscriptionLineItemRepo.ListBySubscription(s.GetContext(), fx.sub)
	s.Require().NoError(err)
	fx.sub.LineItems = items
	grants, err := b.loadSubscriptionEntitlementGrants(s.GetContext(), fx.sub, len(blockers.featureGrants) > 0, nil, blockers.commitmentLineIDs, nil, start, end)
	s.Require().NoError(err)
	reduction, err := b.applySubscriptionEntitlementGrants(s.GetContext(), fx.sub, grants, lines, start, end)
	s.Require().NoError(err)
	return reduction
}

func (s *EntitlementGrantSuite) TestSubscriptionEntitlementGrantBilling_SplitsOverageByShare() {
	fx := s.newSubGrantFixture("bill-share", dailySubscriptionEntitlementGrant(30, types.EntitlementGrantAllocationBehaviorFirstUsage))
	start := fx.sub.CurrentPeriodStart
	s.seedSubGrantWindow("eg-share", fx, start, fx.sub.CurrentPeriodEnd, 30, 120, nil)

	lines := invoiceLines(fx, "70", "50")
	reduction := s.applySubGrants(fx, lines, subGrantBlockers{})

	s.True(decimal.NewFromInt(30).Equal(reduction), "got %s", reduction)
	s.True(decimal.RequireFromString("52.5").Equal(lines[0].Amount), "calls: got %s", lines[0].Amount)
	s.True(decimal.RequireFromString("37.5").Equal(lines[1].Amount), "storage: got %s", lines[1].Amount)
	s.Equal("17.5", lines[0].Metadata[metadataKeySubscriptionEntitlementGrantAllowance])
	s.Equal("12.5", lines[1].Metadata[metadataKeySubscriptionEntitlementGrantAllowance])
	s.True(decimal.NewFromInt(1).Equal(lines[0].Quantity), "quantity keeps the real usage")
}

// A negative usage line is a correction: grants never raise it, on either path.
func (s *EntitlementGrantSuite) TestSubscriptionEntitlementGrantBilling_KeepsNegativeLines() {
	fx := s.newSubGrantFixture("bill-neg", dailySubscriptionEntitlementGrant(30, types.EntitlementGrantAllocationBehaviorFirstUsage))
	start, end := fx.sub.CurrentPeriodStart, fx.sub.CurrentPeriodEnd
	s.seedSubGrantWindow("eg-neg", fx, start, end, 30, 70, nil)

	lines := invoiceLines(fx, "100", "-30")
	reduction := s.applySubGrants(fx, lines, subGrantBlockers{})
	s.True(decimal.NewFromInt(30).Equal(reduction), "additive: got %s", reduction)
	s.True(decimal.NewFromInt(70).Equal(lines[0].Amount), "additive calls: got %s", lines[0].Amount)
	s.True(decimal.NewFromInt(-30).Equal(lines[1].Amount), "additive correction: got %s", lines[1].Amount)

	// A second window over the same span makes the windows overlap: the parallel path.
	s.seedSubGrantWindow("eg-neg-par", fx, start, end, 30, 70, nil)
	lines = invoiceLines(fx, "100", "-30")
	s.applySubGrants(fx, lines, subGrantBlockers{})
	s.True(decimal.NewFromInt(-30).Equal(lines[1].Amount), "parallel correction: got %s", lines[1].Amount)
}

func (s *EntitlementGrantSuite) TestSubscriptionEntitlementGrantBilling_DisjointWindowsAddUp() {
	fx := s.newSubGrantFixture("bill-days", dailySubscriptionEntitlementGrant(10, types.EntitlementGrantAllocationBehaviorFirstUsage))
	day := fx.sub.CurrentPeriodStart
	// Day 1: X $30 against $10 (over by $20). Day 2: Y $10, fully free.
	s.seedSubGrantWindow("eg-day1", fx, day, day.Add(24*time.Hour), 10, 30, nil)
	s.seedSubGrantWindow("eg-day2", fx, day.Add(24*time.Hour), day.Add(48*time.Hour), 10, 10, nil)

	lines := invoiceLines(fx, "30", "10")
	reduction := s.applySubGrants(fx, lines, subGrantBlockers{})

	s.True(decimal.NewFromInt(20).Equal(reduction), "got %s", reduction)
	s.True(decimal.NewFromInt(15).Equal(lines[0].Amount), "calls: got %s", lines[0].Amount)
	s.True(decimal.NewFromInt(5).Equal(lines[1].Amount), "storage: got %s", lines[1].Amount)
}

func (s *EntitlementGrantSuite) TestSubscriptionEntitlementGrantBilling_ParallelBillsOwnSpendAfterCrossing() {
	fx := s.newSubGrantFixture("bill-par", dailySubscriptionEntitlementGrant(10, types.EntitlementGrantAllocationBehaviorFirstUsage))
	start := fx.sub.CurrentPeriodStart
	crossed := start.Add(2 * time.Hour)
	// Before the crossing: calls $10. After: calls $3, storage $4.
	s.seedMeterUsage(fx.extID, fx.callsMeter, start.Add(time.Hour), 100)
	s.seedMeterUsage(fx.extID, fx.callsMeter, crossed.Add(time.Hour), 30)
	s.seedMeterUsage(fx.extID, fx.storeMeter, crossed.Add(2*time.Hour), 4)
	// Two parallel windows over the same span, both crossed at the same evaluation.
	end := start.Add(24 * time.Hour)
	s.seedSubGrantWindow("eg-par-a", fx, start, end, 10, 17, lo.ToPtr(crossed))
	s.seedSubGrantWindow("eg-par-b", fx, start, end, 8, 17, lo.ToPtr(crossed))

	lines := invoiceLines(fx, "13", "4")
	reduction := s.applySubGrants(fx, lines, subGrantBlockers{})

	s.True(decimal.NewFromInt(3).Equal(lines[0].Amount), "calls bills its spend after the crossing, got %s", lines[0].Amount)
	s.True(decimal.NewFromInt(4).Equal(lines[1].Amount), "storage bills its spend after the crossing, got %s", lines[1].Amount)
	s.True(decimal.NewFromInt(10).Equal(reduction), "got %s", reduction)
}

func (s *EntitlementGrantSuite) TestSubscriptionEntitlementGrantBilling_RejectedSubscriptionsBillInFull() {
	tests := []struct {
		name  string
		setup func(fx subGrantFixture) subGrantBlockers
	}{
		{"minimum spend", func(fx subGrantFixture) subGrantBlockers {
			fx.sub.CommitmentAmount = lo.ToPtr(decimal.NewFromInt(100))
			return subGrantBlockers{}
		}},
		{"line priced by a commitment", func(fx subGrantFixture) subGrantBlockers {
			return subGrantBlockers{commitmentLineIDs: map[string]bool{fx.storeLine: true}}
		}},
		{"line on another cadence", func(fx subGrantFixture) subGrantBlockers {
			item, err := s.GetStores().SubscriptionLineItemRepo.Get(s.GetContext(), fx.storeLine)
			s.Require().NoError(err)
			item.BillingPeriod = types.BILLING_PERIOD_WEEKLY
			s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Update(s.GetContext(), item))
			return subGrantBlockers{}
		}},
		{"feature grants on the subscription", func(fx subGrantFixture) subGrantBlockers {
			return subGrantBlockers{featureGrants: map[string][]*entitlementgrant.EntitlementGrant{fx.callsMeter: {{ID: "eg-feature"}}}}
		}},
	}
	for i, tt := range tests {
		s.Run(tt.name, func() {
			fx := s.newSubGrantFixture("bill-reject-"+string(rune('a'+i)), dailySubscriptionEntitlementGrant(30, types.EntitlementGrantAllocationBehaviorFirstUsage))
			s.seedSubGrantWindow("eg-reject-"+string(rune('a'+i)), fx, fx.sub.CurrentPeriodStart, fx.sub.CurrentPeriodEnd, 30, 120, nil)
			blockers := tt.setup(fx)

			lines := invoiceLines(fx, "70", "50")
			reduction := s.applySubGrants(fx, lines, blockers)

			s.True(reduction.IsZero(), "got %s", reduction)
			s.True(decimal.NewFromInt(70).Equal(lines[0].Amount))
			s.True(decimal.NewFromInt(50).Equal(lines[1].Amount))
		})
	}
}

func (s *EntitlementGrantSuite) TestSubscriptionEntitlementGrantBilling_InvoiceLinesThroughMeterCharges() {
	fx := s.newSubGrantFixture("bill-e2e", dailySubscriptionEntitlementGrant(30, types.EntitlementGrantAllocationBehaviorFirstUsage))
	start := fx.sub.CurrentPeriodStart
	s.seedMeterUsage(fx.extID, fx.callsMeter, start.Add(time.Hour), 700)  // $70
	s.seedMeterUsage(fx.extID, fx.storeMeter, start.Add(2*time.Hour), 50) // $50
	s.seedSubGrantWindow("eg-e2e", fx, start, fx.sub.CurrentPeriodEnd, 30, 120, nil)

	ctx := s.GetContext()
	params := s.buildServiceParams()
	items, err := s.GetStores().SubscriptionLineItemRepo.ListBySubscription(ctx, fx.sub)
	s.Require().NoError(err)
	fx.sub.LineItems = items
	usage, err := NewSubscriptionService(params).GetMeterUsageBySubscription(ctx, &dto.GetUsageBySubscriptionRequest{
		SubscriptionID: fx.sub.ID,
		StartTime:      start,
		EndTime:        fx.sub.CurrentPeriodEnd,
		Source:         string(types.UsageSourceInvoiceCreation),
	})
	s.Require().NoError(err)

	asOf := fx.sub.CurrentPeriodEnd
	lines, total, err := s.subGrantBilling().CalculateMeterUsageCharges(ctx, fx.sub, usage,
		start, fx.sub.CurrentPeriodEnd, types.UsageSourceInvoiceCreation, &asOf)
	s.Require().NoError(err)

	byLine := make(map[string]decimal.Decimal)
	for _, l := range lines {
		byLine[lo.FromPtr(l.SubscriptionLineItemID)] = l.Amount
	}
	s.True(decimal.RequireFromString("52.5").Equal(byLine[fx.callsLine]), "calls: got %s", byLine[fx.callsLine])
	s.True(decimal.RequireFromString("37.5").Equal(byLine[fx.storeLine]), "storage: got %s", byLine[fx.storeLine])
	s.True(decimal.NewFromInt(90).Equal(total), "total: got %s", total)
}

// A $50 monthly grant with a $15 auto invoice threshold: two threshold invoices and the month-end
// invoice bill $16, $16 and $18, which is the $100 spent less the $50 grant.
func (s *EntitlementGrantSuite) TestSubscriptionEntitlementGrantBilling_MonthlyGrantAcrossThresholdInvoices() {
	fx := s.newSubGrantFixture("bill-threshold", &entitlement.Entitlement{
		GrantDurationUnit: types.EntitlementGrantDurationUnitSubscriptionPeriod,
		GrantQuota:        lo.ToPtr(decimal.NewFromInt(50)),
	})
	ctx := s.GetContext()
	items, err := s.GetStores().SubscriptionLineItemRepo.ListBySubscription(ctx, fx.sub)
	s.Require().NoError(err)
	fx.sub.LineItems = items
	periodEnd := fx.sub.CurrentPeriodEnd
	day := func(n int) time.Time { return fx.sub.StartDate.Add(time.Duration(n) * 24 * time.Hour) }

	// billedSince refreshes the grant at `at` and prices usage since `from`, as the threshold job does.
	billedSince := func(from, at time.Time) decimal.Decimal {
		grants, _, err := s.grantService.EnsureGrantsForSubscriptions(ctx, s.customerOf(fx.sub), []*subscription.Subscription{fx.sub}, at)
		s.Require().NoError(err)
		s.Require().Len(grants, 1, "the threshold invoice must not open a second monthly window")
		s.Require().NoError(s.evalAlertService().EvaluateAndAlertEntitlementGrants(ctx, s.customerOf(fx.sub), []*subscription.Subscription{fx.sub}, at))
		// The threshold check's calculation, with the clock at `at` (the fixture subscription starts now).
		result, err := s.subGrantBilling().calculateMeterUsageCharges(ctx, types.UsageSourceInvoiceCreation, fx.sub, fx.sub.LineItems, from, at, true, &at, nil)
		s.Require().NoError(err)
		return result.TotalAmount
	}
	// invoice is a threshold invoice at `at`: the period restarts there.
	invoice := func(at time.Time) decimal.Decimal {
		amount := billedSince(fx.sub.CurrentPeriodStart, at)
		fx.sub.CurrentPeriodStart = at
		s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, fx.sub))
		return amount
	}

	s.seedMeterUsage(fx.extID, fx.callsMeter, day(10).Add(time.Hour), 400) // $40, month $40
	s.True(billedSince(fx.sub.CurrentPeriodStart, day(10).Add(2*time.Hour)).IsZero(), "inside the grant")

	s.seedMeterUsage(fx.extID, fx.storeMeter, day(13).Add(time.Hour), 20) // $20, month $60
	s.True(decimal.NewFromInt(10).Equal(billedSince(fx.sub.CurrentPeriodStart, day(13).Add(2*time.Hour))), "below the threshold")

	s.seedMeterUsage(fx.extID, fx.callsMeter, day(14).Add(time.Hour), 60) // $6, month $66
	first := invoice(day(14).Add(2 * time.Hour))
	s.True(decimal.NewFromInt(16).Equal(first), "first threshold invoice: got %s", first)

	s.seedMeterUsage(fx.extID, fx.storeMeter, day(18).Add(time.Hour), 10) // $10, month $76
	s.True(decimal.NewFromInt(10).Equal(billedSince(fx.sub.CurrentPeriodStart, day(18).Add(2*time.Hour))), "only spend since the cut")

	s.seedMeterUsage(fx.extID, fx.callsMeter, day(21).Add(time.Hour), 60) // $6, month $82
	second := invoice(day(21).Add(2 * time.Hour))
	s.True(decimal.NewFromInt(16).Equal(second), "second threshold invoice: got %s", second)

	s.seedMeterUsage(fx.extID, fx.storeMeter, day(28).Add(time.Hour), 18) // $18, month $100
	last := billedSince(fx.sub.CurrentPeriodStart, periodEnd)
	s.True(decimal.NewFromInt(18).Equal(last), "month-end invoice: got %s", last)
	s.True(decimal.NewFromInt(50).Equal(first.Add(second).Add(last)), "$100 spent less the $50 grant")
}

// Spend outside the grant's window stays billed: before a grant that starts mid-period, and after one
// that ends early. $90 spent, the window saw $40 of it against a $30 quota: $60 is billed.
func (s *EntitlementGrantSuite) TestSubscriptionEntitlementGrantBilling_SpendOutsideTheWindowStaysBilled() {
	tests := []struct {
		name     string
		from, to func(fx subGrantFixture) time.Time
	}{
		{"grant starts mid-period",
			func(fx subGrantFixture) time.Time { return fx.sub.CurrentPeriodStart.Add(19 * 24 * time.Hour) },
			func(fx subGrantFixture) time.Time { return fx.sub.CurrentPeriodEnd }},
		{"grant ends early",
			func(fx subGrantFixture) time.Time { return fx.sub.CurrentPeriodStart },
			func(fx subGrantFixture) time.Time { return fx.sub.CurrentPeriodStart.Add(10 * 24 * time.Hour) }},
	}
	for i, tt := range tests {
		s.Run(tt.name, func() {
			fx := s.newSubGrantFixture("bill-outside-"+string(rune('a'+i)), dailySubscriptionEntitlementGrant(30, types.EntitlementGrantAllocationBehaviorFirstUsage))
			s.seedSubGrantWindow("eg-outside-"+string(rune('a'+i)), fx, tt.from(fx), tt.to(fx), 30, 40, nil)

			lines := invoiceLines(fx, "60", "30")
			reduction := s.applySubGrants(fx, lines, subGrantBlockers{})

			s.True(decimal.NewFromInt(30).Equal(reduction), "the grant covers $30: got %s", reduction)
			s.True(decimal.NewFromInt(40).Equal(lines[0].Amount), "calls: got %s", lines[0].Amount)
			s.True(decimal.NewFromInt(20).Equal(lines[1].Amount), "storage: got %s", lines[1].Amount)
		})
	}
}

func (s *EntitlementGrantSuite) TestSubscriptionEntitlementGrantBilling_RefreshesStaleUsageBeforeBilling() {
	fx := s.newSubGrantFixture("bill-stale", dailySubscriptionEntitlementGrant(50, types.EntitlementGrantAllocationBehaviorFirstUsage))
	start := fx.sub.CurrentPeriodStart
	// The window ends with the period, and its stored usage predates $30 of spend.
	g := s.seedSubGrantWindow("eg-stale", fx, start, fx.sub.CurrentPeriodEnd, 50, 0, nil)
	s.seedMeterUsage(fx.extID, fx.callsMeter, start.Add(time.Hour), 100)
	s.seedMeterUsage(fx.extID, fx.storeMeter, start.Add(time.Hour), 20)

	items, err := s.GetStores().SubscriptionLineItemRepo.ListBySubscription(s.GetContext(), fx.sub)
	s.Require().NoError(err)
	// The invoice's own line list must survive the refresh.
	fx.sub.LineItems = items[:1]
	at := start.Add(2 * time.Hour)
	s.Require().NoError(NewAlertService(s.buildServiceParams()).EvaluateAndAlertEntitlementGrants(s.GetContext(), s.customerOf(fx.sub), []*subscription.Subscription{fx.sub}, at))
	s.Len(fx.sub.LineItems, 1, "refresh replaced the caller's line items")
	fx.sub.LineItems = items

	stored, err := s.GetStores().EntitlementGrantRepo.Get(s.GetContext(), g.ID)
	s.Require().NoError(err)
	s.True(decimal.NewFromInt(30).Equal(stored.Usage), "stored usage: got %s", stored.Usage)
	s.Require().NotNil(stored.LastComputedAt)
	s.True(at.Equal(*stored.LastComputedAt), "measured through the invoice's as-of")

	lines := invoiceLines(fx, "10", "20")
	reduction := s.applySubGrants(fx, lines, subGrantBlockers{})

	s.True(decimal.NewFromInt(30).Equal(reduction), "got %s", reduction)
	s.True(lines[0].Amount.IsZero(), "calls: got %s", lines[0].Amount)
	s.True(lines[1].Amount.IsZero(), "storage: got %s", lines[1].Amount)
}

// A historical recalculation must not overwrite usage alert evaluation measured later.
func (s *EntitlementGrantSuite) TestSubscriptionEntitlementGrantBilling_RefreshSkipsWindowMeasuredLater() {
	fx := s.newSubGrantFixture("bill-hist", dailySubscriptionEntitlementGrant(50, types.EntitlementGrantAllocationBehaviorFirstUsage))
	start := fx.sub.CurrentPeriodStart
	g := s.seedSubGrantWindow("eg-hist", fx, start, fx.sub.CurrentPeriodEnd, 50, 40, nil)
	measured := start.Add(3 * time.Hour)
	g.LastComputedAt = &measured
	s.Require().NoError(s.GetStores().EntitlementGrantRepo.UpdateSnapshot(s.GetContext(), g))
	s.seedMeterUsage(fx.extID, fx.callsMeter, start.Add(time.Hour), 100) // $10 by the historical as-of

	items, err := s.GetStores().SubscriptionLineItemRepo.ListBySubscription(s.GetContext(), fx.sub)
	s.Require().NoError(err)
	fx.sub.LineItems = items
	s.Require().NoError(NewAlertService(s.buildServiceParams()).EvaluateAndAlertEntitlementGrants(s.GetContext(), s.customerOf(fx.sub), []*subscription.Subscription{fx.sub}, start.Add(2*time.Hour)))

	stored, err := s.GetStores().EntitlementGrantRepo.Get(s.GetContext(), g.ID)
	s.Require().NoError(err)
	s.True(decimal.NewFromInt(40).Equal(stored.Usage), "stored usage: got %s", stored.Usage)
}

// Billing measures an ended window one last time and finalizes it.
func (s *EntitlementGrantSuite) TestSubscriptionEntitlementGrantBilling_RefreshFinalizesEndedWindow() {
	fx := s.newSubGrantFixture("bill-ended", dailySubscriptionEntitlementGrant(20, types.EntitlementGrantAllocationBehaviorFirstUsage))
	start := fx.sub.CurrentPeriodStart
	end := start.Add(24 * time.Hour)
	g := s.seedSubGrantWindow("eg-ended", fx, start, end, 20, 0, nil)
	s.seedMeterUsage(fx.extID, fx.callsMeter, start.Add(time.Hour), 300) // $30

	items, err := s.GetStores().SubscriptionLineItemRepo.ListBySubscription(s.GetContext(), fx.sub)
	s.Require().NoError(err)
	fx.sub.LineItems = items
	s.Require().NoError(NewAlertService(s.buildServiceParams()).EvaluateAndAlertEntitlementGrants(s.GetContext(), s.customerOf(fx.sub), []*subscription.Subscription{fx.sub}, end.Add(time.Hour)))

	stored, err := s.GetStores().EntitlementGrantRepo.Get(s.GetContext(), g.ID)
	s.Require().NoError(err)
	s.True(decimal.NewFromInt(30).Equal(stored.Usage), "stored usage: got %s", stored.Usage)
	s.Equal(types.EntitlementGrantStatusExhausted, stored.GrantStatus)
	s.Require().NotNil(stored.LastComputedAt)
	s.False(stored.LastComputedAt.Before(end), "the ended window is finalized")
	logs, err := s.GetStores().AlertLogsRepo.ListByEntity(s.GetContext(), types.AlertEntityTypeEntitlementGrant, g.ID, 10)
	s.Require().NoError(err)
	s.Require().Len(logs, 1, "billing fires the exhaustion alert")
	s.Equal(types.AlertStateInAlarm, logs[0].AlertStatus)
}

// ---------------------------------------------------------------------------
// Split lines: a price change splits a meter into back-to-back lines; each line
// bills only the grant overage reached inside its own window.
// ---------------------------------------------------------------------------

var (
	splitT0     = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	splitChange = time.Date(2026, 11, 15, 14, 0, 0, 0, time.UTC)
	splitT2     = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
)

func splitLines(qtyA, qtyB int64) []lineUsage {
	return []lineUsage{
		{start: splitT0, end: splitChange, usage: decimal.NewFromInt(qtyA)},
		{start: splitChange, end: splitT2, usage: decimal.NewFromInt(qtyB)},
	}
}

func windowedGrant(quota, usage int64, from, to time.Time, measure types.EntitlementGrantMeasure) *entitlementgrant.EntitlementGrant {
	g := makeGrant(quota, usage, measure)
	g.ValidFrom, g.ValidTo = from, to
	return g
}

// billSplit runs the grant fold once per line and returns each line's billed amount (price is 1 per unit).
func billSplit(t *testing.T, bs *billingService, m *meter.Meter, grants []*entitlementgrant.EntitlementGrant, lines []lineUsage) []decimal.Decimal {
	t.Helper()
	out := make([]decimal.Decimal, 0, len(lines))
	for _, l := range lines {
		c := charge(flatPrice(1))
		_, applied, err := bs.adjustMeterUsageGrants(context.Background(), linItem(false, false), c, grants,
			newTestPriceService(), m, nil, []string{"cust_ext"}, lines, TimeInterval{Start: l.start, End: l.end})
		require.NoError(t, err)
		require.True(t, applied)
		out = append(out, c.AmountDecimal())
	}
	return out
}

func TestAdjustMeterUsageGrants_SplitLines_FromLineUsage(t *testing.T) {
	// nil meter and usage repo: any ClickHouse read would fail, so these cuts come from line usage alone.
	tests := []struct {
		name       string
		grant      *entitlementgrant.EntitlementGrant
		qtyA, qtyB int64
		want       []int64
	}{
		{
			name:  "overage after the price change bills on the new line only",
			grant: windowedGrant(1000, 1200, splitT0, splitT2, types.EntitlementGrantMeasureQuantity),
			qtyA:  700, qtyB: 500,
			want: []int64{0, 200},
		},
		{
			name:  "overage across the change splits by when it happened",
			grant: windowedGrant(1000, 1200, splitT0, splitT2, types.EntitlementGrantMeasureQuantity),
			qtyA:  1100, qtyB: 100,
			want: []int64{100, 100},
		},
		{
			name:  "amount measure splits the same way in currency",
			grant: windowedGrant(10, 12, splitT0, splitT2, types.EntitlementGrantMeasureAmount),
			qtyA:  7, qtyB: 5,
			want: []int64{0, 2},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := billSplit(t, newTestBillingService(), nil, []*entitlementgrant.EntitlementGrant{tt.grant}, splitLines(tt.qtyA, tt.qtyB))
			for i, w := range tt.want {
				require.True(t, got[i].Equal(decimal.NewFromInt(w)), "line %d: overage %s, want %d", i, got[i], w)
			}
		})
	}
}

func TestAdjustMeterUsageGrants_SplitLines_GrantStartingMidPeriodQueriesTheCut(t *testing.T) {
	// The grant starts after the meter's first line, so usage up to the price change is read from ClickHouse.
	from := splitT0.Add(5 * 24 * time.Hour)
	bs, m := newMergedWindowBillingService(t, []struct {
		at  time.Time
		qty int64
	}{
		{splitT0.Add(24 * time.Hour), 400}, // before the grant: no grant covers it, billed in full on line A
		{from.Add(24 * time.Hour), 700},
		{splitChange.Add(24 * time.Hour), 500},
	})
	grant := windowedGrant(1000, 1200, from, splitT2, types.EntitlementGrantMeasureQuantity)
	got := billSplit(t, bs, m, []*entitlementgrant.EntitlementGrant{grant}, splitLines(1100, 500))
	require.True(t, got[0].Equal(decimal.NewFromInt(400)), "line A: %s, want 400 (usage before the grant)", got[0])
	require.True(t, got[1].Equal(decimal.NewFromInt(200)), "line B: %s, want 200", got[1])
}

func TestAdjustMeterUsageGrants_SplitLines_StraddlingDailyGrantQueriesTheCut(t *testing.T) {
	// The Nov 15 daily grant straddles the 14:00 price change, so neither line covers a side of the
	// cut and its usage before 14:00 is read from ClickHouse. The Nov 3 grant sits inside line A.
	day := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	bs, m := newMergedWindowBillingService(t, []struct {
		at  time.Time
		qty int64
	}{
		{day.Add(2 * time.Hour), 80},
		{day.Add(16 * time.Hour), 50},
	})
	grants := []*entitlementgrant.EntitlementGrant{
		windowedGrant(100, 120, time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC), types.EntitlementGrantMeasureQuantity),
		windowedGrant(100, 130, day, day.Add(24*time.Hour), types.EntitlementGrantMeasureQuantity),
	}
	got := billSplit(t, bs, m, grants, splitLines(5000, 5000))
	require.True(t, got[0].Equal(decimal.NewFromInt(20)), "line A: %s, want 20 (Nov 3 overage)", got[0])
	require.True(t, got[1].Equal(decimal.NewFromInt(30)), "line B: %s, want 30 (Nov 15 overage, all after 14:00)", got[1])
}

func TestAdjustMeterUsageGrants_SplitLines_MergedWindowsClipToLine(t *testing.T) {
	// Parallel ECs, both crossed before the change: each line bills only the usage after crossing inside its window.
	cross := splitT0.Add(24 * time.Hour)
	bs, m := newMergedWindowBillingService(t, []struct {
		at  time.Time
		qty int64
	}{
		{splitT0.Add(12 * time.Hour), 500}, // before crossing, never billed
		{splitT0.Add(2 * 24 * time.Hour), 40},
		{splitT2.Add(-24 * time.Hour), 60},
	})
	grants := []*entitlementgrant.EntitlementGrant{
		makeCrossedGrant("ec_a", 400, 600, splitT0, splitT2, cross),
		makeCrossedGrant("ec_b", 450, 600, splitT0, splitT2, cross),
	}
	got := billSplit(t, bs, m, grants, splitLines(540, 60))
	require.True(t, got[0].Equal(decimal.NewFromInt(40)), "line A: %s, want 40", got[0])
	require.True(t, got[1].Equal(decimal.NewFromInt(60)), "line B: %s, want 60", got[1])
}

func TestAdjustMeterUsageGrants_ZeroLengthLineBillsNothing(t *testing.T) {
	// A line starting exactly at asOf has an empty window: it must not re-bill the grant's overage.
	g := windowedGrant(1000, 1200, splitT0, splitT2, types.EntitlementGrantMeasureQuantity)
	res, applied, err := newTestBillingService().adjustMeterUsageGrants(context.Background(), linItem(false, false), charge(flatPrice(1)),
		[]*entitlementgrant.EntitlementGrant{g}, newTestPriceService(), nil, nil, nil, splitLines(1200, 0)[:1], TimeInterval{Start: splitChange, End: splitChange})
	require.NoError(t, err)
	require.True(t, applied)
	require.True(t, res.Overage.IsZero(), "overage %s, want 0", res.Overage)
}

func TestLineUsageByMeter(t *testing.T) {
	items := []*subscription.SubscriptionLineItem{
		{ID: "b", MeterID: "meter_x", PriceType: types.PRICE_TYPE_USAGE, StartDate: splitChange},
		{ID: "a", MeterID: "meter_x", PriceType: types.PRICE_TYPE_USAGE, StartDate: splitT0, EndDate: splitChange},
		{ID: "no_grants", MeterID: "meter_y", PriceType: types.PRICE_TYPE_USAGE, StartDate: splitT0},
		{ID: "fixed", PriceType: types.PRICE_TYPE_FIXED, StartDate: splitT0},
	}
	charges := map[string][]*dto.SubscriptionUsageByMetersResponse{
		"a":         {{Quantity: 600, Amount: 6}, {Quantity: 100, Amount: 2, IsOverage: true}},
		"b":         {{Quantity: 500, Amount: 5}},
		"no_grants": {{Quantity: 900, Amount: 9}},
	}
	for _, tt := range []struct {
		measure      types.EntitlementGrantMeasure
		wantA, wantB int64
	}{
		{types.EntitlementGrantMeasureQuantity, 700, 500},
		{types.EntitlementGrantMeasureAmount, 8, 5},
	} {
		t.Run(tt.measure.String(), func(t *testing.T) {
			grants := map[string][]*entitlementgrant.EntitlementGrant{"meter_x": {makeGrant(1, 0, tt.measure)}}
			asOf := splitT2.Add(-24 * time.Hour)
			got := lineUsageByMeter(items, charges, grants, splitT0, splitT2, asOf)
			require.NotContains(t, got, "meter_y", "meters without grants are skipped")
			lines := got["meter_x"]
			require.Len(t, lines, 2)
			require.Equal(t, splitT0, lines[0].start, "lines ordered by start")
			require.True(t, lines[0].usage.Equal(decimal.NewFromInt(tt.wantA)), "line a usage %s", lines[0].usage)
			require.Equal(t, splitChange, lines[1].start)
			require.Equal(t, asOf, lines[1].end, "an open line is clipped at asOf")
			require.True(t, lines[1].usage.Equal(decimal.NewFromInt(tt.wantB)), "line b usage %s", lines[1].usage)
		})
	}
}

func TestAdjustMeterUsageGrants_UnlimitedGrantCoversOnlyItsWindow(t *testing.T) {
	// The unlimited Nov 15 grant makes its day free; usage on other days has no grant and bills in full.
	day := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	bs, m := newMergedWindowBillingService(t, []struct {
		at  time.Time
		qty int64
	}{
		{splitT0.Add(24 * time.Hour), 100},
		{day.Add(2 * time.Hour), 300},
		{day.Add(16 * time.Hour), 200},
		{splitT2.Add(-24 * time.Hour), 70},
	})
	g := windowedGrant(0, 500, day, day.Add(24*time.Hour), types.EntitlementGrantMeasureQuantity)
	g.Unlimited = true
	got := billSplit(t, bs, m, []*entitlementgrant.EntitlementGrant{g}, splitLines(400, 270))
	require.True(t, got[0].Equal(decimal.NewFromInt(100)), "line A: %s, want 100", got[0])
	require.True(t, got[1].Equal(decimal.NewFromInt(70)), "line B: %s, want 70", got[1])
}

func TestAdjustMeterUsageGrants_UsageOutsideGrantWindowsBills(t *testing.T) {
	// Two daily grants with a gap day between them and nothing after the second.
	// Usage in no window has no grant to cover it, so it bills at the line price next to the overage.
	d1 := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	d3 := d1.Add(48 * time.Hour)
	bs, m := newMergedWindowBillingService(t, []struct {
		at  time.Time
		qty int64
	}{
		{d1.Add(time.Hour), 120},           // day 1: quota 100, overage 20
		{d1.Add(30 * time.Hour), 45},       // gap day, no grant
		{d3.Add(time.Hour), 90},            // day 3: under quota
		{splitT2.Add(-24 * time.Hour), 15}, // after the last grant
		{splitT0.Add(time.Hour), 10},       // before the first grant
	})
	grants := []*entitlementgrant.EntitlementGrant{
		windowedGrant(100, 120, d1, d1.Add(24*time.Hour), types.EntitlementGrantMeasureQuantity),
		windowedGrant(100, 90, d3, d3.Add(24*time.Hour), types.EntitlementGrantMeasureQuantity),
	}
	got := billSplit(t, bs, m, grants, []lineUsage{{start: splitT0, end: splitT2, usage: decimal.NewFromInt(280)}})
	require.True(t, got[0].Equal(decimal.NewFromInt(90)), "billed %s, want 90 (20 overage + 10 + 45 + 15 outside)", got[0])
}

func TestAdjustMeterUsageGrants_GrantsCoveringTheLineNeverQueryOutside(t *testing.T) {
	// Back-to-back grants tile the line: nothing is outside, so nil meter proves no ClickHouse read.
	mid := splitT0.Add(10 * 24 * time.Hour)
	grants := []*entitlementgrant.EntitlementGrant{
		windowedGrant(100, 150, splitT0, mid, types.EntitlementGrantMeasureQuantity),
		windowedGrant(100, 80, mid, splitT2, types.EntitlementGrantMeasureQuantity),
	}
	got := billSplit(t, newTestBillingService(), nil, grants, []lineUsage{{start: splitT0, end: splitT2, usage: decimal.NewFromInt(230)}})
	require.True(t, got[0].Equal(decimal.NewFromInt(50)), "billed %s, want 50", got[0])
}

func TestAdjustMeterUsageGrants_OutsideReadFailureLeavesChargeUntouched(t *testing.T) {
	// The overage comes from line usage, but the gap after the grant needs ClickHouse; with no usage repo that read fails.
	mid := splitT0.Add(10 * 24 * time.Hour)
	grants := []*entitlementgrant.EntitlementGrant{windowedGrant(100, 150, splitT0, mid, types.EntitlementGrantMeasureQuantity)}
	c := charge(flatPrice(1))
	c.Amount = 1000
	_, applied, err := newTestBillingService().adjustMeterUsageGrants(context.Background(), linItem(false, false), c, grants,
		newTestPriceService(), nil, nil, []string{"cust_ext"}, []lineUsage{{start: splitT0, end: splitT2, usage: decimal.NewFromInt(150)}},
		TimeInterval{Start: splitT0, End: splitT2})
	require.Error(t, err)
	require.False(t, applied)
	require.Equal(t, float64(1000), c.Quantity)
	require.Equal(t, float64(1000), c.Amount)
}

// Events that land after the last alert evaluation reach a feature grant's stored usage before billing.
func (s *EntitlementGrantSuite) TestFeatureEntitlementGrantBilling_RefreshesStaleUsageBeforeBilling() {
	ctx := s.GetContext()
	cust, sub, m := s.recoveryFixture(types.ResetUsageBillingPeriod)
	start := sub.CurrentPeriodStart
	evaluatedAt := start.Add(time.Hour + time.Minute)
	s.seedMeterUsage(cust.ExternalID, m.ID, start.Add(time.Hour), 50)
	grants, _, err := s.grantService.EnsureGrantsForSubscriptions(ctx, cust, []*subscription.Subscription{sub}, evaluatedAt)
	s.Require().NoError(err)
	s.Require().Len(grants, 1)
	params := s.buildServiceParams()
	s.Require().NoError(NewAlertService(params).EvaluateAndAlertEntitlementGrants(ctx, cust, []*subscription.Subscription{sub}, evaluatedAt))

	s.seedMeterUsage(cust.ExternalID, m.ID, start.Add(2*time.Hour), 80)
	billedAt := start.Add(3 * time.Hour)
	s.Require().NoError(NewAlertService(params).EvaluateAndAlertEntitlementGrants(ctx, cust, []*subscription.Subscription{sub}, billedAt))

	stored, err := s.GetStores().EntitlementGrantRepo.Get(ctx, grants[0].ID)
	s.Require().NoError(err)
	s.True(decimal.NewFromInt(130).Equal(stored.Usage), "stored usage: got %s", stored.Usage)
	s.Equal(types.EntitlementGrantStatusExhausted, stored.GrantStatus)
	s.Require().NotNil(stored.LastComputedAt)
	s.True(billedAt.Equal(*stored.LastComputedAt), "measured through the invoice's as-of")
}

// Compute after rollover opens and measures a window the alert workflow never opened in the invoice period.
func (s *EntitlementGrantSuite) TestFeatureEntitlementGrantBilling_OpensMissingWindowAfterRollover() {
	ctx := s.GetContext()
	cust, sub, m := s.recoveryFixture(types.ResetUsageBillingPeriod)
	periodStart, periodEnd := sub.CurrentPeriodStart, sub.CurrentPeriodEnd
	s.seedMeterUsage(cust.ExternalID, m.ID, periodStart.Add(time.Hour), 150)

	sub.CurrentPeriodStart = periodEnd
	sub.CurrentPeriodEnd = periodEnd.Add(periodEnd.Sub(periodStart))
	sub.BillingPeriodCount = 1
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))

	_, err := s.subGrantBilling().PrepareSubscriptionInvoiceRequest(ctx, &dto.PrepareSubscriptionInvoiceRequestParams{
		Subscription:   sub,
		PeriodStart:    periodStart,
		PeriodEnd:      periodEnd,
		ReferencePoint: types.ReferencePointPeriodEnd,
		AsOf:           periodEnd.Add(time.Hour),
	})
	s.Require().NoError(err)

	grants, err := s.GetStores().EntitlementGrantRepo.List(ctx, types.NewNoLimitEntitlementGrantFilter().
		WithSubscriptionIDs(sub.ID).WithCycleOverlap(periodStart, periodEnd))
	s.Require().NoError(err)
	s.Require().Len(grants, 1, "the invoice period's window is opened")
	g := grants[0]
	s.False(g.ValidFrom.Before(periodStart))
	s.False(g.ValidTo.After(periodEnd))
	s.True(decimal.NewFromInt(150).Equal(g.Usage), "stored usage: got %s", g.Usage)
	s.Equal(types.EntitlementGrantStatusExhausted, g.GrantStatus)
}

func (s *EntitlementGrantSuite) listSubscriptionGrants(sub *subscription.Subscription) []*entitlementgrant.EntitlementGrant {
	grants, err := s.GetStores().EntitlementGrantRepo.List(s.GetContext(), types.NewNoLimitEntitlementGrantFilter().WithSubscriptionIDs(sub.ID))
	s.Require().NoError(err)
	return grants
}

// Events that reach meter_usage after an alert run finalized the window (consumer lag, DLQ replay)
// are still counted when the invoice is computed.
func (s *EntitlementGrantSuite) TestFeatureEntitlementGrantBilling_RemeasuresFinalizedWindowForLateEvents() {
	ctx := s.GetContext()
	cust, sub, m := s.recoveryFixture(types.ResetUsageBillingPeriod)
	start := sub.CurrentPeriodStart
	alerts := NewAlertService(s.buildServiceParams())
	s.seedMeterUsage(cust.ExternalID, m.ID, start.Add(time.Hour), 120)
	s.Require().NoError(alerts.EvaluateAndAlertEntitlementGrants(ctx, cust, []*subscription.Subscription{sub}, start.Add(time.Hour+time.Minute)))
	grants := s.listSubscriptionGrants(sub)
	s.Require().Len(grants, 1)
	end := start.Add(2 * time.Hour)
	s.Require().NoError(s.GetStores().EntitlementGrantRepo.CloseWindow(ctx, grants[0].ID, end))
	s.Require().NoError(alerts.EvaluateAndAlertEntitlementGrants(ctx, cust, []*subscription.Subscription{sub}, end.Add(time.Minute)))
	finalized, err := s.GetStores().EntitlementGrantRepo.Get(ctx, grants[0].ID)
	s.Require().NoError(err)
	s.Require().False(finalized.LastComputedAt.Before(finalized.ValidTo), "precondition: the window is finalized")

	s.seedMeterUsage(cust.ExternalID, m.ID, end.Add(-time.Minute), 30) // late: lands after finalization
	s.Require().NoError(s.subGrantBilling().refreshEntitlementGrantsForInvoice(ctx, sub, start, sub.CurrentPeriodEnd, end.Add(time.Hour)))

	stored, err := s.GetStores().EntitlementGrantRepo.Get(ctx, grants[0].ID)
	s.Require().NoError(err)
	s.True(decimal.NewFromInt(150).Equal(stored.Usage), "stored usage: got %s", stored.Usage)
}

// A repeat compute at the same as-of still picks up events that landed after the first one finalized the window.
func (s *EntitlementGrantSuite) TestFeatureEntitlementGrantBilling_RepeatComputeAtSameAsOfPicksUpLateEvents() {
	ctx := s.GetContext()
	cust, sub, m := s.recoveryFixture(types.ResetUsageBillingPeriod)
	start := sub.CurrentPeriodStart
	s.seedMeterUsage(cust.ExternalID, m.ID, start.Add(time.Hour), 120)
	s.Require().NoError(NewAlertService(s.buildServiceParams()).EvaluateAndAlertEntitlementGrants(ctx, cust, []*subscription.Subscription{sub}, start.Add(time.Hour+time.Minute)))
	g := s.listSubscriptionGrants(sub)[0]
	end := start.Add(2 * time.Hour)
	s.Require().NoError(s.GetStores().EntitlementGrantRepo.CloseWindow(ctx, g.ID, end))
	asOf := end.Add(time.Hour)
	billing := s.subGrantBilling()

	s.Require().NoError(billing.refreshEntitlementGrantsForInvoice(ctx, sub, start, sub.CurrentPeriodEnd, asOf))
	first, err := s.GetStores().EntitlementGrantRepo.Get(ctx, g.ID)
	s.Require().NoError(err)
	s.Require().True(first.LastComputedAt.Equal(asOf), "precondition: the first compute finalized the window at the as-of")

	s.seedMeterUsage(cust.ExternalID, m.ID, end.Add(-time.Minute), 30) // late: lands between the two computes
	s.Require().NoError(billing.refreshEntitlementGrantsForInvoice(ctx, sub, start, sub.CurrentPeriodEnd, asOf))

	stored, err := s.GetStores().EntitlementGrantRepo.Get(ctx, g.ID)
	s.Require().NoError(err)
	s.True(decimal.NewFromInt(150).Equal(stored.Usage), "stored usage: got %s", stored.Usage)
}

// A plan change bills a partial period inside the current cycle; the window it opens spans the real
// cycle with one quota, not a sliver that ends at the change.
func (s *EntitlementGrantSuite) TestFeatureEntitlementGrantBilling_PartialPeriodOpensRealWindow() {
	ctx := s.GetContext()
	cust, sub, m := s.recoveryFixture(types.ResetUsageBillingPeriod)
	start := sub.CurrentPeriodStart
	s.seedMeterUsage(cust.ExternalID, m.ID, start.Add(time.Hour), 10)
	changeAt := start.Add(2 * time.Hour)

	s.Require().NoError(s.subGrantBilling().refreshEntitlementGrantsForInvoice(ctx, sub, start, changeAt, changeAt))
	s.Require().NoError(NewAlertService(s.buildServiceParams()).EvaluateAndAlertEntitlementGrants(ctx, cust, []*subscription.Subscription{sub}, changeAt.Add(time.Hour)))

	grants := s.listSubscriptionGrants(sub)
	s.Require().Len(grants, 1, "one window for the cycle")
	s.True(grants[0].ValidTo.Equal(sub.CurrentPeriodEnd), "window ends with the cycle: got %s", grants[0].ValidTo)
}

func (s *EntitlementGrantSuite) TestUpdateSnapshot_OlderMeasurementDoesNotOverwriteNewer() {
	ctx := s.GetContext()
	cust, sub, m := s.recoveryFixture(types.ResetUsageBillingPeriod)
	start := sub.CurrentPeriodStart
	s.seedMeterUsage(cust.ExternalID, m.ID, start.Add(time.Hour), 120)
	s.Require().NoError(NewAlertService(s.buildServiceParams()).EvaluateAndAlertEntitlementGrants(ctx, cust, []*subscription.Subscription{sub}, start.Add(2*time.Hour)))
	g := s.listSubscriptionGrants(sub)[0]

	s.Require().NoError(s.GetStores().EntitlementGrantRepo.UpdateSnapshot(ctx, grantUsageSnapshot(g, decimal.NewFromInt(80), start.Add(time.Hour))))

	stored, err := s.GetStores().EntitlementGrantRepo.Get(ctx, g.ID)
	s.Require().NoError(err)
	s.True(decimal.NewFromInt(120).Equal(stored.Usage), "stored usage: got %s", stored.Usage)
	s.Equal(types.EntitlementGrantStatusExhausted, stored.GrantStatus)
}

type failingAlertLogsRepo struct{ alertlogs.Repository }

func (failingAlertLogsRepo) Create(context.Context, *alertlogs.AlertLog) error {
	return ierr.NewError("alert log store unavailable").Mark(ierr.ErrDatabase)
}

// A failed alert write must not block billing: usage is still measured and stored.
func (s *EntitlementGrantSuite) TestEvaluate_AlertFailureDoesNotBlock() {
	ctx := s.GetContext()
	cust, sub, m := s.recoveryFixture(types.ResetUsageBillingPeriod)
	start := sub.CurrentPeriodStart
	s.seedMeterUsage(cust.ExternalID, m.ID, start.Add(time.Hour), 120) // exhausts the 100 quota, so an alert is due
	params := s.buildServiceParams()
	params.AlertLogsRepo = failingAlertLogsRepo{Repository: params.AlertLogsRepo}

	s.Require().NoError(NewAlertService(params).EvaluateAndAlertEntitlementGrants(ctx, cust, []*subscription.Subscription{sub}, start.Add(2*time.Hour)))

	stored := s.listSubscriptionGrants(sub)[0]
	s.True(decimal.NewFromInt(120).Equal(stored.Usage), "stored usage: got %s", stored.Usage)
}

func (s *EntitlementGrantSuite) withRefreshOnRead(enabled bool) {
	cfg := s.GetConfig()
	previous := cfg.EntitlementGrants.RefreshOnRead
	cfg.EntitlementGrants.RefreshOnRead = enabled
	s.T().Cleanup(func() { cfg.EntitlementGrants.RefreshOnRead = previous })
}

func grantUsageInResponse(features []*dto.AggregatedFeature, featureID string) *decimal.Decimal {
	for _, f := range features {
		if f.Feature != nil && f.Feature.ID == featureID && f.Entitlement != nil && f.Entitlement.GrantState != nil && len(f.Entitlement.GrantState.Allowances) > 0 {
			return &f.Entitlement.GrantState.Allowances[0].Usage
		}
	}
	return nil
}

// A customer read with refresh_grants returns freshly measured grant usage, only when the config allows it.
func (s *EntitlementGrantSuite) TestCustomerEntitlementsRead_RefreshGrantsFollowsConfig() {
	ctx := s.GetContext()
	cust, sub, m := s.recoveryFixture(types.ResetUsageBillingPeriod)
	// The read evaluates at the real clock, and this fixture's period starts now.
	s.seedMeterUsage(cust.ExternalID, m.ID, sub.CurrentPeriodStart, 60)
	read := func() *dto.CustomerEntitlementsResponse {
		resp, err := s.subGrantBilling().GetCustomerEntitlementsForSubscriptions(ctx, cust.ID, []*subscription.Subscription{sub},
			&dto.GetCustomerEntitlementsRequest{RefreshGrants: true})
		s.Require().NoError(err)
		return resp
	}

	s.withRefreshOnRead(false)
	read()
	s.Empty(s.listSubscriptionGrants(sub), "disabled in config: the read changes nothing")

	s.withRefreshOnRead(true)
	usage := grantUsageInResponse(read().Features, "feature-recovery")
	s.Require().NotNil(usage, "the response carries the grant state")
	s.True(decimal.NewFromInt(60).Equal(*usage), "returned usage: got %s", usage)
}

// The usage summary forwards refresh_grants to the entitlements read it is built from.
func (s *EntitlementGrantSuite) TestCustomerUsageSummary_RefreshGrantsReturnsFreshUsage() {
	ctx := s.GetContext()
	cust, sub, m := s.recoveryFixture(types.ResetUsageBillingPeriod)
	s.seedMeterUsage(cust.ExternalID, m.ID, sub.CurrentPeriodStart, 60)
	s.withRefreshOnRead(true)

	resp, err := s.subGrantBilling().GetCustomerUsageSummary(ctx, cust.ID, &dto.GetCustomerUsageSummaryRequest{RefreshGrants: true})
	s.Require().NoError(err)
	var usage *decimal.Decimal
	for _, f := range resp.Features {
		if f.Feature != nil && f.Feature.ID == "feature-recovery" && f.GrantState != nil && len(f.GrantState.Allowances) > 0 {
			usage = &f.GrantState.Allowances[0].Usage
		}
	}
	s.Require().NotNil(usage, "the summary carries the grant state")
	s.True(decimal.NewFromInt(60).Equal(*usage), "returned usage: got %s", usage)
}

// The subscription read refreshes only live subscriptions: window opening ignores status.
func (s *EntitlementGrantSuite) TestSubscriptionEntitlementsRead_RefreshesOnlyLiveSubscriptions() {
	ctx := s.GetContext()
	cust, sub, m := s.recoveryFixture(types.ResetUsageBillingPeriod)
	s.seedMeterUsage(cust.ExternalID, m.ID, sub.CurrentPeriodStart, 60)
	s.withRefreshOnRead(true)
	subSvc := NewSubscriptionService(s.buildServiceParams())
	read := func() *dto.SubscriptionEntitlementsResponse {
		resp, err := subSvc.GetActiveAggregatedSubscriptionEntitlements(ctx, sub.ID, &dto.GetSubscriptionEntitlementsRequest{RefreshGrants: true})
		s.Require().NoError(err)
		return resp
	}

	sub.SubscriptionStatus = types.SubscriptionStatusCancelled
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
	read()
	s.Empty(s.listSubscriptionGrants(sub), "a cancelled subscription is not refreshed")

	sub.SubscriptionStatus = types.SubscriptionStatusActive
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
	usage := grantUsageInResponse(read().Features, "feature-recovery")
	s.Require().NotNil(usage, "the response carries the grant state")
	s.True(decimal.NewFromInt(60).Equal(*usage), "returned usage: got %s", usage)
}

// gapEvents is 4 units before the Nov 10 daily amount grant and 4 after it, none inside.
func gapEvents(t *testing.T) (*billingService, *meter.Meter, []*entitlementgrant.EntitlementGrant) {
	t.Helper()
	day := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	bs, m := newMergedWindowBillingService(t, []struct {
		at  time.Time
		qty int64
	}{
		{splitT0.Add(24 * time.Hour), 4},
		{splitT2.Add(-24 * time.Hour), 4},
	})
	grants := []*entitlementgrant.EntitlementGrant{windowedGrant(100, 0, day, day.Add(24*time.Hour), types.EntitlementGrantMeasureAmount)}
	return bs, m, grants
}

func billLine(t *testing.T, bs *billingService, m *meter.Meter, grants []*entitlementgrant.EntitlementGrant, p *priceDomain.Price) decimal.Decimal {
	t.Helper()
	c := charge(p)
	_, applied, err := bs.adjustMeterUsageGrants(context.Background(), linItem(false, false), c, grants, newTestPriceService(), m, nil,
		[]string{"cust_ext"}, []lineUsage{{start: splitT0, end: splitT2}}, TimeInterval{Start: splitT0, End: splitT2})
	require.NoError(t, err)
	require.True(t, applied)
	return c.AmountDecimal()
}

func TestAdjustMeterUsageGrants_AmountGapsBillAtEachLinesOwnPrice(t *testing.T) {
	// Two lines on the same meter at $1 and $2: each bills the 8 gap units at its own price, not the meter's combined cost.
	bs, m, grants := gapEvents(t)
	p2 := flatPrice(2)
	p2.ID = "price_flat_2"
	got1, got2 := billLine(t, bs, m, grants, flatPrice(1)), billLine(t, bs, m, grants, p2)
	require.True(t, got1.Equal(decimal.NewFromInt(8)), "$1 line billed %s, want 8", got1)
	require.True(t, got2.Equal(decimal.NewFromInt(16)), "$2 line billed %s, want 16", got2)
}

func TestAdjustMeterUsageGrants_AmountGapsPricedOnceAcrossGaps(t *testing.T) {
	// $10 per package of 10, rounded up: 8 gap units are one package, not one per gap.
	bs, m, grants := gapEvents(t)
	pkg := flatPrice(10)
	pkg.BillingModel = types.BILLING_MODEL_PACKAGE
	pkg.TransformQuantity = priceDomain.JSONBTransformQuantity{DivideBy: 10, Round: types.ROUND_UP}
	got := billLine(t, bs, m, grants, pkg)
	require.True(t, got.Equal(decimal.NewFromInt(10)), "billed %s, want 10", got)
}
