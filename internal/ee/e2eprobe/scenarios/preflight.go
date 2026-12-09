package scenarios

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/flexprice/flexprice/internal/ee/e2eprobe"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/scenario"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/world"
)

// preflight compares the tenant with what the suite expects of it: connected
// providers, setting values and provisioned fixtures. Connections, and the
// settings provisioning could not write, are an operator's to provide, so they
// are reported as setup needs with the fix spelled out; persona gaps ride along
// as attributes so the digest shows them.
type preflight struct{}

func newPreflight(scenario.Deps) *preflight { return &preflight{} }

// settingSettle covers how long a setting read may disagree with a write the
// API confirmed: reads come from a replica and each API pod caches a setting
// for two minutes.
const settingSettle = 3 * time.Minute

func (*preflight) Name() string               { return "preflight" }
func (*preflight) Kind() e2eprobe.Kind        { return e2eprobe.KindPreflight }
func (*preflight) Requires() []e2eprobe.Trait { return nil }

func (*preflight) Run(ctx context.Context, sc *scenario.Context) e2eprobe.Result {
	conns, err := sc.Client().Tenant().ListConnections(ctx)
	if err != nil {
		return sc.Fail("connections", err)
	}
	have := map[string]bool{}
	for _, c := range conns {
		have[c.ProviderType] = true
	}
	for _, want := range sc.Suite().Tenant.Connections {
		sc.Need(fmt.Sprintf("connection %s is not configured", want), have[want], fmt.Sprintf("connect %s in the console, or drop it from tenant.connections in the suite", want))
	}

	keys := make([]string, 0, len(sc.Suite().Tenant.Settings))
	for key := range sc.Suite().Tenant.Settings {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		got, err := sc.Client().Tenant().GetSetting(ctx, key)
		if err != nil && !world.IsNotFound(err) {
			return sc.Fail("settings", err)
		}
		want := sc.Suite().Tenant.Settings[key]
		if len(world.SettingDiff(got, want)) > 0 && sc.World().SettingWrittenWithin(key, settingSettle) {
			// The write's own response held the value; a read this soon may still come from a replica or a pod's cache.
			sc.Attr("setting."+key, fmt.Sprintf("written less than %s ago; the read path still answers %v", settingSettle, got))
			continue
		}
		if world.IsNotFound(err) {
			sc.Need(fmt.Sprintf("setting %s is not set", key), false, settingFix(sc, key))
			continue
		}
		fields := make([]string, 0, len(want))
		for field := range want {
			fields = append(fields, field)
		}
		sort.Strings(fields)
		for _, field := range fields {
			sc.Need(fmt.Sprintf("setting %s.%s is %v, the suite expects %v", key, field, got[field], want[field]), fmt.Sprint(got[field]) == fmt.Sprint(want[field]), settingFix(sc, key))
		}
	}

	sc.Truth("fixtures provisioned", sc.World().Ready())
	for _, p := range sc.World().Personas() {
		for trait, reason := range p.Gaps() {
			sc.Attr("gap."+p.Name()+"."+string(trait), reason)
		}
	}
	return sc.Result("preflight")
}

// settingFix says why the suite's value does not hold: provisioning writes
// declared settings itself, so what remains is a refusal the world recorded,
// or a value that did not stick.
func settingFix(sc *scenario.Context, key string) string {
	if gap := sc.World().SettingGap(key); gap != "" {
		return gap
	}
	return "the probe could not keep it set; change it in the console"
}
