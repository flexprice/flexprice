//go:build agenteval

package customer

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/ee/agents/providers/openrouter"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

// Run against the real model:
//
//	FLEXPRICE_OPENROUTER_API_KEY=... CUSTOMER_MATCH_EVAL_MODEL=... go test -tags=agenteval -run TestEval -v ./internal/ee/agents/services/suggestion/customer/
//
// Optional: CUSTOMER_MATCH_EVAL_CASES (comma-separated case names), CUSTOMER_MATCH_EVAL_PAUSE (e.g. 20s, for rate-limited free models).
type evalSet struct {
	Customers []*CustomerRecord `json:"customers"`
	Cases     []struct {
		Name       string                  `json:"name"`
		Subject    types.SuggestionSubject `json:"subject"`
		Item       CustomerQuery           `json:"item"`
		Best       *string                 `json:"best"`
		Acceptable []string                `json:"acceptable"`
	} `json:"cases"`
}

type evalDirectory struct{ customers []*CustomerRecord }

// Resolve keeps a name exactly one customer has after lowercasing and dropping punctuation and legal suffixes,
// as the contract directory does.
func (d *evalDirectory) Resolve(_ context.Context, names []string) (map[string]*CustomerRecord, error) {
	out := map[string]*CustomerRecord{}
	for _, name := range names {
		found := lo.Filter(d.customers, func(c *CustomerRecord, _ int) bool { return d.normalize(c.Name) == d.normalize(name) })
		if len(found) == 1 {
			out[name] = found[0]
		}
	}
	return out, nil
}

func (d *evalDirectory) normalize(name string) string {
	words := strings.FieldsFunc(strings.ToLower(strings.ReplaceAll(name, ".", "")), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	for len(words) > 1 && lo.Contains([]string{"inc", "llc", "ltd", "limited", "corp", "corporation", "co", "gmbh", "pvt", "private", "sa", "ag", "bv", "as"}, words[len(words)-1]) {
		words = words[:len(words)-1]
	}
	return strings.Join(words, " ")
}

// evalClient adds up what the runs cost.
type evalClient struct {
	openrouter.OpenRouterClient
	cost float64
}

func (c *evalClient) Complete(ctx context.Context, req *openrouter.Request) (*openrouter.Response, error) {
	resp, err := c.OpenRouterClient.Complete(ctx, req)
	if err == nil && resp.Usage != nil {
		c.cost += resp.Usage.CostUSD
	}
	return resp, err
}

func (d *evalDirectory) SearchByName(_ context.Context, query string, limit int) ([]*CustomerRecord, error) {
	return d.filter(limit, func(c *CustomerRecord) bool {
		return strings.Contains(strings.ToLower(c.Name), strings.ToLower(query))
	}), nil
}

func (d *evalDirectory) SearchByEmail(_ context.Context, value string, limit int) ([]*CustomerRecord, error) {
	value = strings.ToLower(strings.TrimPrefix(value, "@"))
	if strings.Contains(value, "@") {
		return d.filter(limit, func(c *CustomerRecord) bool { return strings.EqualFold(c.Email, value) }), nil
	}
	if lo.Contains([]string{"gmail.com", "outlook.com", "yahoo.com", "hotmail.com"}, value) {
		return nil, ierr.NewError("free mail domain").WithHint("Search a company domain, not a free mail provider").Mark(ierr.ErrValidation)
	}
	return d.filter(limit, func(c *CustomerRecord) bool { return strings.HasSuffix(strings.ToLower(c.Email), "@"+value) }), nil
}

func (d *evalDirectory) Get(_ context.Context, id string) (*CustomerRecord, error) {
	for _, c := range d.customers {
		if c.ID == id {
			return c, nil
		}
	}
	return nil, ierr.NewError("not found").Mark(ierr.ErrNotFound)
}

func (d *evalDirectory) filter(limit int, keep func(*CustomerRecord) bool) []*CustomerRecord {
	out := []*CustomerRecord{}
	for _, c := range d.customers {
		if keep(c) && len(out) < limit {
			out = append(out, c)
		}
	}
	return out
}

func TestEval(t *testing.T) {
	key := os.Getenv("FLEXPRICE_OPENROUTER_API_KEY")
	model := os.Getenv("CUSTOMER_MATCH_EVAL_MODEL")
	if key == "" || model == "" {
		t.Skip("set FLEXPRICE_OPENROUTER_API_KEY and CUSTOMER_MATCH_EVAL_MODEL")
	}
	raw, err := os.ReadFile("testdata/eval.json")
	require.NoError(t, err)
	var set evalSet
	require.NoError(t, json.Unmarshal(raw, &set))

	cfg := &config.Configuration{
		OpenRouter:    config.OpenRouterConfig{APIKey: key, ZDR: os.Getenv("FLEXPRICE_OPENROUTER_ZDR") == "true", TimeoutSeconds: 90},
		CustomerMatch: config.CustomerMatchConfig{Model: model, TimeoutSeconds: 120},
	}
	log := logger.NewNoopLogger()
	client := &evalClient{OpenRouterClient: openrouter.NewClient(cfg, log)}
	svc := NewCustomerSuggestionService(client, cfg, log)
	dir := &evalDirectory{customers: set.Customers}

	only := lo.Filter(strings.Split(os.Getenv("CUSTOMER_MATCH_EVAL_CASES"), ","), func(s string, _ int) bool { return s != "" })
	pause, _ := time.ParseDuration(os.Getenv("CUSTOMER_MATCH_EVAL_PAUSE"))

	passed, run, wrongPicks := 0, 0, 0
	for _, tc := range set.Cases {
		if len(only) > 0 && !lo.Contains(only, tc.Name) {
			continue
		}
		if run > 0 {
			time.Sleep(pause)
		}
		run++
		item := tc.Item
		item.Ref = "1"
		got, err := svc.Suggest(context.Background(), &CustomerRequest{
			Subject:   lo.Ternary(tc.Subject == "", types.SuggestionSubjectContract, tc.Subject),
			Items:     []*CustomerQuery{&item},
			Directory: dir,
		})
		if err != nil {
			t.Errorf("%-34s ERROR %v", tc.Name, err)
			continue
		}
		res := got[0].Customer
		want := lo.FromPtr(tc.Best)
		top := ""
		if len(res.Candidates) > 0 {
			top = fmt.Sprintf("%s(%d)", res.Candidates[0].CustomerID, res.Candidates[0].Evidence.Confidence)
		}
		ok := res.CustomerID == want
		if !ok && res.CustomerID != "" {
			wrongPicks++
		}
		mark := "PASS"
		if !ok {
			mark = "FAIL"
			t.Errorf("%s: want best %s, got %s", tc.Name, lo.Ternary(want == "", "none", want), lo.Ternary(res.CustomerID == "", "none", res.CustomerID))
		} else {
			passed++
		}
		t.Logf("%s %-34s want=%-14s best=%-14s top=%-20s source=%s steps=%d", mark, tc.Name, lo.Ternary(want == "", "none", want),
			lo.Ternary(res.CustomerID == "", "none", res.CustomerID), lo.Ternary(top == "", "-", top), res.Evidence.Source, res.Evidence.Steps)
	}
	t.Logf("model=%s passed=%d/%d confident_wrong_picks=%d cost_usd=%.4f", model, passed, run, wrongPicks, client.cost)
}
