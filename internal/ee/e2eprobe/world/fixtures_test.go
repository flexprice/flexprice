package world

import (
	"context"
	"strings"
	"testing"

	"github.com/flexprice/flexprice/internal/ee/e2eprobe"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/probetest"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/suite"
)

type counts struct{ features, plans, prices, entitlements, grants, coupons, taxRates, customers, subs, wallets, taxAssocs int }

func count(fc *probetest.Client) counts {
	return counts{
		features:     len(fc.Feature.Created),
		plans:        len(fc.Plan.Created),
		prices:       len(fc.Price.Created),
		entitlements: len(fc.Entitlement.Created),
		grants:       len(fc.Entitlement.CreatedWithGrant),
		coupons:      len(fc.Coupon.Created),
		taxRates:     len(fc.TaxRate.Created),
		customers:    len(fc.Customer.Created),
		subs:         len(fc.Subscription.Created),
		wallets:      len(fc.Wallet.Created),
		taxAssocs:    len(fc.TaxAssoc.Created),
	}
}

func TestFixtures_ProvisionIsIdempotent(t *testing.T) {
	w, fc := newWorld(t, suite.Default())
	ctx := context.Background()
	if err := w.Provision(ctx); err != nil {
		t.Fatalf("provision: %v", err)
	}
	fx := w.Fixtures()
	if !fx.Ready() || fx.PlanID() == "" || fx.TaxRateCode() != e2eprobe.SharedTaxRateCode || fx.TaxRateID() == "" || fx.CouponID() == "" || fx.CouponCode() != e2eprobe.SharedCouponCode {
		t.Fatalf("fixtures incomplete: plan=%q tax=%q/%q coupon=%q/%q", fx.PlanID(), fx.TaxRateID(), fx.TaxRateCode(), fx.CouponID(), fx.CouponCode())
	}
	for _, m := range e2eprobe.Meters() {
		if fx.MeterID(m.Key) == "" || fx.FeatureID(m.Key) == "" || fx.PriceID(m.Key) == "" {
			t.Errorf("meter %s: meter=%q feature=%q price=%q", m.Key, fx.MeterID(m.Key), fx.FeatureID(m.Key), fx.PriceID(m.Key))
		}
	}
	if fx.SoftLimitEntitlementID("count") == "" || fx.SoftLimitEntitlementID("sum_commit") != "" || fx.SoftLimitEntitlementID("sum_multiplier") != "" || fx.GrantEntitlementID() == "" {
		t.Errorf("entitlements: count=%q sum_commit=%q sum_multiplier=%q grant=%q", fx.SoftLimitEntitlementID("count"), fx.SoftLimitEntitlementID("sum_commit"), fx.SoftLimitEntitlementID("sum_multiplier"), fx.GrantEntitlementID())
	}
	first := count(fc)
	want := counts{features: 14, plans: 2, prices: 16, entitlements: 6, grants: 1, coupons: 1, taxRates: 1, customers: 11, subs: 12, wallets: 3, taxAssocs: 1}
	if first != want {
		t.Fatalf("first provision created %+v, want %+v", first, want)
	}
	if err := w.Provision(ctx); err != nil {
		t.Fatalf("second provision: %v", err)
	}
	if second := count(fc); second != first {
		t.Errorf("second provision must create nothing: %+v vs %+v", second, first)
	}
}

// The usage rollup plan carries one usage price, on the entitlement-free meter, and the
// usage_rollup persona subscribes to it instead of the shared plan.
func TestFixtures_RollupPlanHoldsOnlyTheSumCommitPrice(t *testing.T) {
	w, fc := newWorld(t, suite.Default())
	if err := w.Provision(context.Background()); err != nil {
		t.Fatalf("provision: %v", err)
	}
	fx := w.Fixtures()
	if fx.RollupPlanID() == "" || fx.RollupPlanID() == fx.PlanID() {
		t.Fatalf("rollup plan = %q, shared plan = %q", fx.RollupPlanID(), fx.PlanID())
	}
	var rollupPrices []string
	for _, p := range fc.Price.Items {
		if p.EntityID != nil && *p.EntityID == fx.RollupPlanID() {
			rollupPrices = append(rollupPrices, *p.MeterID)
		}
	}
	if len(rollupPrices) != 1 || rollupPrices[0] != fx.MeterID("sum_commit") {
		t.Errorf("rollup plan prices on meters %v, want only %s", rollupPrices, fx.MeterID("sum_commit"))
	}

	walletRollup, _ := w.Persona("wallet-rollup")
	sub := fc.Subscription.Items[walletRollup.SubscriptionID()]
	if sub.PlanID == nil || *sub.PlanID != fx.RollupPlanID() || walletRollup.WalletID() == "" {
		t.Errorf("wallet-rollup subscription plan = %v, wallet = %q; want plan %s and a wallet", sub.PlanID, walletRollup.WalletID(), fx.RollupPlanID())
	}
	walletA, _ := w.Persona("wallet-a")
	if plan := fc.Subscription.Items[walletA.SubscriptionID()].PlanID; plan == nil || *plan != fx.PlanID() {
		t.Errorf("wallet-a must stay on the shared plan, got %v", plan)
	}
}

func TestFixtures_GrantFailureIsNotFatal(t *testing.T) {
	w, fc := newWorld(t, suite.Default())
	fc.Entitlement.CreateGrantErr = probetest.ServerError(500)
	if err := w.Provision(context.Background()); err != nil {
		t.Fatalf("grant provisioning must not fail the world: %v", err)
	}
	if w.Fixtures().GrantEntitlementID() != "" {
		t.Error("grant id must stay empty when the grant was not created")
	}
	granted, _ := w.Persona("granted")
	if granted.Gap(e2eprobe.TraitAdditiveGrant) == "" {
		t.Error("granted persona must record the missing grant as a gap")
	}
}

func TestFixtures_EnsuresTenantSettings(t *testing.T) {
	w, fc := newWorld(t, suite.Default())
	fc.TenantOps.Settings["wallet_balance_alert_config"] = map[string]any{"alert_enabled": false, "thresholds": "kept"}
	if err := w.Provision(context.Background()); err != nil {
		t.Fatalf("provision: %v", err)
	}
	if got := fc.TenantOps.Settings["wallet_balance_alert_config"]; got["alert_enabled"] != true || got["thresholds"] != "kept" {
		t.Fatalf("the suite's setting fields are written over the stored value, the rest kept: %v", got)
	}
	if len(fc.TenantOps.Updates) != 1 || fc.TenantOps.Updates[0].Key != "wallet_balance_alert_config" || fc.TenantOps.Updates[0].Value["alert_enabled"] != true {
		t.Fatalf("updates = %+v", fc.TenantOps.Updates)
	}
	if err := w.Provision(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(fc.TenantOps.Updates) != 1 {
		t.Fatalf("a setting already at its value is not written again: %+v", fc.TenantOps.Updates)
	}
	if gap := w.SettingGap("wallet_balance_alert_config"); gap != "" {
		t.Errorf("no gap once the write succeeded, got %q", gap)
	}
}

func TestFixtures_SettingWriteRefusedIsAGapNotAFailure(t *testing.T) {
	w, fc := newWorld(t, suite.Default())
	fc.TenantOps.Settings["wallet_balance_alert_config"] = map[string]any{"alert_enabled": false}
	fc.TenantOps.UpdateErr = probetest.Forbidden()
	if err := w.Provision(context.Background()); err != nil {
		t.Fatalf("a refused setting write must not stop provisioning: %v", err)
	}
	if gap := w.SettingGap("wallet_balance_alert_config"); !strings.Contains(gap, "403") || !strings.Contains(gap, "super-admin") {
		t.Fatalf("gap = %q", gap)
	}
	if fc.TenantOps.Settings["wallet_balance_alert_config"]["alert_enabled"] != false {
		t.Error("the stored value stays as the server has it")
	}
	fc.TenantOps.UpdateErr = probetest.Invalid("billing_entity_config cannot be changed through the settings API")
	if err := w.Provision(context.Background()); err != nil {
		t.Fatalf("a setting the API refuses to write is an operator's problem, not a provisioning error: %v", err)
	}
	if gap := w.SettingGap("wallet_balance_alert_config"); !strings.Contains(gap, "cannot be changed through the settings API") || !strings.Contains(gap, "console") {
		t.Fatalf("gap = %q", gap)
	}
	fc.TenantOps.UpdateErr = probetest.ServerError(503)
	if err := w.Provision(context.Background()); err == nil {
		t.Fatal("an API outage during the write is a provisioning error, not a gap")
	}
}
