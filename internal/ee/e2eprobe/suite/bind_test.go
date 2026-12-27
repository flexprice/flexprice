package suite

import (
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/ee/e2eprobe"
)

func bindingsOf(t *testing.T, s *Suite, scenario string) []Binding {
	t.Helper()
	all, err := s.Bindings(newFakeCatalog())
	if err != nil {
		t.Fatal(err)
	}
	var out []Binding
	for _, b := range all {
		if b.Scenario == scenario {
			out = append(out, b)
		}
	}
	return out
}

func TestBindings_ByTraitAndExplicit(t *testing.T) {
	s := Default()
	usage := bindingsOf(t, s, "usage")
	if len(usage) != 8 {
		t.Fatalf("usage bindings = %d, want 8 (every events persona, bucketed included)", len(usage))
	}
	for _, b := range usage {
		if b.Every != 15*time.Minute || b.Kind != e2eprobe.KindProbe {
			t.Errorf("usage binding carries wrong every/kind: %+v", b)
		}
	}
	lifecycle := bindingsOf(t, s, "lifecycle")
	if len(lifecycle) != 1 || lifecycle[0].Persona != "baseline-a" {
		t.Errorf("lifecycle bindings = %+v, want baseline-a only", lifecycle)
	}
	preflight := bindingsOf(t, s, "preflight")
	if len(preflight) != 1 || preflight[0].Persona != "" || preflight[0].Every != 6*time.Hour {
		t.Errorf("preflight binding = %+v", preflight)
	}
	wallet := bindingsOf(t, s, "wallet-debit")
	if len(wallet) != 2 || wallet[0].Persona != "wallet-a" || wallet[1].Persona != "wallet-rollup" {
		t.Errorf("wallet-debit must bind to wallet-a and wallet-rollup, got %+v", wallet)
	}
}

func TestBindings_SortedAndSkipDisabled(t *testing.T) {
	s := Default()
	off := false
	mustScenario(s, "usage").Enabled = &off
	all, err := s.Bindings(newFakeCatalog())
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i < len(all); i++ {
		if all[i-1].Scenario > all[i].Scenario || (all[i-1].Scenario == all[i].Scenario && all[i-1].Persona > all[i].Persona) {
			t.Fatalf("bindings not sorted at %d: %+v %+v", i, all[i-1], all[i])
		}
	}
	if len(bindingsOf(t, s, "usage")) != 0 {
		t.Error("disabled scenario must produce no bindings")
	}
}
