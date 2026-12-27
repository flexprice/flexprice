package suite

import (
	"strings"
	"testing"

	"github.com/flexprice/flexprice/internal/ee/e2eprobe"
)

func TestValidate(t *testing.T) {
	cat := newFakeCatalog()
	cases := []struct {
		name string
		edit func(s *Suite)
		want string
	}{
		{"wallet trait without block", func(s *Suite) { p := mustPersona(s, "wallet-a"); p.Wallet = nil }, "wallet"},
		{"external id prefix", func(s *Suite) { s.Personas[0].ExternalID = "cust-real" }, "e2eprobe-"},
		{"unknown scenario", func(s *Suite) { s.Scenarios = append(s.Scenarios, Scenario{Name: "teleport"}) }, "teleport"},
		{"explicit persona missing trait", func(s *Suite) { mustScenario(s, "tax-preview").Personas = []string{"baseline-a"} }, "tax"},
		{"no persona for trait", func(s *Suite) {
			mustPersona(s, "alert-canary").Traits = []e2eprobe.Trait{e2eprobe.TraitSubscription, e2eprobe.TraitWallet}
		}, "low-balance-alert"},
		{"budget", func(s *Suite) { s.Defaults.Load.MaxEventsPerDay = 1000 }, "65472 events/day exceeds 1000"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := withPayer(Default())
			tc.edit(s)
			err := Validate(s, cat)
			if err == nil {
				t.Fatalf("expected error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}

func mustPersona(s *Suite, name string) *Persona {
	for i := range s.Personas {
		if s.Personas[i].Name == name {
			return &s.Personas[i]
		}
	}
	panic("no persona " + name)
}

func mustScenario(s *Suite, name string) *Scenario {
	for i := range s.Scenarios {
		if s.Scenarios[i].Name == name {
			return &s.Scenarios[i]
		}
	}
	panic("no scenario " + name)
}
