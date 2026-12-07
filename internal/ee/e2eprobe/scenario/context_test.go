package scenario

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/flexprice/flexprice/internal/ee/e2eprobe"
	"github.com/shopspring/decimal"
)

func TestContext_CollectsMismatchesAndAttrs(t *testing.T) {
	deps, _ := newDeps(t, true)
	taxed, _ := deps.World.Persona("taxed")
	sc := NewContext(deps, taxed, "usage")
	sc.Money("sum cost", decimal.RequireFromString("1.00"), decimal.RequireFromString("1.005"))
	sc.Money("tax", decimal.RequireFromString("1.00"), decimal.RequireFromString("1.02"))
	sc.Quantity("count", decimal.NewFromInt(30), decimal.NewFromInt(30))
	sc.Count("line items", 3, 2)
	sc.Truth("subscription active", true)
	sc.Attr("subscription_id", "sub_1")
	r := sc.Result("assert_usage")
	if r.Status != e2eprobe.StatusFail || r.Step != "assert_usage" || len(r.Mismatches) != 2 {
		t.Fatalf("result = %+v", r)
	}
	if r.Mismatches[0] != "tax: want 1.00, got 1.02" || r.Mismatches[1] != "line items: want 3, got 2" {
		t.Errorf("mismatch text = %v", r.Mismatches)
	}
	if r.Attrs["persona"] != "taxed" || r.Attrs["external_customer_id"] != "e2eprobe-taxed" || r.Attrs["scenario"] != "usage" || r.Attrs["subscription_id"] != "sub_1" {
		t.Errorf("attrs = %v", r.Attrs)
	}
	if sc.Persona() != taxed || sc.Client() != deps.Client || sc.World() != deps.World || sc.Ledger() != deps.Ledger || sc.Inbox() != deps.Inbox || sc.Suite() != deps.Suite || sc.RunID() != "run-test" || sc.Tick() != deps.Tick || !sc.Now().Equal(testNow) || sc.Scenario() != "usage" || sc.Logger() == nil {
		t.Error("getters must hand back the deps")
	}

	clean := NewContext(deps, taxed, "usage")
	clean.Truth("ok", true)
	if r := clean.Result("assert"); r.Status != e2eprobe.StatusPass || r.Attrs["persona"] != "taxed" {
		t.Errorf("no mismatches must pass with attrs, got %+v", r)
	}
}

func TestContext_SkipAndFailCarryPersonaAttrs(t *testing.T) {
	deps, _ := newDeps(t, true)
	taxed, _ := deps.World.Persona("taxed")
	sc := NewContext(deps, taxed, "usage")
	sc.Attr("window", "10:00-11:00")
	skip := sc.Skip("window", "partial hour")
	if skip.Status != e2eprobe.StatusSkip || skip.Reason != "partial hour" || skip.Attrs["persona"] != "taxed" || skip.Attrs["window"] != "10:00-11:00" {
		t.Errorf("skip = %+v", skip)
	}
	fail := sc.Fail("get", errors.New("boom"))
	if fail.Status != e2eprobe.StatusFail || fail.Reason != "boom" || fail.Attrs["scenario"] != "usage" || fail.Attrs["external_customer_id"] == "" {
		t.Errorf("fail = %+v", fail)
	}
	tenant := NewContext(deps, nil, "preflight")
	if r := tenant.Result("x"); r.Attrs["persona"] != "" || r.Attrs["scenario"] != "preflight" {
		t.Errorf("tenant-level attrs = %v", r.Attrs)
	}
	if tenant.Persona() != nil {
		t.Error("tenant-level context has no persona")
	}
}

func TestContext_CloneUsesPersonaAndScenario(t *testing.T) {
	deps, fc := newDeps(t, true)
	taxed, _ := deps.World.Persona("taxed")
	sc := NewContext(deps, taxed, "tax-preview")
	eph, err := sc.Clone(context.Background())
	if err != nil || eph.Scenario() != "tax-preview" {
		t.Fatalf("clone: %+v %v", eph, err)
	}
	if fc.Customer.Items[eph.ExternalID()].Metadata["e2eprobe_persona"] != "taxed" {
		t.Error("clone must be stamped from the context's persona")
	}
	if _, err := NewContext(deps, nil, "preflight").Clone(context.Background()); err == nil {
		t.Error("a tenant-level context cannot clone")
	}
}

func TestContext_NeedsMakeASetupResultUnlessSomethingAlsoFailed(t *testing.T) {
	deps, _ := newDeps(t, true)
	sc := NewContext(deps, nil, "preflight")
	sc.Need("connection stripe present", true, "connect it in the console")
	sc.Need("setting wallet_balance_alert_config.alert_enabled is false", false, "enable it in the console")
	r := sc.Result("preflight")
	if r.Status != e2eprobe.StatusFail || !r.Setup || r.Step != "preflight" || len(r.Mismatches) != 1 || r.Attrs["scenario"] != "preflight" {
		t.Fatalf("result = %+v", r)
	}
	if r.Mismatches[0] != "setting wallet_balance_alert_config.alert_enabled is false; enable it in the console" {
		t.Errorf("need text = %q", r.Mismatches[0])
	}
	sc.Truth("fixtures provisioned", false)
	r = sc.Result("preflight")
	if r.Setup || len(r.Mismatches) != 2 || r.Mismatches[0] != "fixtures provisioned" {
		t.Fatalf("a product failure outranks setup needs: %+v", r)
	}
	blocked := sc.Blocked("webhook_silence", "no webhook received for 6h; route the tenant's webhooks to this probe")
	if blocked.Status != e2eprobe.StatusFail || !blocked.Setup || blocked.Step != "webhook_silence" || blocked.Reason != "no webhook received for 6h; route the tenant's webhooks to this probe" || blocked.Attrs["scenario"] != "preflight" {
		t.Fatalf("blocked = %+v", blocked)
	}
}

func TestContext_SkipForSetupIsASkipFlaggedSetup(t *testing.T) {
	deps, _ := newDeps(t, true)
	sc := NewContext(deps, nil, "low-balance-alert")
	r := sc.SkipForSetup("webhook", "alert raised; delivery cannot be judged until a webhook reaches this probe (see webhook-wiring)")
	if r.Status != e2eprobe.StatusSkip || !r.Setup || r.Step != "webhook" || !strings.Contains(r.Reason, "webhook-wiring") || r.Attrs["scenario"] != "low-balance-alert" {
		t.Fatalf("result = %+v", r)
	}
}
