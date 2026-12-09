package scenarios

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/ee/e2eprobe"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/probetest"
	"github.com/flexprice/go-sdk/v2/models/types"
)

func TestPreflight_PassesWhenConnectionsAndSettingsMatch(t *testing.T) {
	d := newTestDeps(t)
	d.fc.TenantOps.Connections = []e2eprobe.Connection{{ID: "c1", ProviderType: "stripe"}}
	d.Suite.Tenant.Settings = map[string]map[string]any{"wallet_balance_alert_config": {"enabled": true}}
	d.fc.TenantOps.Settings["wallet_balance_alert_config"] = map[string]any{"enabled": true, "extra": "ignored"}
	r := run(t, d, newPreflight(d.Deps), "")
	if r.Status != e2eprobe.StatusPass {
		t.Fatalf("result = %+v", r)
	}
}

func TestPreflight_MismatchNamesMissingConnectionAndSetting(t *testing.T) {
	d := newTestDeps(t)
	d.Suite.Tenant.Settings = map[string]map[string]any{"invoice_config": {"auto_finalize": true}}
	d.fc.TenantOps.Settings["invoice_config"] = map[string]any{"auto_finalize": false}
	r := run(t, d, newPreflight(d.Deps), "")
	if r.Status != e2eprobe.StatusFail || r.Step != "preflight" || len(r.Mismatches) != 2 {
		t.Fatalf("result = %+v", r)
	}
	if !strings.Contains(r.Mismatches[0], "connection stripe") || !strings.Contains(r.Mismatches[1], "invoice_config.auto_finalize") {
		t.Errorf("mismatches = %v", r.Mismatches)
	}
}

func TestPreflight_ReportsPersonaGapsAsAttrs(t *testing.T) {
	d := newTestDeps(t)
	d.fc.TenantOps.Connections = []e2eprobe.Connection{{ID: "c1", ProviderType: "stripe"}}
	committed, _ := d.World.Persona("committed")
	sub := d.fc.Subscription.Items[committed.SubscriptionID()]
	sub.CommitmentAmount = nil
	d.fc.Subscription.Items[committed.SubscriptionID()] = sub
	if err := d.World.Provision(context.Background()); err != nil {
		t.Fatal(err)
	}
	r := run(t, d, newPreflight(d.Deps), "")
	if r.Status != e2eprobe.StatusPass {
		t.Fatalf("gaps are reported, not failed: %+v", r)
	}
	if !strings.Contains(r.Attrs["gap.committed.commitment"], "predates") {
		t.Errorf("attrs = %v", r.Attrs)
	}
}

func TestPreflight_InfraErrorIsAFailure(t *testing.T) {
	d := newTestDeps(t)
	d.fc.TenantOps.ConnectionsErr = probetest.ServerError(503)
	r := run(t, d, newPreflight(d.Deps), "")
	if r.Status != e2eprobe.StatusFail || r.Step != "connections" || !r.Infra {
		t.Fatalf("result = %+v", r)
	}
	_ = types.StatusPublished
}

func TestPreflight_MissingConnectionAndSettingAreSetupNeeds(t *testing.T) {
	d := newTestDeps(t)
	d.Suite.Tenant.Settings = map[string]map[string]any{"wallet_balance_alert_config": {"alert_enabled": true}}
	d.fc.TenantOps.Settings["wallet_balance_alert_config"] = map[string]any{"alert_enabled": false}
	r := run(t, d, newPreflight(d.Deps), "")
	if r.Status != e2eprobe.StatusFail || !r.Setup || r.Step != "preflight" || len(r.Mismatches) != 2 {
		t.Fatalf("result = %+v", r)
	}
	if !strings.Contains(r.Mismatches[0], "connection stripe is not configured") || !strings.Contains(r.Mismatches[0], "connect stripe in the console") {
		t.Errorf("connection need = %q", r.Mismatches[0])
	}
	if !strings.Contains(r.Mismatches[1], "setting wallet_balance_alert_config.alert_enabled is false, the suite expects true") || !strings.Contains(r.Mismatches[1], "console") {
		t.Errorf("setting need = %q", r.Mismatches[1])
	}
}

func TestPreflight_SettingNeedNamesWhyTheProbeCouldNotSetIt(t *testing.T) {
	d := newTestDeps(t)
	d.fc.TenantOps.Connections = []e2eprobe.Connection{{ID: "c1", ProviderType: "stripe"}}
	provisionFresh(t, d, func(fc *probetest.Client) {
		fc.TenantOps.Settings["wallet_balance_alert_config"] = map[string]any{"alert_enabled": false}
		fc.TenantOps.UpdateErr = probetest.Forbidden()
		fc.TenantOps.Connections = []e2eprobe.Connection{{ID: "c1", ProviderType: "stripe"}}
	})
	r := run(t, d, newPreflight(d.Deps), "")
	if r.Status != e2eprobe.StatusFail || !r.Setup || len(r.Mismatches) != 1 {
		t.Fatalf("result = %+v", r)
	}
	if !strings.Contains(r.Mismatches[0], "403") || !strings.Contains(r.Mismatches[0], "super-admin") {
		t.Errorf("the need must say the probe's key was refused and how to fix that: %q", r.Mismatches[0])
	}
}

func TestPreflight_AJustWrittenSettingIsNotANeedWhileTheReadPathMayLag(t *testing.T) {
	d := newTestDeps(t)
	d.fc.TenantOps.Connections = []e2eprobe.Connection{{ID: "c1", ProviderType: "stripe"}}
	provisionFresh(t, d, func(fc *probetest.Client) {
		delete(fc.TenantOps.Settings, "wallet_balance_alert_config")
		fc.TenantOps.Connections = []e2eprobe.Connection{{ID: "c1", ProviderType: "stripe"}}
	})
	// Reads keep answering as before the write: a replica behind the writer, or a pod's two-minute cache.
	d.fc.TenantOps.StaleReads = 1000
	r := run(t, d, newPreflight(d.Deps), "")
	if r.Status != e2eprobe.StatusPass || !strings.Contains(r.Attrs["setting.wallet_balance_alert_config"], "written") {
		t.Fatalf("a setting the probe wrote moments ago is judged by the write, with a note: %+v", r)
	}
	d.now = testNow.Add(4 * time.Minute)
	r = run(t, d, newPreflight(d.Deps), "")
	if r.Status != e2eprobe.StatusFail || !r.Setup || len(r.Mismatches) != 1 || !strings.Contains(r.Mismatches[0], "wallet_balance_alert_config is not set") {
		t.Fatalf("once the read path had time to settle, what it answers is the truth: %+v", r)
	}
}

func TestPreflight_MissingSettingKeyIsASetupNeed(t *testing.T) {
	d := newTestDeps(t)
	d.fc.TenantOps.Connections = []e2eprobe.Connection{{ID: "c1", ProviderType: "stripe"}}
	d.Suite.Tenant.Settings = map[string]map[string]any{"wallet_balance_alert_config": {"alert_enabled": true}}
	delete(d.fc.TenantOps.Settings, "wallet_balance_alert_config")
	r := run(t, d, newPreflight(d.Deps), "")
	if r.Status != e2eprobe.StatusFail || !r.Setup || len(r.Mismatches) != 1 || !strings.Contains(r.Mismatches[0], "setting wallet_balance_alert_config is not set") {
		t.Fatalf("result = %+v", r)
	}
}
