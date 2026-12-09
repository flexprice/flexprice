package incident

import (
	"fmt"
	"sort"
	"strings"
)

// digestSections is the order the digest lists open incidents in, most urgent first.
var digestSections = []struct {
	kind    IncidentKind
	heading string
}{
	{KindFailure, "Failing"},
	{KindInfra, "API errors"},
	{KindSetup, "Setup needed"},
	{KindCoverage, "No coverage"},
}

// FormatDigest renders the startup report and the periodic summary for Slack
// and the log: totals, open incidents by severity, skipping bindings with
// their reasons. Setup and coverage incidents appear nowhere else, so it
// names every outstanding need.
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
		b.WriteString(fmt.Sprintf("\n%s (%d)", section.heading, len(open)))
		for _, inc := range open {
			b.WriteString(fmt.Sprintf("\n• %s · open %s · %d runs", inc.Key, humanDuration(d.GeneratedAt.Sub(inc.OpenedAt)), inc.Runs))
			needs := inc.Verdict.Mismatches
			if inc.Kind != KindSetup || len(needs) == 0 {
				b.WriteString(" · " + inc.Summary)
				if inc.WaitingOn != "" {
					b.WriteString(" · waiting on: " + inc.WaitingOn)
				}
				continue
			}
			for _, need := range needs {
				b.WriteString("\n  - " + need)
			}
		}
	}
	b.WriteString(fmt.Sprintf("\nSkipping (%d)", len(skipping)))
	for _, st := range skipping {
		b.WriteString(fmt.Sprintf("\n• %s · %s · %s", st.Key, humanDuration(d.GeneratedAt.Sub(st.SkippingSince)), st.Last.Reason))
	}
	if line := id.Line(); line != "" {
		b.WriteString("\n" + line)
	}
	return b.String()
}
