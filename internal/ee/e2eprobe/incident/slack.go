package incident

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/ee/e2eprobe"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/logger"
)

const slackPostMessageURL = "https://slack.com/api/chat.postMessage"

// SlackOptions configure delivery: an incoming webhook, or chat.postMessage
// when BotToken is set (the token wins and needs Channel). Identity is read at
// send time, since the tenant is only known once the world is provisioned.
type SlackOptions struct {
	WebhookURL string
	BotToken   string
	Channel    string
	Client     *http.Client
	Logger     *logger.Logger
	Identity   func() Identity
}

func SlackNotifier(o SlackOptions) Notifier {
	if o.Client == nil {
		o.Client = &http.Client{Timeout: 5 * time.Second}
	}
	if o.Identity == nil {
		o.Identity = func() Identity { return Identity{} }
	}
	n := &slackNotifier{endpoint: o.WebhookURL, botToken: o.BotToken, channel: o.Channel, client: o.Client, lg: o.Logger, identity: o.Identity}
	if o.BotToken != "" {
		n.endpoint = slackPostMessageURL
	}
	return n
}

type slackNotifier struct {
	endpoint string
	botToken string
	channel  string
	client   *http.Client
	lg       *logger.Logger
	identity func() Identity
}

func (s *slackNotifier) Opened(ctx context.Context, inc Incident, st BindingState) error {
	return s.post(ctx, FormatOpened(inc, st, s.identity()))
}

func (s *slackNotifier) Reminded(ctx context.Context, r Reminder) error {
	return s.post(ctx, FormatReminder(r, s.identity()))
}

func (s *slackNotifier) Resolved(ctx context.Context, inc Incident, st BindingState, closedAt time.Time) error {
	return s.post(ctx, FormatResolved(inc, st, closedAt, s.identity()))
}

func (s *slackNotifier) Digest(ctx context.Context, d Digest) error {
	return s.post(ctx, FormatDigest(d, s.identity()))
}

// post delivers one message; the returned error names the failing step so the
// tracker can retry and the log can say why Slack stayed quiet.
func (s *slackNotifier) post(ctx context.Context, text string) error {
	body := map[string]any{"text": text}
	if s.channel != "" {
		body["channel"] = s.channel
	}
	buf, err := json.Marshal(body)
	if err != nil {
		return s.fail(ctx, "marshal", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, bytes.NewReader(buf))
	if err != nil {
		return s.fail(ctx, "build_request", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if s.botToken != "" {
		req.Header.Set("Authorization", "Bearer "+s.botToken)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		// A transport error names the URL, which for a webhook is the secret.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return s.fail(ctx, "transport", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return s.fail(ctx, "non_2xx", fmt.Errorf("status %d", resp.StatusCode))
	}
	if s.botToken == "" {
		return nil
	}
	// chat.postMessage answers 200 with {"ok":false,"error":...} on a logical failure.
	var ack struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&ack); err != nil {
		return s.fail(ctx, "decode_ack", err)
	}
	if !ack.OK {
		return s.fail(ctx, "slack_api", fmt.Errorf("slack error %q", ack.Error))
	}
	return nil
}

func (s *slackNotifier) fail(ctx context.Context, step string, err error) error {
	s.logErr(ctx, step, err)
	return fmt.Errorf("slack %s: %w", step, err)
}

func (s *slackNotifier) logErr(ctx context.Context, step string, err error) {
	if s.lg == nil {
		return
	}
	s.lg.Error(ctx, "slack delivery failed", "error", err.Error(), "step", step)
}

// Every message follows one grammar: a header naming the severity, the
// binding and where the probe runs; what is wrong, one bullet per line; the
// numbers and ids behind it; and the tenant and environment last.

// severity is how a kind of incident announces itself.
type severity struct {
	emoji string
	word  string
}

func severityOf(kind IncidentKind) severity {
	switch kind {
	case KindInfra:
		return severity{":fire:", "API ERRORS"}
	case KindSetup:
		return severity{":wrench:", "SETUP NEEDED"}
	case KindCoverage:
		return severity{":warning:", "NO COVERAGE"}
	}
	return severity{":rotating_light:", "FAILING"}
}

func recoveredWord(kind IncidentKind) string {
	switch kind {
	case KindSetup:
		return "SETUP COMPLETE"
	case KindCoverage:
		return "RUNNING AGAIN"
	}
	return "RECOVERED"
}

// name is the bold binding, except for the region-wide rollup which has none.
func name(inc Incident) string {
	if inc.Kind == KindInfra {
		return ""
	}
	return fmt.Sprintf("*%s*", inc.Key)
}

// header joins the non-empty parts with the separator every line uses.
func header(parts ...string) string {
	kept := parts[:0]
	for _, p := range parts {
		if p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, " · ")
}

// hiddenAttrs stay in logs but are noise in an alert; tenant and environment
// come from the identity line instead.
var hiddenAttrs = map[string]bool{"run_id": true, "tenant_id": true, "environment_id": true, "step": true}

const maxMismatchLines = 5

func FormatOpened(inc Incident, st BindingState, id Identity) string {
	sev := severityOf(inc.Kind)
	var b strings.Builder
	b.WriteString(header(sev.emoji+" *"+sev.word+"*", name(inc), id.Where()))
	switch inc.Kind {
	case KindInfra:
		b.WriteString("\n• " + inc.Summary)
	case KindCoverage:
		b.WriteString(fmt.Sprintf("\n• skipping for %s: %s", humanDuration(inc.OpenedAt.Sub(st.SkippingSince)), st.Last.Reason))
	default:
		judged := verdict(inc, st.Last)
		writeLines(&b, linesOf(judged))
		b.WriteString("\n" + header(openedMeta(inc, st.FailingSince, judged.Step), formatAttrs(judged.Attrs)))
	}
	if line := id.Line(); line != "" {
		b.WriteString("\n" + line)
	}
	return b.String()
}

// verdict is the run the incident was judged on, else the latest run: state
// written before incidents carried a verdict has only the latter.
func verdict(inc Incident, last e2eprobe.Result) e2eprobe.Result {
	if inc.Verdict.Status != "" {
		return inc.Verdict
	}
	return last
}

// linesOf is what a run found: its mismatches, else its reason.
func linesOf(r e2eprobe.Result) []string {
	if len(r.Mismatches) > 0 {
		return r.Mismatches
	}
	if r.Reason != "" {
		return []string{r.Reason}
	}
	return nil
}

// writeLines adds the lines, capped so one bad hour does not fill the channel.
func writeLines(b *strings.Builder, lines []string) {
	for i, line := range lines {
		if i == maxMismatchLines {
			b.WriteString(fmt.Sprintf("\n• +%d more", len(lines)-maxMismatchLines))
			break
		}
		b.WriteString("\n• " + line)
	}
}

// openedMeta is the numbers behind a failure, or for a setup need how it will
// be repeated: never as a reminder, only in the digest.
func openedMeta(inc Incident, failingSince time.Time, step string) string {
	if inc.Kind == KindSetup {
		return fmt.Sprintf("since %s · listed in the daily digest until fixed", inc.OpenedAt.UTC().Format(time.RFC3339))
	}
	meta := fmt.Sprintf("failing for %s (%d runs)", humanDuration(inc.OpenedAt.Sub(failingSince)), inc.Runs)
	if step != "" {
		meta += fmt.Sprintf(" · step `%s`", step)
	}
	return meta
}

// FormatReminder lists every open incident the reminder carries with how long
// each has been open as of the moment it is sent.
func FormatReminder(r Reminder, id Identity) string {
	noun := "incidents"
	if len(r.Incidents) == 1 {
		noun = "incident"
	}
	var b strings.Builder
	b.WriteString(header(":hourglass_flowing_sand: *STILL OPEN*", id.Where(), fmt.Sprintf("%d %s", len(r.Incidents), noun)))
	for _, inc := range r.Incidents {
		who := strings.TrimSpace(severityOf(inc.Kind).word + " " + name(inc))
		b.WriteString("\n• " + header(who, fmt.Sprintf("open %s (%d runs)", humanDuration(r.At.Sub(inc.OpenedAt)), inc.Runs), inc.Summary))
	}
	if line := id.Line(); line != "" {
		b.WriteString("\n" + line)
	}
	return b.String()
}

func FormatResolved(inc Incident, _ BindingState, closedAt time.Time, id Identity) string {
	what := name(inc)
	if inc.Kind == KindInfra {
		what = severityOf(inc.Kind).word
	}
	out := header(":white_check_mark: *"+recoveredWord(inc.Kind)+"*", what, id.Where(), "after "+humanDuration(closedAt.Sub(inc.OpenedAt)))
	if line := id.Line(); line != "" {
		out += "\n" + line
	}
	return out
}

func formatAttrs(attrs map[string]string) string {
	keys := make([]string, 0, len(attrs))
	for k := range attrs {
		if !hiddenAttrs[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+attrs[k])
	}
	return strings.Join(parts, " · ")
}

// humanDuration reads as people say it: seconds under a minute, minutes under
// an hour, else hours and minutes.
func humanDuration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return d.Round(time.Second).String()
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Round(time.Minute).Minutes()))
	}
	d = d.Round(time.Minute)
	return fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
}
