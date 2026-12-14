package incident

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// digestSections is the order the digest lists open incidents in, most urgent first.
var digestSections = []struct {
	kind    IncidentKind
	emoji   string
	heading string
}{
	{KindFailure, ":rotating_light:", "Failing"},
	{KindInfra, ":fire:", "API errors"},
	{KindSetup, ":wrench:", "Setup needed"},
	{KindCoverage, ":mag:", "No coverage"},
}

// FormatDigest renders the startup report and the periodic summary for Slack
// and the log: totals, open incidents by severity, and how many bindings skip
// per scenario. Setup and coverage incidents appear nowhere else, so it names
// every outstanding need; a skip's reason is on the dashboard, and a skip that
// outlasts its allowance is listed here as a coverage incident.
func FormatDigest(d Digest, id Identity) string {
	var b strings.Builder
	if d.Startup {
		b.WriteString(":clipboard: *STARTED*")
	} else {
		b.WriteString(":clipboard: *DIGEST*")
	}
	if where := id.Where(); where != "" {
		b.WriteString(" · " + where)
	}
	b.WriteString(" · " + d.GeneratedAt.UTC().Format("2006-01-02 15:04 UTC"))

	runs, passes := 0, 0
	var skipping []BindingState
	for _, st := range d.Bindings {
		runs += st.Runs
		passes += st.Passes
		if !st.SkippingSince.IsZero() {
			skipping = append(skipping, st)
		}
	}
	b.WriteString(fmt.Sprintf("\n%d bindings · %d runs · %d passed", len(d.Bindings), runs, passes))
	keys := make([]string, 0, len(d.Extra))
	for k := range d.Extra {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		b.WriteString(fmt.Sprintf(" · %s: %s", k, d.Extra[k]))
	}

	for _, section := range digestSections {
		var open []Incident
		for _, inc := range d.Open {
			if inc.Kind == section.kind {
				open = append(open, inc)
			}
		}
		if len(open) == 0 {
			continue
		}
		b.WriteString(fmt.Sprintf("\n%s *%s (%d)*", section.emoji, section.heading, len(open)))
		for _, inc := range open {
			writeOpenIncident(&b, inc, d.GeneratedAt.Sub(inc.OpenedAt))
		}
	}
	if len(skipping) > 0 {
		b.WriteString(fmt.Sprintf("\n:fast_forward: *Skipping (%d)* · %s", len(skipping), skippingByScenario(skipping)))
	}
	if line := id.Line(); line != "" {
		b.WriteString("\n" + line)
	}
	return b.String()
}

// writeOpenIncident is one bullet: the binding, how long it has been open,
// then the failing step and what it found, or every need of a setup incident.
func writeOpenIncident(b *strings.Builder, inc Incident, openFor time.Duration) {
	b.WriteString(fmt.Sprintf("\n• *%s* · open %s · %d runs", inc.Key, humanDuration(openFor), inc.Runs))
	needs := inc.Verdict.Mismatches
	if inc.Kind == KindSetup && len(needs) > 0 {
		for _, need := range needs {
			b.WriteString("\n  - " + need)
		}
		return
	}
	b.WriteString(" · " + stepInCode(inc.Summary, inc.Verdict.Step))
	if inc.WaitingOn != "" {
		b.WriteString(" · waiting on: " + inc.WaitingOn)
	}
}

// stepInCode sets the step that leads a summary in code, so the error name
// stands out from the sentence that explains it.
func stepInCode(summary, step string) string {
	rest, ok := strings.CutPrefix(summary, step+": ")
	if step == "" || !ok {
		return summary
	}
	return "`" + step + "` " + rest
}

// skippingByScenario counts the skipping bindings per scenario, in the order
// the scenarios first appear.
func skippingByScenario(skipping []BindingState) string {
	counts := make(map[string]int, len(skipping))
	var scenarios []string
	for _, st := range skipping {
		if counts[st.Key.Scenario] == 0 {
			scenarios = append(scenarios, st.Key.Scenario)
		}
		counts[st.Key.Scenario]++
	}
	parts := make([]string, 0, len(scenarios))
	for _, name := range scenarios {
		if counts[name] == 1 {
			parts = append(parts, name)
			continue
		}
		parts = append(parts, fmt.Sprintf("%s ×%d", name, counts[name]))
	}
	return strings.Join(parts, " · ")
}
