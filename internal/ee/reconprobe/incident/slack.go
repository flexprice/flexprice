package incident

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/ee/reconprobe/core"
)

const (
	slackPostMessageURL = "https://slack.com/api/chat.postMessage"
	maxTraceEntities    = 3
)

// SlackNotifier delivers grouped reconciliation alerts to an incoming Slack webhook
// or via chat.postMessage when a bot token is set (the bot token takes precedence
// and requires a channel). Mirrors internal/ee/e2eprobe/incident/slack.go.
type SlackNotifier struct {
	endpoint string
	botToken string
	channel  string
	client   *http.Client
	log      *slog.Logger
}

// NewSlackNotifier creates a SlackNotifier. If neither webhookURL nor botToken is set,
// callers should use NopNotifier instead.
func NewSlackNotifier(webhookURL, botToken, channel string, client *http.Client, lg *slog.Logger) *SlackNotifier {
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	if lg == nil {
		lg = slog.Default()
	}
	endpoint := webhookURL
	if botToken != "" {
		endpoint = slackPostMessageURL
	}
	return &SlackNotifier{
		endpoint: endpoint,
		botToken: botToken,
		channel:  channel,
		client:   client,
		log:      lg,
	}
}

func (s *SlackNotifier) NotifyIncident(ctx context.Context, group IncidentGroup) error {
	return s.post(ctx, FormatIncident(group))
}

func (s *SlackNotifier) NotifyResolved(ctx context.Context, group ResolvedGroup) error {
	return s.post(ctx, FormatResolved(group))
}

func (s *SlackNotifier) NotifyInfraError(ctx context.Context, alert InfraAlert) error {
	return s.post(ctx, FormatInfraError(alert))
}

func (s *SlackNotifier) NotifyDigest(ctx context.Context, stats core.DigestStats) error {
	return s.post(ctx, FormatDigest(stats))
}

// post delivers one message; transport errors strip *url.Error so webhook URL
// secrets are never leaked into logs or wrapped error strings.
func (s *SlackNotifier) post(ctx context.Context, text string) error {
	if s.endpoint == "" {
		return errors.New("slack: endpoint not configured")
	}
	body := map[string]any{"text": text}
	// A channel override is only meaningful for chat.postMessage (bot token). An
	// incoming webhook is bound to its own channel and Slack answers 404
	// (channel_not_found) when the payload names a channel it does not accept.
	if s.channel != "" && s.botToken != "" {
		body["channel"] = s.channel
	}
	buf, err := json.Marshal(body)
	if err != nil {
		return s.fail("marshal", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, bytes.NewReader(buf))
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return s.fail("build_request", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if s.botToken != "" {
		req.Header.Set("Authorization", "Bearer "+s.botToken)
	}

	resp, err := s.client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return s.fail("transport", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return s.fail("non_2xx", fmt.Errorf("status %d", resp.StatusCode))
	}
	if s.botToken == "" {
		return nil
	}

	var ack struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&ack); err != nil {
		return s.fail("decode_ack", err)
	}
	if !ack.OK {
		return s.fail("slack_api", fmt.Errorf("slack error %q", ack.Error))
	}
	return nil
}

func (s *SlackNotifier) fail(step string, err error) error {
	if s.log != nil {
		s.log.Error("slack delivery failed", "step", step, "error", err.Error())
	}
	return fmt.Errorf("slack %s: %w", step, err)
}

// FormatIncident renders the grouped Slack alert layout from ERD §6 using
// opaque IDs and numbers only (zero customer PII).
func FormatIncident(g IncidentGroup) string {
	var b strings.Builder

	emoji := ":rotating_light:"
	tag := fmt.Sprintf("[RECON %s]", strings.ToUpper(string(g.Verdict)))
	if g.IsReminder {
		emoji = ":hourglass_flowing_sand:"
		tag = fmt.Sprintf("[RECON REMINDER · %s]", strings.ToUpper(string(g.Verdict)))
	} else if g.Severity == core.SeverityWarning {
		emoji = ":warning:"
	}

	fmt.Fprintf(&b, "%s %s %s | tenant=%s (%s) | failed_hop=%s",
		emoji, tag, g.Key.CheckName, g.Key.TenantID, g.Key.EnvironmentID, g.Key.FailedHop)

	// Summary stats line.
	var statsParts []string
	statsParts = append(statsParts, fmt.Sprintf("Affected entities: %d", g.AffectedCount))
	if g.MaxLagMs != nil {
		statsParts = append(statsParts, fmt.Sprintf("Max lag: %s", formatLagMs(*g.MaxLagMs)))
	}
	if g.WorstValue != nil {
		valStr := g.WorstValue.StringFixed(2)
		curr := g.WorstValueCurrency
		if curr == "" {
			curr = g.Currency
		}
		if curr != "" {
			valStr += " " + curr
		}
		statsParts = append(statsParts, fmt.Sprintf("Worst value: %s", valStr))
	} else if g.WorstDrift != nil {
		driftStr := g.WorstDrift.StringFixed(2)
		curr := g.WorstDriftCurrency
		if curr == "" {
			curr = g.Currency
		}
		if curr != "" {
			driftStr += " " + curr
		}
		statsParts = append(statsParts, fmt.Sprintf("Worst overshoot: %s", driftStr))
	}
	if g.IsReminder && !g.OldestFirstSeen.IsZero() && !g.Now.IsZero() {
		statsParts = append(statsParts, fmt.Sprintf("Open for: %s", humanDuration(g.Now.Sub(g.OldestFirstSeen))))
	}
	fmt.Fprintf(&b, "\n%s", strings.Join(statsParts, "  |  "))

	// Top 3 hop-by-hop entity traces.
	limit := min(len(g.Findings), maxTraceEntities)
	for i := 0; i < limit; i++ {
		f := g.Findings[i]
		fmt.Fprintf(&b, "\n\n%d) %s=%s", i+1, f.EntityType, f.EntityID)
		if f.CustomerID != "" {
			fmt.Fprintf(&b, " (customer=%s)", f.CustomerID)
		}
		if f.ActualValue != nil && f.ExpectedValue != nil {
			fmt.Fprintf(&b, " [actual=%s expected=%s", f.ActualValue.StringFixed(2), f.ExpectedValue.StringFixed(2))
			if f.DriftValue != nil {
				fmt.Fprintf(&b, " overshoot=%s", f.DriftValue.StringFixed(2))
			}
			b.WriteString("]")
		}

		maxNameLen := 0
		for _, h := range f.Hops {
			if len(h.Name) > maxNameLen {
				maxNameLen = len(h.Name)
			}
		}
		for _, h := range f.Hops {
			b.WriteString("\n   • ")
			b.WriteString(padRight(h.Name, maxNameLen))
			b.WriteString(" ")
			b.WriteString(hopBadge(h.Status))
			if h.ObservedAt != nil {
				fmt.Fprintf(&b, " %s", h.ObservedAt.UTC().Format("15:04:05Z"))
			}
			if h.LagMs != nil {
				fmt.Fprintf(&b, " +%s", formatLagMs(*h.LagMs))
			}
			if h.RefID != "" {
				fmt.Fprintf(&b, " ref=%s", h.RefID)
			}
			if h.Detail != "" {
				fmt.Fprintf(&b, " %s", h.Detail)
			}
		}
	}

	if g.AffectedCount > limit {
		fmt.Fprintf(&b, "\n\n… and %d more affected entities", g.AffectedCount-limit)
	}

	return b.String()
}

// FormatResolved renders the green recovery summary for a resolved incident group.
func FormatResolved(g ResolvedGroup) string {
	dur := "0s"
	if !g.FirstSeenAt.IsZero() && !g.ResolvedAt.IsZero() && g.ResolvedAt.After(g.FirstSeenAt) {
		dur = humanDuration(g.ResolvedAt.Sub(g.FirstSeenAt))
	}
	return fmt.Sprintf(":white_check_mark: [RECON RESOLVED] %s | tenant=%s (%s) | failed_hop=%s\nRecovered %d affected entities after %s",
		g.Key.CheckName, g.Key.TenantID, g.Key.EnvironmentID, g.Key.FailedHop, g.ResolvedCount, dur)
}

// FormatInfraError renders a [RECON INFRA] warning when a check fails repeatedly.
func FormatInfraError(a InfraAlert) string {
	return fmt.Sprintf(":warning: [RECON INFRA] %s failed %d consecutive runs\nError: %s",
		a.CheckName, a.ConsecutiveErrors, a.Error)
}

// FormatDigest renders the daily 24h reconciliation digest.
func FormatDigest(d core.DigestStats) string {
	var b strings.Builder
	fmt.Fprintf(&b, ":bar_chart: [RECON DAILY DIGEST] %s → %s",
		d.WindowStart.UTC().Format("2006-01-02 15:04Z"),
		d.WindowEnd.UTC().Format("2006-01-02 15:04Z"),
	)
	fmt.Fprintf(&b, "\nRuns: %d (failed: %d)  |  Evaluations: %d  |  Open findings: %d  |  Resolved (24h): %d",
		d.TotalRuns, d.FailedRuns, d.TotalEvaluations, d.OpenFindings, d.ResolvedInWindow)

	var lagParts []string
	if d.P50LagMs != nil {
		lagParts = append(lagParts, "p50 lag: "+formatLagMs(*d.P50LagMs))
	}
	if d.P95LagMs != nil {
		lagParts = append(lagParts, "p95 lag: "+formatLagMs(*d.P95LagMs))
	}
	if d.WorstDrift != nil {
		drift := d.WorstDrift.StringFixed(2)
		if d.WorstDriftCurrency != "" {
			drift += " " + d.WorstDriftCurrency
		}
		lagParts = append(lagParts, "worst overshoot: "+drift)
	}
	if len(lagParts) > 0 {
		fmt.Fprintf(&b, "\n%s", strings.Join(lagParts, "  |  "))
	}

	for _, cs := range d.ByCheck {
		fmt.Fprintf(&b, "\n• %s: %d runs (%d failed), %d evals, %d open, %d resolved",
			cs.CheckName, cs.Runs, cs.FailedRuns, cs.Evaluations, cs.OpenFindings, cs.ResolvedInWindow)
	}
	return b.String()
}

func hopBadge(st core.HopStatus) string {
	switch st {
	case core.HopOK:
		return "✓"
	case core.HopLate:
		return "⏱ LATE"
	case core.HopMissing:
		return "✗ MISSING"
	case core.HopFailed:
		return "✗ FAILED"
	case core.HopSkipped:
		return "– SKIPPED"
	default:
		return string(st)
	}
}

func padRight(s string, width int) string {
	if len(s) >= width {
		return s
	}
	return s + strings.Repeat(" ", width-len(s))
}

func formatLagMs(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	d := time.Duration(ms) * time.Millisecond
	if d < time.Second {
		return fmt.Sprintf("%dms", ms)
	}
	return humanDuration(d)
}

func humanDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d < time.Minute {
		return d.Round(time.Second).String()
	}
	if d < time.Hour {
		mins := int(d / time.Minute)
		secs := int((d % time.Minute) / time.Second)
		if secs == 0 {
			return fmt.Sprintf("%dm", mins)
		}
		return fmt.Sprintf("%dm %ds", mins, secs)
	}
	hrs := int(d / time.Hour)
	mins := int((d % time.Hour) / time.Minute)
	if mins == 0 {
		return fmt.Sprintf("%dh", hrs)
	}
	return fmt.Sprintf("%dh %dm", hrs, mins)
}
