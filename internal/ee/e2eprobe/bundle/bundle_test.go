package bundle

import (
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/ee/e2eprobe"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/incident"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/scenario"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/suite"
)

type oneScenario struct{}

func (oneScenario) Scenario(name string) (suite.ScenarioInfo, bool) {
	if name != "usage" {
		return suite.ScenarioInfo{}, false
	}
	return suite.ScenarioInfo{Name: "usage", Kind: e2eprobe.KindProbe, Traits: []e2eprobe.Trait{e2eprobe.TraitEvents}, Every: time.Hour, Summary: "totals match", Areas: []e2eprobe.Area{e2eprobe.AreaUsage}}, true
}
func (oneScenario) Profile(string) (int, bool) { return 27, true }
func (oneScenario) Names() []string            { return []string{"usage"} }

const tinySuite = `version: 1
personas:
  - { name: solo, traits: [subscription], events: standard }
scenarios:
  - { name: usage, every: 1h }
`

func newBuilder(t *testing.T) *Builder {
	t.Helper()
	s, err := suite.Parse([]byte(tinySuite))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	return New(Sources{
		Version:    "abc1234",
		SuitePath:  "/etc/e2eprobe/suite.yaml",
		SuiteBytes: []byte(tinySuite),
		Suite:      s,
		Catalog:    oneScenario{},
		Status:     func() scenario.Status { return scenario.Status{RunID: "run-1", StartedAt: now} },
		State:      func() incident.State { return incident.State{SavedAt: now} },
		Logs:       func() []string { return []string{`{"msg":"one"}`} },
		Identity: func() incident.Identity {
			return incident.Identity{Region: "staging-mumbai", TenantID: "tnt_1", EnvironmentID: "env_1"}
		},
		Now: func() time.Time { return now.Add(time.Minute) },
	})
}
