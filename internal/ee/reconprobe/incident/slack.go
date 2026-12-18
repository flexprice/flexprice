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
	"github.com/shopspring/decimal"
)

const (
	slackPostMessageURL = "https://slack.com/api/chat.postMessage"
	maxTraceEntities    = 3
	runbookURL          = "https://github.com/flexprice/flexprice/blob/develop/docs/runbooks/reconprobe.md"

	colorCritical = "#E01E5A"
	colorWarning  = "#ECB22E"
	colorResolved = "#2EB67D"
	colorDigest   = "#1D9BD1"

	// Slack Block Kit text limits.
	maxHeaderChars  = 150
	maxSectionChars = 3000
)

// SlackMessage is one Block Kit alert payload.
type SlackMessage struct {
	Text        string            `json:"text"`
	Channel     string            `json:"channel,omitempty"`
	Blocks      []slackBlock      `json:"blocks,omitempty"`
	Attachments []slackAttachment `json:"attachments,omitempty"`
}

type slackAttachment struct {
	Color  string       `json:"color"`
	Blocks []slackBlock `json:"blocks"`
}

type slackBlock struct {
	Type     string      `json:"type"`
	Text     *slackText  `json:"text,omitempty"`
	Fields   []slackText `json:"fields,omitempty"`
	Elements []slackText `json:"elements,omitempty"`
}

type slackText struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// SlackNotifier posts alerts via webhook or bot.
type SlackNotifier struct {
	endpoint string
	botToken string
	channel  string
	client   *http.Client
	log      *slog.Logger
}

// NewSlackNotifier builds a webhook or bot notifier.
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

// post strips *url.Error to hide webhook secrets.
func (s *SlackNotifier) post(ctx context.Context, msg SlackMessage) error {
	if s.endpoint == "" {
		return errors.New("slack: endpoint not configured")
	}
	// Webhooks reject channel overrides.
	if s.channel != "" && s.botToken != "" {
		msg.Channel = s.channel
	}
	buf, err := json.Marshal(msg)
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

// FormatIncident renders the card, IDs only.
func FormatIncident(g IncidentGroup) SlackMessage {
	verdict := strings.ToUpper(string(g.Verdict))
	affected := affectedSummary(g)

	emoji := ":rotating_light:"
	color := colorCritical
	if g.Severity == core.SeverityWarning {
		emoji = ":warning:"
		color = colorWarning
	}

	headline := fmt.Sprintf("%s: %s %s · %s", g.Key.CheckName, g.Key.FailedHop, verdictPhrase(g.Verdict), affected)
	tag := "RECON " + verdict
	if g.IsReminder {
		emoji = ":hourglass_flowing_sand:"
		tag = "RECON REMINDER · " + verdict
		headline = "Still open: " + headline
	}

	fields := []slackText{
		mrkdwn(fmt.Sprintf("*Check*\n`%s` · %s", escape(g.Key.CheckName), verdict)),
		mrkdwn(fmt.Sprintf("*Broken hop*\n`%s`", escape(g.Key.FailedHop))),
		mrkdwn(fmt.Sprintf("*Tenant / env*\n`%s` / `%s`", escape(g.Key.TenantID), escape(g.Key.EnvironmentID))),
	}
	if impact := incidentImpact(g); impact != "" {
		fields = append(fields, mrkdwn("*Impact*\n"+impact))
	}

	body := []slackBlock{{Type: "section", Fields: fields}, divider()}

	limit := min(len(g.Findings), maxTraceEntities)
	for _, f := range g.Findings[:limit] {
		body = append(body, section(findingTrace(f)))
	}

	footer := []string{}
	if g.AffectedCount > limit {
		footer = append(footer, fmt.Sprintf("+%d more with the same broken hop", g.AffectedCount-limit))
	}
	if !g.OldestFirstSeen.IsZero() {
		footer = append(footer, "first seen "+g.OldestFirstSeen.UTC().Format("2006-01-02 15:04Z"))
	}
	footer = append(footer, fmt.Sprintf("<%s|Runbook>", runbookURL))
	body = append(body, contextBlock(strings.Join(footer, " · ")))

	return SlackMessage{
		Text: fmt.Sprintf("%s [%s] %s | tenant=%s (%s) | failed_hop=%s | %s",
			emoji, tag, g.Key.CheckName, g.Key.TenantID, g.Key.EnvironmentID, g.Key.FailedHop, affected),
		Blocks:      []slackBlock{header(emoji + " " + headline)},
		Attachments: []slackAttachment{{Color: color, Blocks: body}},
	}
}

func incidentImpact(g IncidentGroup) string {
	var parts []string
	if g.Verdict == core.VerdictDrift {
		parts = append(parts, worstOvershoot(g))
	} else {
		parts = append(parts, lagAndValue(g)...)
	}
	if g.IsReminder && !g.OldestFirstSeen.IsZero() && !g.Now.IsZero() {
		parts = append(parts, "open "+humanDuration(g.Now.Sub(g.OldestFirstSeen)))
	}
	return strings.Join(parts, " · ")
}

func lagAndValue(g IncidentGroup) []string {
	var parts []string
	if g.MaxLagMs != nil {
		parts = append(parts, "max lag "+formatLagMs(*g.MaxLagMs))
	}
	if g.WorstValue != nil {
		parts = append(parts, "worst value "+withCurrency(g.WorstValue.StringFixed(2), g.WorstValueCurrency, g.Currency))
	}
	return parts
}

// worstOvershoot shows the largest overshoot past its threshold.
func worstOvershoot(g IncidentGroup) string {
	var worst *core.Finding
	for i := range g.Findings {
		f := &g.Findings[i]
		if f.DriftValue == nil {
			continue
		}
		if worst == nil || f.DriftValue.GreaterThan(*worst.DriftValue) {
			worst = f
		}
	}
	if worst == nil {
		if g.WorstDrift == nil {
			return ""
		}
		return "overshoot " + withCurrency(g.WorstDrift.StringFixed(2), g.WorstDriftCurrency, g.Currency)
	}

	out := "overshoot " + withCurrency(worst.DriftValue.StringFixed(2), worst.Currency, g.Currency)
	if worst.ExpectedValue == nil || worst.ExpectedValue.IsZero() {
		return out
	}
	pct := worst.DriftValue.Div(worst.ExpectedValue.Abs()).Mul(decimal.NewFromInt(100))
	return fmt.Sprintf("%s (%s%% past %s)", out, pct.StringFixed(0), worst.ExpectedValue.StringFixed(2))
}

// affectedSummary counts distinct entities, then findings.
func affectedSummary(g IncidentGroup) string {
	entityType := firstEntityType(g.Findings)
	if len(g.Findings) != g.AffectedCount {
		return pluralEntity(g.AffectedCount, entityType)
	}

	distinct := make(map[string]struct{}, len(g.Findings))
	for _, f := range g.Findings {
		distinct[f.EntityID] = struct{}{}
	}
	entities := pluralEntity(len(distinct), entityType)
	if len(distinct) == g.AffectedCount {
		return entities
	}
	return fmt.Sprintf("%s, %d findings", entities, g.AffectedCount)
}

func verdictPhrase(v core.Verdict) string {
	switch v {
	case core.VerdictMissed:
		return "missing"
	case core.VerdictLate:
		return "late"
	case core.VerdictDrift:
		return "fired past threshold"
	default:
		return string(v)
	}
}

func findingTrace(f core.Finding) string {
	var b strings.Builder

	fmt.Fprintf(&b, "*%s* `%s`", escape(f.EntityType), escape(f.EntityID))
	if f.CustomerID != "" {
		fmt.Fprintf(&b, " · customer `%s`", escape(f.CustomerID))
	}
	if f.ActualValue != nil && f.ExpectedValue != nil {
		fmt.Fprintf(&b, " · actual %s vs expected %s", f.ActualValue.StringFixed(2), f.ExpectedValue.StringFixed(2))
		if f.DriftValue != nil {
			fmt.Fprintf(&b, " (overshoot %s)", f.DriftValue.StringFixed(2))
		}
	}

	chain := make([]string, 0, len(f.Hops))
	for _, h := range f.Hops {
		hop := hopEmoji(h.Status) + " " + escape(h.Name)
		if h.Status != core.HopOK {
			hop = hopEmoji(h.Status) + " *" + escape(h.Name) + "*"
		}
		if h.LagMs != nil {
			hop += " +" + formatLagMs(*h.LagMs)
		}
		chain = append(chain, hop)
	}
	if len(chain) > 0 {
		b.WriteString("\n" + strings.Join(chain, "  →  "))
	}

	for _, h := range f.Hops {
		if h.Status == core.HopOK {
			continue
		}
		fmt.Fprintf(&b, "\n↳ `%s` %s", escape(h.Name), h.Status)
		if h.ObservedAt != nil {
			fmt.Fprintf(&b, " · %s", h.ObservedAt.UTC().Format("2006-01-02 15:04:05Z"))
		}
		if h.RefID != "" {
			fmt.Fprintf(&b, " · ref `%s`", escape(h.RefID))
		}
		if h.Detail != "" {
			fmt.Fprintf(&b, " · %s", escape(h.Detail))
		}
	}
	return b.String()
}

// FormatResolved renders the green recovery card.
func FormatResolved(g ResolvedGroup) SlackMessage {
	dur := "0s"
	if !g.FirstSeenAt.IsZero() && !g.ResolvedAt.IsZero() && g.ResolvedAt.After(g.FirstSeenAt) {
		dur = humanDuration(g.ResolvedAt.Sub(g.FirstSeenAt))
	}
	recovered := pluralEntity(g.ResolvedCount, firstEntityType(g.Findings))

	return SlackMessage{
		Text: fmt.Sprintf(":white_check_mark: [RECON RESOLVED] %s | tenant=%s (%s) | failed_hop=%s | %s recovered after %s",
			g.Key.CheckName, g.Key.TenantID, g.Key.EnvironmentID, g.Key.FailedHop, recovered, dur),
		Blocks: []slackBlock{header(fmt.Sprintf(":white_check_mark: Resolved: %s %s for %s", g.Key.CheckName, g.Key.FailedHop, recovered))},
		Attachments: []slackAttachment{{Color: colorResolved, Blocks: []slackBlock{
			{Type: "section", Fields: []slackText{
				mrkdwn(fmt.Sprintf("*Check*\n`%s`", escape(g.Key.CheckName))),
				mrkdwn(fmt.Sprintf("*Broken hop*\n`%s`", escape(g.Key.FailedHop))),
				mrkdwn(fmt.Sprintf("*Tenant / env*\n`%s` / `%s`", escape(g.Key.TenantID), escape(g.Key.EnvironmentID))),
				mrkdwn("*Open for*\n" + dur),
			}},
		}}},
	}
}

// FormatInfraError renders the repeated-failure card.
func FormatInfraError(a InfraAlert) SlackMessage {
	title := fmt.Sprintf("%s failed %d consecutive runs", a.CheckName, a.ConsecutiveErrors)
	errText := strings.ReplaceAll(escape(a.Error), "```", "'''")

	return SlackMessage{
		Text:   ":warning: [RECON INFRA] " + title,
		Blocks: []slackBlock{header(":warning: " + title)},
		Attachments: []slackAttachment{{Color: colorWarning, Blocks: []slackBlock{
			section("*Error*\n```" + errText + "```"),
			contextBlock(fmt.Sprintf("Source or store failure, not a billing finding · <%s|Runbook>", runbookURL)),
		}}},
	}
}

// FormatDigest renders the daily digest card.
func FormatDigest(d core.DigestStats) SlackMessage {
	window := fmt.Sprintf("%s → %s",
		d.WindowStart.UTC().Format("2006-01-02 15:04Z"),
		d.WindowEnd.UTC().Format("2006-01-02 15:04Z"),
	)

	fields := []slackText{
		mrkdwn(fmt.Sprintf("*Runs*\n%d (%d failed)", d.TotalRuns, d.FailedRuns)),
		mrkdwn(fmt.Sprintf("*Evaluations*\n%d", d.TotalEvaluations)),
		mrkdwn(fmt.Sprintf("*Open findings*\n%d", d.OpenFindings)),
		mrkdwn(fmt.Sprintf("*Resolved (24h)*\n%d", d.ResolvedInWindow)),
	}
	if d.P50LagMs != nil && d.P95LagMs != nil {
		fields = append(fields, mrkdwn(fmt.Sprintf("*Lag p50 / p95*\n%s / %s", formatLagMs(*d.P50LagMs), formatLagMs(*d.P95LagMs))))
	}
	if d.WorstDrift != nil {
		fields = append(fields, mrkdwn("*Worst overshoot*\n"+withCurrency(d.WorstDrift.StringFixed(2), d.WorstDriftCurrency, "")))
	}

	body := []slackBlock{{Type: "section", Fields: fields}}
	if len(d.ByCheck) > 0 {
		var lines []string
		for _, cs := range d.ByCheck {
			lines = append(lines, fmt.Sprintf("• `%s` %d runs (%d failed) · %d evals · %d open · %d resolved",
				escape(cs.CheckName), cs.Runs, cs.FailedRuns, cs.Evaluations, cs.OpenFindings, cs.ResolvedInWindow))
		}
		body = append(body, divider(), section(strings.Join(lines, "\n")))
	}
	body = append(body, contextBlock(window))

	return SlackMessage{
		Text:        fmt.Sprintf(":bar_chart: [RECON DAILY DIGEST] %s · %d open findings", window, d.OpenFindings),
		Blocks:      []slackBlock{header(":bar_chart: Recon daily digest")},
		Attachments: []slackAttachment{{Color: colorDigest, Blocks: body}},
	}
}

func header(text string) slackBlock {
	return slackBlock{Type: "header", Text: &slackText{Type: "plain_text", Text: truncate(text, maxHeaderChars)}}
}

func section(text string) slackBlock {
	t := mrkdwn(truncate(text, maxSectionChars))
	return slackBlock{Type: "section", Text: &t}
}

func contextBlock(text string) slackBlock {
	return slackBlock{Type: "context", Elements: []slackText{mrkdwn(text)}}
}

func divider() slackBlock {
	return slackBlock{Type: "divider"}
}

func mrkdwn(text string) slackText {
	return slackText{Type: "mrkdwn", Text: text}
}

var mrkdwnEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

// escape stops text forming Slack links.
func escape(s string) string {
	return mrkdwnEscaper.Replace(s)
}

func truncate(s string, maxChars int) string {
	runes := []rune(s)
	if len(runes) <= maxChars {
		return s
	}
	return string(runes[:maxChars-1]) + "…"
}

func firstEntityType(findings []core.Finding) string {
	if len(findings) == 0 || findings[0].EntityType == "" {
		return "entity"
	}
	return findings[0].EntityType
}

func pluralEntity(count int, entityType string) string {
	if count == 1 {
		return "1 " + entityType
	}
	if entityType == "entity" {
		return fmt.Sprintf("%d entities", count)
	}
	return fmt.Sprintf("%d %ss", count, entityType)
}

func withCurrency(amount, currency, fallback string) string {
	if currency == "" {
		currency = fallback
	}
	if currency == "" {
		return amount
	}
	return amount + " " + currency
}

func hopEmoji(st core.HopStatus) string {
	switch st {
	case core.HopOK:
		return ":white_check_mark:"
	case core.HopLate:
		return ":stopwatch:"
	case core.HopMissing:
		return ":x:"
	case core.HopFailed:
		return ":x:"
	case core.HopSkipped:
		return ":heavy_minus_sign:"
	default:
		return ":grey_question:"
	}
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
