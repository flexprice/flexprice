//go:build agenteval

package replytriage

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/ee/agents/providers"
	"github.com/flexprice/flexprice/internal/ee/agents/providers/chat"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

// Run against the real model:
//
//	FLEXPRICE_OPENROUTER_API_KEY=... REPLY_TRIAGE_EVAL_MODEL=... go test -tags=agenteval -run TestEval -v ./internal/ee/agents/services/suggestion/replytriage/
//
// Optional: REPLY_TRIAGE_EVAL_CASES (comma-separated case names).

// evalClient adds up what the runs cost.
type evalClient struct {
	providers.Client
	cost float64
}

func (c *evalClient) Complete(ctx context.Context, req *chat.Request) (*chat.Response, error) {
	resp, err := c.Client.Complete(ctx, req)
	if err == nil && resp.Usage != nil {
		c.cost += resp.Usage.CostUSD
	}
	return resp, err
}

// misses lists how the reading departs from the case's expectations; none means it passes.
func (c *evalCase) misses(intent string, date *string, tranches int) []string {
	var out []string
	if !lo.Contains(lo.Map(c.Intents, func(i types.ReplyTriageIntent, _ int) string { return string(i) }), intent) {
		out = append(out, "intent "+intent)
	}
	if len(c.Dates) > 0 && !lo.Contains(c.Dates, lo.FromPtrOr(date, "none")) {
		out = append(out, "date "+lo.FromPtrOr(date, "none"))
	}
	if c.Tranches != nil && *c.Tranches != tranches {
		out = append(out, "tranches")
	}
	return out
}

func TestEval(t *testing.T) {
	key, model := os.Getenv("FLEXPRICE_OPENROUTER_API_KEY"), os.Getenv("REPLY_TRIAGE_EVAL_MODEL")
	if key == "" || model == "" {
		t.Skip("set FLEXPRICE_OPENROUTER_API_KEY and REPLY_TRIAGE_EVAL_MODEL")
	}
	set := loadEvalSet(t)
	cfg := &config.Configuration{
		OpenRouter:  config.OpenRouterConfig{APIKey: key, ZDR: os.Getenv("FLEXPRICE_OPENROUTER_ZDR") == "true", TimeoutSeconds: 90},
		ReplyTriage: config.ReplyTriageConfig{Model: model, TimeoutSeconds: 120},
	}
	log := logger.NewNoopLogger()
	inner, err := providers.NewClient(cfg, log)
	require.NoError(t, err)
	client := &evalClient{Client: inner}
	svc := NewReplyTriageSuggestionService(client, cfg, log)
	ctx := testutil.SetupContext()
	only := lo.Filter(strings.Split(os.Getenv("REPLY_TRIAGE_EVAL_CASES"), ","), func(s string, _ int) bool { return s != "" })

	passed, run := 0, 0
	for _, tc := range set.Cases {
		if len(only) > 0 && !lo.Contains(only, tc.Name) {
			continue
		}
		run++
		got, err := svc.Suggest(ctx, tc.request(set.Today))
		if err != nil {
			t.Errorf("%-32s ERROR %v", tc.Name, err)
			continue
		}
		r := got[0].ReplyTriage
		misses := tc.misses(string(r.Payload.Intent), r.Payload.Extracted.PromisedDate, len(r.Payload.Extracted.Tranches))
		if len(misses) > 0 {
			t.Errorf("%-32s FAIL %s (confidence %d)", tc.Name, strings.Join(misses, ", "), r.Confidence)
			continue
		}
		passed++
		t.Logf("%-32s PASS intent=%s date=%s confidence=%d", tc.Name, r.Payload.Intent, lo.FromPtrOr(r.Payload.Extracted.PromisedDate, "none"), r.Confidence)
	}
	t.Logf("model=%s passed=%d/%d cost_usd=%.4f", model, passed, run, client.cost)
}
