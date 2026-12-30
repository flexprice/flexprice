package customer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	cerrors "github.com/cockroachdb/errors"
	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/alias"
	domainCustomer "github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/suggestion"
	"github.com/flexprice/flexprice/internal/ee/agents/providers/chat"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

type fakeLLM struct {
	replies    []*chat.Response
	requests   []*chat.Request
	configured bool
	err        error
}

func (f *fakeLLM) Complete(_ context.Context, req *chat.Request) (*chat.Response, error) {
	snapshot := *req
	snapshot.Messages = append([]chat.Message{}, req.Messages...)
	f.requests = append(f.requests, &snapshot)
	if f.err != nil {
		return nil, f.err
	}
	if len(f.replies) == 0 {
		return &chat.Response{Model: "test/model", Content: "thinking"}, nil
	}
	r := f.replies[0]
	f.replies = f.replies[1:]
	return r, nil
}

func (f *fakeLLM) DefaultModel() string { return "default/model" }
func (f *fakeLLM) IsConfigured() bool   { return f.configured }

// fakeCustomers serves the customer service reads from an in-memory store, records each name searched and can
// fail every list.
type fakeCustomers struct {
	*testutil.StoreCustomerService
	aliases   *testutil.InMemoryAliasStore
	nameCalls []string
	// anyCalls holds the words of each search for any of several name words.
	anyCalls [][]string
	err      error
}

// learn records name as an alias of customerID, as a confirmation would.
func (f *fakeCustomers) learn(t *testing.T, name string, subject types.SuggestionSubject, customerID string) {
	f.learnKey(t, AliasKey(name, subject), customerID)
}

// learnKey records an alias under a key as stored, such as one saved before a rail prefix was stripped.
func (f *fakeCustomers) learnKey(t *testing.T, key, customerID string) {
	ctx := testutil.SetupContext()
	require.NoError(t, f.aliases.Create(ctx, &alias.Alias{ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_ALIAS), EntityID: customerID,
		EntityType: types.AliasEntityTypeCustomer, ValueNormalized: key, SourceType: types.AliasSourceContract,
		SourceID: "contract_1", EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx)}))
}

func (f *fakeCustomers) GetCustomers(ctx context.Context, filter *types.CustomerFilter) (*dto.ListCustomersResponse, error) {
	for _, cond := range filter.Filters {
		if lo.FromPtr(cond.Field) == "name" {
			f.nameCalls = append(f.nameCalls, lo.FromPtr(cond.Value.String))
		}
	}
	if len(filter.NameContainsAny) > 0 {
		f.anyCalls = append(f.anyCalls, filter.NameContainsAny)
	}
	if f.err != nil {
		return nil, f.err
	}
	return f.StoreCustomerService.GetCustomers(ctx, filter)
}

// customers is the fixture, plus any extra customers a test needs.
func customers(t *testing.T, extra ...*domainCustomer.Customer) *fakeCustomers {
	ctx := testutil.SetupContext()
	store := testutil.NewInMemoryCustomerStore()
	for i, c := range append([]*domainCustomer.Customer{
		{ID: "cust_supp", Name: "Suppmayer GmbH", Email: "billing@suppmayer.de", AddressCountry: "DE"},
		{ID: "cust_supp_us", Name: "Suppmayer USA Inc", Email: "ap@suppmayer.com", AddressCountry: "US"},
		{ID: "cust_other", Name: "Northwind Traders"},
		{ID: "cust_card", Name: "Card Factory Ltd"},
		{ID: "cust_abc", Name: "Abc"},
		{ID: "cust_payments", Name: "Payments Inc"},
		{ID: "cust_own", Name: "Optimality Labs"},
		{ID: "cust_apple", Name: "Apple"},
		{ID: "cust_optimality", Name: "Optimality"},
		{ID: "cust_factory", Name: "Factory"},
		{ID: "cust_quill", Name: "Quill"},
		{ID: "cust_obb", Name: "ÖBB"},
		{ID: "cust_optimality_ai", Name: "Optimality AI"},
		{ID: "cust_acme_dots", Name: "A.C.M.E."},
		{ID: "cust_ibm", Name: "IBM USA"},
		{ID: "cust_abc_de", Name: "ABC DE"},
		{ID: "cust_old", Name: "Oldco", BaseModel: types.BaseModel{Status: types.StatusArchived}},
	}, extra...) {
		c.TenantID, c.EnvironmentID, c.Status = types.GetTenantID(ctx), types.GetEnvironmentID(ctx), lo.CoalesceOrEmpty(c.Status, types.StatusPublished)
		c.CreatedAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(-time.Duration(i) * time.Minute)
		require.NoError(t, store.Create(ctx, c))
	}
	return &fakeCustomers{StoreCustomerService: testutil.NewStoreCustomerService(store), aliases: testutil.NewInMemoryAliasStore()}
}

func call(id, name string, args any) chat.ToolCall {
	b, _ := json.Marshal(args)
	return chat.ToolCall{ID: id, Type: chat.ToolTypeFunction, Function: chat.ToolCallFunction{Name: name, Arguments: string(b)}}
}

func toolReply(calls ...chat.ToolCall) *chat.Response {
	return &chat.Response{Model: "test/model", ToolCalls: calls, FinishReason: chat.FinishReasonToolCalls,
		Usage: &chat.Usage{PromptTokens: 100, CompletionTokens: 10, CostUSD: 0.001}}
}

func submit(results ...*itemSubmission) chat.ToolCall {
	return call("call_submit", toolSubmitMatch, submission{Results: results})
}

func result(item int, best *string, candidates ...*matchCandidate) *itemSubmission {
	return &itemSubmission{Item: item, BestCustomerID: best, Candidates: candidates}
}

func strPtr(s string) *string { return &s }

func newService(llm *fakeLLM, f *fakeCustomers, cfg config.CustomerMatchConfig) *CustomerSuggestionService {
	var customers interfaces.CustomerService
	var aliases alias.Repository
	if f != nil {
		customers, aliases = f, f.aliases
	}
	return NewCustomerSuggestionService(llm, customers, aliases, &config.Configuration{CustomerMatch: cfg}, logger.NewNoopLogger()).(*CustomerSuggestionService)
}

func items() []*CustomerQuery {
	return []*CustomerQuery{{Name: "Süppmayer GmbH", Email: "finance@suppmayer.de"}}
}

func TestMatch_SearchesThenSubmits(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*chat.Response{
		toolReply(call("c1", toolSearchByName, nameSearchArgs{Query: "Suppmayer"})),
		toolReply(call("c2", toolGetCustomer, getCustomerArgs{CustomerID: "cust_supp"})),
		toolReply(submit(result(0, strPtr("cust_supp"),
			&matchCandidate{CustomerID: "cust_supp_us", Confidence: 55, Signals: []string{SignalNameVariant}, Reason: "Same name, US entity"},
			&matchCandidate{CustomerID: "cust_supp", Confidence: 93, Signals: []string{SignalNameVariant, SignalEmailDomain}, Reason: "Name and domain match"},
		))),
	}}
	dir := customers(t)

	res, err := newService(llm, dir, config.CustomerMatchConfig{Model: "match/model"}).match(testutil.SetupContext(), types.SuggestionSubjectContract, items())
	require.NoError(t, err)
	m := res.Matches[0]
	require.Equal(t, []string{"cust_supp", "cust_supp_us"}, []string{m.Candidates[0].CustomerID, m.Candidates[1].CustomerID})
	require.Equal(t, 3, res.Steps)
	require.Equal(t, 2, res.ToolCalls)
	require.Equal(t, 300, res.Usage.PromptTokens)
	require.InDelta(t, 0.003, res.Usage.CostUSD, 1e-9)
	require.Equal(t, []string{"Suppmayer"}, dir.nameCalls)

	first := llm.requests[0]
	require.Equal(t, "match/model", first.Model)
	require.Len(t, first.Tools, 4)
	require.Equal(t, chat.ToolChoiceRequired, first.ToolChoice.Mode)
	require.Equal(t, basePrompt+subjectPrompts[types.SuggestionSubjectContract], first.Messages[0].Content[0].Text)
	require.JSONEq(t, `[{"item":0,"name":"Süppmayer GmbH","email":"finance@suppmayer.de"}]`, first.Messages[1].Content[0].Text)

	last := llm.requests[2].Messages
	toolMsg := last[len(last)-1]
	require.Equal(t, chat.RoleTool, toolMsg.Role)
	require.Equal(t, "c2", toolMsg.ToolCallID)
	require.Contains(t, toolMsg.Content[0].Text, `"id":"cust_supp"`)
}

// Suggest returns the agent's candidates with the names and emails the tools returned, the run's model and steps on
// each, best first.
func TestSuggest_ReturnsTheCustomerSuggestion(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*chat.Response{
		toolReply(call("c1", toolSearchByName, nameSearchArgs{Query: "Suppmayer"})),
		toolReply(submit(result(0, strPtr("cust_supp"),
			&matchCandidate{CustomerID: "cust_supp", Confidence: 93, Signals: []string{SignalEmailDomain}, Reason: "Name and domain match"},
			&matchCandidate{CustomerID: "cust_supp_us", Confidence: 55, Signals: []string{SignalNameVariant}, Reason: "US entity"},
		))),
	}}
	req := &CustomerRequest{Subject: types.SuggestionSubjectContract, Items: items()}

	got, err := newService(llm, customers(t), config.CustomerMatchConfig{Model: "m"}).Suggest(testutil.SetupContext(), req)
	require.NoError(t, err)
	require.Equal(t, []*suggestion.Suggestion{{Type: types.SuggestionTypeCustomer, Customer: &suggestion.CustomerSuggestion{
		Candidates: []*suggestion.CustomerCandidate{
			{CustomerID: "cust_supp", Name: "Suppmayer GmbH", Email: "billing@suppmayer.de", Evidence: &suggestion.SuggestionEvidence{
				Source: types.SuggestionSourceAI, Model: "test/model", Steps: 2, Confidence: 93, Signals: []string{SignalEmailDomain}, Reason: "Name and domain match"}},
			{CustomerID: "cust_supp_us", Name: "Suppmayer USA Inc", Email: "ap@suppmayer.com", Evidence: &suggestion.SuggestionEvidence{
				Source: types.SuggestionSourceAI, Model: "test/model", Steps: 2, Confidence: 55, Signals: []string{SignalNameVariant}, Reason: "US entity"}},
		},
	}}}, got)
	require.Equal(t, "cust_supp", got[0].GetCustomer().GetBestCustomerID())
}

// Names one customer has exactly are resolved by rule; only the rest reach the agent, keyed by their index in the
// chunk, and an item the agent leaves out gets no pick. Suggestions come back one per item, in item order.
func TestSuggest_ResolvesExactNamesWithoutTheAgent(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*chat.Response{
		toolReply(call("c1", toolSearchByName, nameSearchArgs{Query: "Northwind"})),
		toolReply(submit(result(0, strPtr("cust_other"), &matchCandidate{CustomerID: "cust_other", Confidence: 80, Reason: "Name variant"}))),
	}}
	req := &CustomerRequest{Subject: types.SuggestionSubjectBankPayment, Items: []*CustomerQuery{
		{Name: "NEFT/SUPPMAYER GMBH"},
		{Name: "NORTHWIND TRAD", Amount: decimal.NewFromInt(500)},
		{Name: "Suppmayer GmbH."},
		{Narration: "INV 42 PAYMENT"},
	}}

	got, err := newService(llm, customers(t), config.CustomerMatchConfig{Model: "m"}).Suggest(testutil.SetupContext(), req)
	require.NoError(t, err)
	require.Len(t, got, 4)

	rules := &suggestion.SuggestionEvidence{Source: types.SuggestionSourceRules, Confidence: 100, Signals: []string{SignalExactName},
		Reason: "The name matches one customer exactly"}
	resolved := &suggestion.Suggestion{Type: types.SuggestionTypeCustomer, Customer: &suggestion.CustomerSuggestion{
		Candidates: []*suggestion.CustomerCandidate{{CustomerID: "cust_supp", Name: "Suppmayer GmbH", Email: "billing@suppmayer.de", Evidence: rules}},
	}}
	require.Equal(t, resolved, got[0])
	require.Equal(t, resolved, got[2])
	require.Equal(t, "cust_other", got[1].GetCustomer().GetBestCustomerID())
	require.Equal(t, types.SuggestionSourceAI, got[1].GetCustomer().Candidates[0].Evidence.Source)
	require.Equal(t, &suggestion.CustomerSuggestion{Candidates: []*suggestion.CustomerCandidate{}}, got[3].GetCustomer())
	require.Empty(t, got[3].GetCustomer().GetBestCustomerID())

	require.Len(t, llm.requests, 2)
	require.Equal(t, basePrompt+subjectPrompts[types.SuggestionSubjectBankPayment], llm.requests[0].Messages[0].Content[0].Text)
	require.JSONEq(t, `[{"item":0,"name":"NORTHWIND TRAD","amount":"500"},{"item":1,"narration":"INV 42 PAYMENT"}]`,
		llm.requests[0].Messages[1].Content[0].Text)
}

func TestSuggest_SendsUnresolvedItemsInChunks(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*chat.Response{toolReply(submit()), toolReply(submit())}}
	req := &CustomerRequest{Subject: types.SuggestionSubjectBankPayment}
	for i := range chunkSize + 1 {
		req.Items = append(req.Items, &CustomerQuery{Name: fmt.Sprintf("Payer %d", i)})
	}

	got, err := newService(llm, customers(t), config.CustomerMatchConfig{Model: "m"}).Suggest(testutil.SetupContext(), req)
	require.NoError(t, err)
	require.Len(t, got, chunkSize+1)
	require.Len(t, llm.requests, 2)
	var first, second []promptItem
	require.NoError(t, json.Unmarshal([]byte(llm.requests[0].Messages[1].Content[0].Text), &first))
	require.NoError(t, json.Unmarshal([]byte(llm.requests[1].Messages[1].Content[0].Text), &second))
	require.Len(t, first, chunkSize)
	require.Equal(t, 0, second[0].Item, "each chunk numbers its items from 0")
	require.Equal(t, fmt.Sprintf("Payer %d", chunkSize), second[0].Name)
}

func TestSuggest_Errors(t *testing.T) {
	ok := func() []*CustomerQuery { return []*CustomerQuery{{Name: "Northwind"}} }
	tests := []struct {
		name        string
		llm         *fakeLLM
		req         *CustomerRequest
		mark        error
		noCustomers bool
	}{
		{name: "nil request", llm: &fakeLLM{configured: true}, req: nil, mark: ierr.ErrInternal},
		{name: "no customer service", llm: &fakeLLM{configured: true}, req: &CustomerRequest{Subject: types.SuggestionSubjectContract, Items: ok()}, mark: ierr.ErrInternal, noCustomers: true},
		{name: "unknown subject", llm: &fakeLLM{configured: true}, req: &CustomerRequest{Subject: "invoice", Items: ok()}, mark: ierr.ErrValidation},
		{name: "no items", llm: &fakeLLM{configured: true}, req: &CustomerRequest{Subject: types.SuggestionSubjectContract}, mark: ierr.ErrValidation},
		{name: "nil item", llm: &fakeLLM{configured: true}, req: &CustomerRequest{Subject: types.SuggestionSubjectContract,
			Items: append(ok(), nil)}, mark: ierr.ErrValidation},
		{name: "nothing to match", llm: &fakeLLM{configured: true}, req: &CustomerRequest{Subject: types.SuggestionSubjectContract,
			Items: []*CustomerQuery{{Address: "Berlin"}}}, mark: ierr.ErrValidation},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := customers(t)
			if tt.noCustomers {
				svc = nil
			}
			_, err := newService(tt.llm, svc, config.CustomerMatchConfig{Model: "m"}).Suggest(testutil.SetupContext(), tt.req)
			require.Error(t, err)
			require.True(t, cerrors.Is(err, tt.mark), err.Error())
		})
	}
}

// Without the agent, exact names still resolve by rule and every other item gets no pick.
func TestSuggest_WithoutTheAgentOnlyRulesPick(t *testing.T) {
	llm := &fakeLLM{}
	req := &CustomerRequest{Subject: types.SuggestionSubjectBankPayment, Items: []*CustomerQuery{
		{Name: "Northwind Traders"},
		{Name: "NORTHWIND TRAD"},
	}}

	got, err := newService(llm, customers(t), config.CustomerMatchConfig{Model: "m"}).Suggest(testutil.SetupContext(), req)
	require.NoError(t, err)
	require.Equal(t, "cust_other", got[0].GetCustomer().GetBestCustomerID())
	require.Equal(t, &suggestion.CustomerSuggestion{Candidates: []*suggestion.CustomerCandidate{}}, got[1].GetCustomer())
	require.Empty(t, llm.requests)
}

func TestSuggest_ResolvedItemsNeedNoAgent(t *testing.T) {
	for payer, want := range map[string]string{
		"UPI-Northwind Traders":  "cust_other",
		"CARD NORTHWIND TRADERS": "cust_other",
		// The full name is tried before the name less its rail word: a customer named so wins over "Factory" and its
		// alias.
		"CARD FACTORY LTD":    "cust_card",
		"Card Factory":        "cust_card",
		"NEFT CARD FACTORY":   "cust_card",
		"FACTORY":             "cust_factory",
		"CARD SUPPMAYER GMBH": "cust_supp",
	} {
		llm := &fakeLLM{}
		req := &CustomerRequest{Subject: types.SuggestionSubjectBankPayment, Items: []*CustomerQuery{{Name: payer}}}
		f := customers(t)
		f.learn(t, "FACTORY", types.SuggestionSubjectBankPayment, "cust_factory")

		got, err := newService(llm, f, config.CustomerMatchConfig{Model: "m"}).Suggest(testutil.SetupContext(), req)
		require.NoError(t, err)
		require.Equal(t, want, got[0].GetCustomer().GetBestCustomerID(), payer)
		require.Empty(t, llm.requests, payer)
	}
}

func TestAliasKey_BankPrefixes(t *testing.T) {
	for in, want := range map[string]string{
		"NEFT/ACME-Corp.":           "acme",
		"upi  imps Acme":            "acme",
		"Müller & Söhne":            "müller söhne",
		"RTGS":                      "rtgs",
		"A.B. Corp":                 "ab",
		"Acme UPI Payments Ltd":     "acme upi payments",
		"CARD OPTIMALITY":           "optimality",
		"POS/ACH Optimality":        "optimality",
		"WIRE-SEPA Optimality":      "optimality",
		"CARDINAL HEALTH":           "cardinal health",
		"Optimality Card":           "optimality card",
		"CARD":                      "card",
		"APPLE PAY YASER I. TAWASH": "yaser i tawash",
		"GOOGLE PAY CARD Acme":      "acme",
		"APPLE PAY":                 "apple pay",
		"Apple Bees":                "apple bees",
	} {
		require.Equal(t, want, AliasKey(in, types.SuggestionSubjectBankPayment), in)
	}
	// A contract's name is the customer's own: a leading rail word is part of it.
	require.Equal(t, "upi acme", AliasKey("UPI Acme", types.SuggestionSubjectContract))
}

func TestMatch_KeepsOnlyItemsFromTheChunk(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*chat.Response{
		toolReply(call("c1", toolSearchByName, nameSearchArgs{Query: "Suppmayer"})),
		toolReply(submit(
			result(0, strPtr("cust_supp"), &matchCandidate{CustomerID: "cust_supp", Confidence: 90}),
			result(0, strPtr("cust_supp_us"), &matchCandidate{CustomerID: "cust_supp_us", Confidence: 95}),
			result(1, strPtr("cust_supp"), &matchCandidate{CustomerID: "cust_supp", Confidence: 90}),
			result(-1, strPtr("cust_supp"), &matchCandidate{CustomerID: "cust_supp", Confidence: 90}),
			nil,
		)),
	}}

	res, err := newService(llm, customers(t), config.CustomerMatchConfig{Model: "m"}).match(testutil.SetupContext(), types.SuggestionSubjectContract, items())
	require.NoError(t, err)
	require.Equal(t, []int{0}, lo.Keys(res.Matches))
	require.Equal(t, "cust_supp", res.Matches[0].Candidates[0].CustomerID, "the first answer for an item stands")
}

// The agent's best pick is the single highest confidence: a candidate it scored the same or higher is held one
// below. With no best pick, the top is held level with the runner-up, so no candidate is picked.
func TestMatch_TheAgentsBestPickStaysOnTop(t *testing.T) {
	answer := func(best *string, candidates ...*matchCandidate) []*matchCandidate {
		llm := &fakeLLM{configured: true, replies: []*chat.Response{
			toolReply(call("c1", toolSearchByName, nameSearchArgs{Query: "Suppmayer"})),
			toolReply(submit(result(0, best, candidates...))),
		}}
		res, err := newService(llm, customers(t), config.CustomerMatchConfig{Model: "m"}).match(testutil.SetupContext(), types.SuggestionSubjectContract, items())
		require.NoError(t, err)
		return res.Matches[0].Candidates
	}
	scores := func(cs []*matchCandidate) map[string]int {
		return lo.SliceToMap(cs, func(c *matchCandidate) (string, int) { return c.CustomerID, c.Confidence })
	}
	best := func(cs []*matchCandidate) string {
		return (&suggestion.CustomerSuggestion{Candidates: lo.Map(cs, func(c *matchCandidate, _ int) *suggestion.CustomerCandidate {
			return &suggestion.CustomerCandidate{CustomerID: c.CustomerID, Evidence: &suggestion.SuggestionEvidence{Confidence: c.Confidence}}
		})}).GetBestCustomerID()
	}

	got := answer(strPtr("cust_supp"), &matchCandidate{CustomerID: "cust_supp", Confidence: 80}, &matchCandidate{CustomerID: "cust_supp_us", Confidence: 85})
	require.Equal(t, map[string]int{"cust_supp": 80, "cust_supp_us": 79}, scores(got))
	require.Equal(t, "cust_supp", best(got))

	got = answer(strPtr("cust_supp"), &matchCandidate{CustomerID: "cust_supp", Confidence: 80}, &matchCandidate{CustomerID: "cust_supp_us", Confidence: 80})
	require.Equal(t, "cust_supp", best(got), "a tie with the best pick is broken in its favour")

	got = answer(nil, &matchCandidate{CustomerID: "cust_supp", Confidence: 80}, &matchCandidate{CustomerID: "cust_supp_us", Confidence: 70})
	require.Equal(t, map[string]int{"cust_supp": 80, "cust_supp_us": 70}, scores(got), "without a best pick the scores stand")
	require.Equal(t, "cust_supp", best(got))
}

func TestMatch_DropsIDsTheToolsNeverReturned(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*chat.Response{
		toolReply(call("c1", toolSearchByName, nameSearchArgs{Query: "Northwind"})),
		toolReply(submit(result(0, strPtr("cust_invented"),
			&matchCandidate{CustomerID: "cust_invented", Confidence: 99},
			&matchCandidate{CustomerID: "cust_other", Confidence: 150, Signals: []string{"made_up", SignalExactName, SignalExactName}},
		))),
	}}

	res, err := newService(llm, customers(t), config.CustomerMatchConfig{Model: "m"}).match(testutil.SetupContext(), types.SuggestionSubjectContract, items())
	require.NoError(t, err)
	m := res.Matches[0]
	require.Len(t, m.Candidates, 1)
	require.Equal(t, &matchCandidate{CustomerID: "cust_other", Confidence: 100, Signals: []string{SignalExactName}}, m.Candidates[0])
}

func TestMatch_NoMatchIsAValidAnswer(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*chat.Response{
		toolReply(call("c1", toolSearchByEmail, emailSearchArgs{EmailOrDomain: "nobody.io"})),
		toolReply(submit(result(0, nil))),
	}}

	res, err := newService(llm, customers(t), config.CustomerMatchConfig{Model: "m"}).match(testutil.SetupContext(), types.SuggestionSubjectContract, items())
	require.NoError(t, err)
	require.Empty(t, res.Matches[0].Candidates)
}

func TestMatch_ForcesSubmitWhenToolBudgetIsSpent(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*chat.Response{
		toolReply(call("c1", toolSearchByName, nameSearchArgs{Query: "Supp"}), call("c2", toolSearchByName, nameSearchArgs{Query: "mayer"})),
		toolReply(submit()),
	}}

	_, err := newService(llm, customers(t), config.CustomerMatchConfig{Model: "m", MaxToolCalls: 2}).match(testutil.SetupContext(), types.SuggestionSubjectContract, items())
	require.NoError(t, err)
	require.Len(t, llm.requests, 2)
	require.Equal(t, toolSubmitMatch, llm.requests[1].ToolChoice.Function)
}

func TestMatch_StopsAfterMaxStepsWithOneForcedSubmit(t *testing.T) {
	llm := &fakeLLM{configured: true}

	_, err := newService(llm, customers(t), config.CustomerMatchConfig{Model: "m", MaxSteps: 3}).match(testutil.SetupContext(), types.SuggestionSubjectContract, items())
	require.Error(t, err, "a run that never submits is not a no-match answer")
	require.Len(t, llm.requests, 4)
	require.Equal(t, toolSubmitMatch, llm.requests[3].ToolChoice.Function)
	require.Equal(t, submitReminder, llm.requests[1].Messages[len(llm.requests[1].Messages)-1].Content[0].Text)
}

func TestMatch_ForcedSubmitAfterMaxStepsIsKept(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*chat.Response{
		{Model: "test/model", Content: "thinking"},
		toolReply(submit()),
	}}

	res, err := newService(llm, customers(t), config.CustomerMatchConfig{Model: "m", MaxSteps: 1}).match(testutil.SetupContext(), types.SuggestionSubjectContract, items())
	require.NoError(t, err)
	require.Len(t, llm.requests, 2)
	require.Empty(t, res.Matches)
}

func TestMatch_MalformedSubmissionIsAnError(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*chat.Response{
		toolReply(chat.ToolCall{ID: "s", Function: chat.ToolCallFunction{Name: toolSubmitMatch, Arguments: "{not json"}}),
	}}

	_, err := newService(llm, customers(t), config.CustomerMatchConfig{Model: "m"}).match(testutil.SetupContext(), types.SuggestionSubjectContract, items())
	require.Error(t, err)
}

func TestMatch_ParallelCallsStayWithinTheLookupBudget(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*chat.Response{
		toolReply(
			call("c1", toolSearchByName, nameSearchArgs{Query: "Supp"}),
			call("c2", toolSearchByName, nameSearchArgs{Query: "mayer"}),
			call("c3", toolSearchByName, nameSearchArgs{Query: "North"}),
		),
		toolReply(submit()),
	}}
	dir := customers(t)

	res, err := newService(llm, dir, config.CustomerMatchConfig{Model: "m", MaxToolCalls: 1}).match(testutil.SetupContext(), types.SuggestionSubjectContract, items())
	require.NoError(t, err)
	require.Equal(t, 1, res.ToolCalls)
	require.Equal(t, []string{"Supp"}, dir.nameCalls)
	results := map[string]string{}
	for _, m := range llm.requests[1].Messages {
		if m.Role == chat.RoleTool {
			results[m.ToolCallID] = m.Content[0].Text
		}
	}
	require.Len(t, results, 3, "every call gets a result")
	require.Contains(t, results["c2"], "budget used up")
	require.Contains(t, results["c3"], "budget used up")
}

func TestMatch_ToolProblemsGoBackToTheModel(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*chat.Response{
		toolReply(
			call("c1", toolSearchByName, nameSearchArgs{Query: "a"}),
			call("c2", toolGetCustomer, getCustomerArgs{CustomerID: "cust_missing"}),
			chat.ToolCall{ID: "c3", Function: chat.ToolCallFunction{Name: toolSearchByEmail, Arguments: "{not json"}},
			call("c4", "drop_table", map[string]string{}),
		),
		toolReply(submit()),
	}}

	_, err := newService(llm, customers(t), config.CustomerMatchConfig{Model: "m"}).match(testutil.SetupContext(), types.SuggestionSubjectContract, items())
	require.NoError(t, err)
	msgs := llm.requests[1].Messages
	results := map[string]string{}
	for _, m := range msgs {
		if m.Role == chat.RoleTool {
			results[m.ToolCallID] = m.Content[0].Text
		}
	}
	require.Contains(t, results["c1"], "2 to 100 characters")
	require.Contains(t, results["c2"], "customer not found")
	require.Contains(t, results["c3"], "invalid arguments")
	require.Contains(t, results["c4"], "unknown tool")
}

func TestMatch_SearchFailureAbortsTheRun(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*chat.Response{
		toolReply(call("c1", toolSearchByName, nameSearchArgs{Query: "Supp"})),
		toolReply(submit()),
	}}
	dir := customers(t)
	dir.err = errors.New("db down")

	_, err := newService(llm, dir, config.CustomerMatchConfig{Model: "m"}).match(testutil.SetupContext(), types.SuggestionSubjectContract, items())
	require.Error(t, err)
	require.True(t, ierr.IsDatabase(err))
	require.Len(t, llm.requests, 1, "a failed lookup is never sent to the model as an empty result")
}

func TestMatch_RefusedSearchGoesBackToTheModel(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*chat.Response{
		toolReply(call("c1", toolSearchByEmail, emailSearchArgs{EmailOrDomain: "gmail.com"})),
		toolReply(submit()),
	}}
	_, err := newService(llm, customers(t), config.CustomerMatchConfig{Model: "m"}).match(testutil.SetupContext(), types.SuggestionSubjectContract, items())
	require.NoError(t, err)
	msgs := llm.requests[1].Messages
	require.Contains(t, msgs[len(msgs)-1].Content[0].Text, "free mail provider")
}

func TestMatch_ProviderErrorIsReturned(t *testing.T) {
	llm := &fakeLLM{configured: true, err: ierr.NewError("x").Mark(ierr.ErrTooManyRequests)}
	_, err := newService(llm, customers(t), config.CustomerMatchConfig{Model: "m"}).match(testutil.SetupContext(), types.SuggestionSubjectContract, items())
	require.True(t, cerrors.Is(err, ierr.ErrTooManyRequests))
}

func TestMatch_FallsBackToClientDefaultModel(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*chat.Response{toolReply(submit())}}
	_, err := newService(llm, customers(t), config.CustomerMatchConfig{}).match(testutil.SetupContext(), types.SuggestionSubjectContract, items())
	require.NoError(t, err)
	require.Equal(t, "default/model", llm.requests[0].Model)
}

func TestTools_SchemasAreStrict(t *testing.T) {
	s := newService(&fakeLLM{}, customers(t), config.CustomerMatchConfig{})
	for _, tool := range s.tools() {
		var schema map[string]any
		require.NoError(t, json.Unmarshal(tool.Function.Parameters, &schema))
		require.Equal(t, false, schema["additionalProperties"], tool.Function.Name)
		require.Len(t, schema["required"], len(schema["properties"].(map[string]any)), tool.Function.Name)
		require.True(t, tool.Function.Strict)
	}
}

// A name a person confirmed resolves by its alias without the agent, for a contract and for a bank payment; a bank
// payment's rail prefix does not change its key.
func TestSuggest_AliasHitSkipsTheAgent(t *testing.T) {
	for _, tt := range []struct {
		subject types.SuggestionSubject
		learned string
		key     string
		asked   string
		want    string
	}{
		{subject: types.SuggestionSubjectContract, learned: "Suppmayer GmbH", asked: "SUPPMAYER G.m.b.H", want: "cust_supp_us"},
		{subject: types.SuggestionSubjectBankPayment, learned: "NORTHWIND TRAD", asked: "NEFT/Northwind Trad", want: "cust_other"},
		// Saved before CARD was a rail prefix: the stored key still has it.
		{subject: types.SuggestionSubjectBankPayment, key: "card nw trading", asked: "NEFT CARD NW TRADING", want: "cust_other"},
		// A person's confirmation beats another customer's exact name: Card Factory Ltd exists.
		{subject: types.SuggestionSubjectBankPayment, key: "card factory", asked: "CARD FACTORY LTD", want: "cust_factory"},
	} {
		t.Run(string(tt.subject)+"/"+tt.asked, func(t *testing.T) {
			llm := &fakeLLM{configured: true}
			f := customers(t)
			if tt.key != "" {
				f.learnKey(t, tt.key, tt.want)
			} else {
				f.learn(t, tt.learned, tt.subject, tt.want)
			}

			got, err := newService(llm, f, config.CustomerMatchConfig{Model: "m"}).Suggest(testutil.SetupContext(),
				&CustomerRequest{Subject: tt.subject, Items: []*CustomerQuery{{Name: tt.asked}}})
			require.NoError(t, err)
			require.Empty(t, llm.requests)
			c := got[0].GetCustomer()
			require.Equal(t, tt.want, c.GetBestCustomerID())
			require.Equal(t, &suggestion.SuggestionEvidence{Source: types.SuggestionSourceRules, Confidence: 100, Signals: []string{SignalAlias},
				Reason: "A person confirmed this name for the customer"}, c.Candidates[0].Evidence)
		})
	}
}

// A narration that names exactly one customer, by its name or a confirmed alias, as whole words resolves it by rule,
// ranked below a payer-name match; short names, bank words, the payee's own name and two named customers do not.
func TestSuggest_NarrationNamesTheCustomer(t *testing.T) {
	const payee = "Optimality Labs Inc"
	narration := &suggestion.SuggestionEvidence{Source: types.SuggestionSourceRules, Confidence: confidenceNarration,
		Signals: []string{SignalNarration}, Reason: "The narration names the customer"}
	for _, tt := range []struct {
		name      string
		payer     string
		narration string
		want      string
		signal    string
	}{
		{name: "name in the narration", payer: "HDFC0001234", narration: "NEFT CR NORTHWIND TRADERS INV 12", want: "cust_other", signal: SignalNarration},
		{name: "confirmed alias in the narration", narration: "IMPS 5521 NW TRADING", want: "cust_other", signal: SignalNarration},
		{name: "payer name wins over the narration", payer: "CARD FACTORY LTD", narration: "NORTHWIND TRADERS", want: "cust_card", signal: SignalExactName},
		{name: "short name", narration: "PAYMENT FROM ABC"},
		{name: "bank words only", narration: "PAYMENTS RECEIVED"},
		{name: "a wallet rail is not a name", narration: "APPLE PAY 4412"},
		{name: "the payee's own name", narration: "TRANSFER TO OPTIMALITY LABS"},
		{name: "the payee's name shortened", narration: "TRANSFER TO OPTIMALITY"},
		{name: "the payee's name shortened, as an alias", narration: "TRANSFER TO LABS REF 7"},
		{name: "an alias of an archived customer does not make it ambiguous", narration: "NORTHWIND TRADERS OLDCO VENTURES",
			want: "cust_other", signal: SignalNarration},
		{name: "part of a longer word", narration: "NORTHWINDTRADERS 55"},
		{name: "two customers named", narration: "SUPPMAYER USA"},
		{name: "two customers named, found on different words", narration: "NORTHWIND TRADERS QUILL"},
		{name: "too many words to search them all", narration: "NORTHWIND TRADERS ALPHA BRAVO CHARLIE DELTA ECHO"},
		{name: "short name in another script", narration: "PAYMENT FROM ÖBB"},
		{name: "the payee's name twice", narration: "OPTIMALITY LABS OPTIMALITY LABS NORTHWIND TRADERS",
			want: "cust_other", signal: SignalNarration},
		{name: "a name that starts with a payee word still counts", narration: "OPTIMALITY AI AND QUILL"},
		{name: "a punctuated name still counts", narration: "NORTHWIND TRADERS ACME"},
		{name: "a name of short words still counts", narration: "NORTHWIND TRADERS IBM USA"},
		{name: "a name of shorter words still counts", narration: "NORTHWIND TRADERS ABC DE"},
		{name: "a long reference is not a search word", payer: "HDFC0001234",
			narration: "NEFT CREDIT FROM NORTHWIND TRADERS MONTHLY SOFTWARE SUPPORT DECEMBER REF 123456789012",
			want:      "cust_other", signal: SignalNarration},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := customers(t)
			f.learn(t, "NW TRADING", types.SuggestionSubjectBankPayment, "cust_other")
			f.learn(t, "OPTIMALITY LABS", types.SuggestionSubjectBankPayment, "cust_own")
			f.learn(t, "LABS", types.SuggestionSubjectBankPayment, "cust_own")
			f.learn(t, "OLDCO VENTURES", types.SuggestionSubjectBankPayment, "cust_old")

			got, err := newService(&fakeLLM{}, f, config.CustomerMatchConfig{Model: "m"}).Suggest(testutil.SetupContext(),
				&CustomerRequest{Subject: types.SuggestionSubjectBankPayment, Payee: payee,
					Items: []*CustomerQuery{{Name: tt.payer, Narration: tt.narration}}})
			require.NoError(t, err)
			require.LessOrEqual(t, len(f.anyCalls), 1, "one customer search for the narration")
			c := got[0].GetCustomer()
			require.Equal(t, tt.want, c.GetBestCustomerID())
			if tt.want == "" {
				return
			}
			require.Equal(t, []string{tt.signal}, c.Candidates[0].Evidence.Signals)
			if tt.signal == SignalNarration {
				require.Equal(t, narration, c.Candidates[0].Evidence)
			}
		})
	}
}

// A full name several customers have stops there: the name less its rail word does not then pick Factory.
func TestSuggest_AnAmbiguousFullNameIsNotShortened(t *testing.T) {
	f := customers(t, &domainCustomer.Customer{ID: "cust_card_llc", Name: "Card Factory LLC"})

	got, err := newService(&fakeLLM{}, f, config.CustomerMatchConfig{Model: "m"}).Suggest(testutil.SetupContext(),
		&CustomerRequest{Subject: types.SuggestionSubjectBankPayment, Items: []*CustomerQuery{{Name: "CARD FACTORY"}}})
	require.NoError(t, err)
	require.Empty(t, got[0].GetCustomer().GetBestCustomerID())
}

// A contract's name never resolves by the exact-name rule: it goes to the agent even when one customer has it.
func TestSuggest_ContractNamesSkipTheExactNameRule(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*chat.Response{toolReply(submit())}}

	got, err := newService(llm, customers(t), config.CustomerMatchConfig{Model: "m"}).Suggest(testutil.SetupContext(),
		&CustomerRequest{Subject: types.SuggestionSubjectContract, Items: []*CustomerQuery{{Name: "Northwind Traders"}}})
	require.NoError(t, err)
	require.Len(t, llm.requests, 1)
	require.Empty(t, got[0].GetCustomer().GetBestCustomerID())
}

// An alias of a customer that is no longer published resolves nothing: the item goes on to the agent.
func TestSuggest_AliasOfAnUnpublishedCustomerFallsBack(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*chat.Response{toolReply(submit())}}
	f := customers(t)
	f.learn(t, "Oldco", types.SuggestionSubjectContract, "cust_old")

	got, err := newService(llm, f, config.CustomerMatchConfig{Model: "m"}).Suggest(testutil.SetupContext(),
		&CustomerRequest{Subject: types.SuggestionSubjectContract, Items: []*CustomerQuery{{Name: "Oldco"}}})
	require.NoError(t, err)
	require.Len(t, llm.requests, 1)
	require.Empty(t, got[0].GetCustomer().Candidates)
}

// The payee's name is cut out wherever it appears, twice in a row included, so no phrase runs across it.
func TestNarrationPhrases_DropsThePayeeEachTime(t *testing.T) {
	s := &CustomerSuggestionService{}
	phrases, searches := s.narrationPhrases("OPTIMALITY LABS OPTIMALITY LABS NORTHWIND TRADERS", "optimality labs")
	require.Equal(t, []string{"northwind", "northwind traders", "traders"}, phrases)
	require.Equal(t, []string{"northwind", "traders"}, searches)
}
