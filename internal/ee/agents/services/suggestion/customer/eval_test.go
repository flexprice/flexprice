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

	"github.com/flexprice/flexprice/internal/config"
	domainCustomer "github.com/flexprice/flexprice/internal/domain/customer"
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

// evalCustomers serves the eval's customers through a customer service over the in-memory store.
func evalCustomers(t *testing.T, ctx context.Context, records []*CustomerRecord) *testutil.StoreCustomerService {
	store := testutil.NewInMemoryCustomerStore()
	for _, r := range records {
		require.NoError(t, store.Create(ctx, &domainCustomer.Customer{ID: r.ID, Name: r.Name, Email: r.Email, AddressCity: r.City,
			AddressCountry: r.Country, EnvironmentID: types.GetEnvironmentID(ctx),
			BaseModel: types.BaseModel{TenantID: types.GetTenantID(ctx), Status: types.StatusPublished}}))
	}
	return testutil.NewStoreCustomerService(store)
}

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
	inner, err := providers.NewClient(cfg, log)
	require.NoError(t, err)
	client := &evalClient{Client: inner}
	ctx := testutil.SetupContext()
	svc := NewCustomerSuggestionService(client, evalCustomers(t, ctx, set.Customers), testutil.NewInMemoryAliasStore(), cfg, log)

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
		got, err := svc.Suggest(ctx, &CustomerRequest{
			Subject: lo.Ternary(tc.Subject == "", types.SuggestionSubjectContract, tc.Subject),
			Items:   []*CustomerQuery{&item},
		})
		if err != nil {
			t.Errorf("%-34s ERROR %v", tc.Name, err)
			continue
		}
		res := got[0].GetCustomer()
		pick := res.GetBestCustomerID()
		want := lo.FromPtr(tc.Best)
		top, source, steps := "", types.SuggestionSource(""), 0
		if len(res.Candidates) > 0 {
			first := res.Candidates[0]
			top = fmt.Sprintf("%s(%d)", first.CustomerID, first.Evidence.Confidence)
			source, steps = first.Evidence.Source, first.Evidence.Steps
		}
		ok := pick == want
		if !ok && pick != "" {
			wrongPicks++
		}
		mark := "PASS"
		if !ok {
			mark = "FAIL"
			t.Errorf("%s: want best %s, got %s", tc.Name, lo.Ternary(want == "", "none", want), lo.Ternary(pick == "", "none", pick))
		} else {
			passed++
		}
		t.Logf("%s %-34s want=%-14s best=%-14s top=%-20s source=%s steps=%d", mark, tc.Name, lo.Ternary(want == "", "none", want),
			lo.Ternary(pick == "", "none", pick), lo.Ternary(top == "", "-", top), source, steps)
	}
	t.Logf("model=%s passed=%d/%d confident_wrong_picks=%d cost_usd=%.4f", model, passed, run, wrongPicks, client.cost)
}
