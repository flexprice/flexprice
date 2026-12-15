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
	"github.com/flexprice/flexprice/internal/ee/agents/providers/openrouter"
	"github.com/flexprice/flexprice/internal/ee/agents/services/suggestion"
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
	replies    []*openrouter.Response
	requests   []*openrouter.Request
	configured bool
	err        error
}

func (f *fakeLLM) Complete(_ context.Context, req *openrouter.Request) (*openrouter.Response, error) {
	snapshot := *req
	snapshot.Messages = append([]openrouter.Message{}, req.Messages...)
	f.requests = append(f.requests, &snapshot)
	if f.err != nil {
		return nil, f.err
	}
	if len(f.replies) == 0 {
		return &openrouter.Response{Model: "test/model", Content: "thinking"}, nil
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
	err       error
}

// learn records name as an alias of customerID, as a confirmation would.
func (f *fakeCustomers) learn(t *testing.T, name string, subject types.SuggestionSubject, customerID string) {
	ctx := testutil.SetupContext()
	require.NoError(t, f.aliases.Create(ctx, &alias.Alias{ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_ALIAS), EntityID: customerID,
		EntityType: types.AliasEntityTypeCustomer, ValueNormalized: AliasKey(name, subject), SourceType: types.AliasSourceContract,
		SourceID: "contract_1", EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx)}))
}

func (f *fakeCustomers) GetCustomers(ctx context.Context, filter *types.CustomerFilter) (*dto.ListCustomersResponse, error) {
	for _, cond := range filter.Filters {
		if lo.FromPtr(cond.Field) == "name" {
			f.nameCalls = append(f.nameCalls, lo.FromPtr(cond.Value.String))
		}
	}
	if f.err != nil {
		return nil, f.err
	}
	return f.StoreCustomerService.GetCustomers(ctx, filter)
}

func customers(t *testing.T) *fakeCustomers {
	ctx := testutil.SetupContext()
	store := testutil.NewInMemoryCustomerStore()
	for i, c := range []*domainCustomer.Customer{
		{ID: "cust_supp", Name: "Suppmayer GmbH", Email: "billing@suppmayer.de", AddressCountry: "DE"},
		{ID: "cust_supp_us", Name: "Suppmayer USA Inc", Email: "ap@suppmayer.com", AddressCountry: "US"},
		{ID: "cust_other", Name: "Northwind Traders"},
		{ID: "cust_old", Name: "Oldco", BaseModel: types.BaseModel{Status: types.StatusArchived}},
	} {
		c.TenantID, c.EnvironmentID, c.Status = types.GetTenantID(ctx), types.GetEnvironmentID(ctx), lo.CoalesceOrEmpty(c.Status, types.StatusPublished)
		c.CreatedAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(-time.Duration(i) * time.Minute)
		require.NoError(t, store.Create(ctx, c))
	}
	return &fakeCustomers{StoreCustomerService: testutil.NewStoreCustomerService(store), aliases: testutil.NewInMemoryAliasStore()}
}

func call(id, name string, args any) openrouter.ToolCall {
	b, _ := json.Marshal(args)
	return openrouter.ToolCall{ID: id, Type: openrouter.ToolTypeFunction, Function: openrouter.ToolCallFunction{Name: name, Arguments: string(b)}}
}

func toolReply(calls ...openrouter.ToolCall) *openrouter.Response {
	return &openrouter.Response{Model: "test/model", ToolCalls: calls, FinishReason: openrouter.FinishReasonToolCalls,
		Usage: &openrouter.Usage{PromptTokens: 100, CompletionTokens: 10, CostUSD: 0.001}}
}

func submit(results ...*itemSubmission) openrouter.ToolCall {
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
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{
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
	require.Equal(t, openrouter.ToolChoiceRequired, first.ToolChoice.Mode)
	require.Equal(t, basePrompt+subjectPrompts[types.SuggestionSubjectContract], first.Messages[0].Content[0].Text)
	require.JSONEq(t, `[{"item":0,"name":"Süppmayer GmbH","email":"finance@suppmayer.de"}]`, first.Messages[1].Content[0].Text)

	last := llm.requests[2].Messages
	toolMsg := last[len(last)-1]
	require.Equal(t, openrouter.RoleTool, toolMsg.Role)
	require.Equal(t, "c2", toolMsg.ToolCallID)
	require.Contains(t, toolMsg.Content[0].Text, `"id":"cust_supp"`)
}

// Suggest returns the agent's candidates with the names and emails the tools returned, the run's model and steps on
// each, best first.
func TestSuggest_ReturnsTheCustomerSuggestion(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{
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
	require.Equal(t, "cust_supp", got[0].Customer.GetBestCustomerID())
}

// Names one customer has exactly are resolved by rule; only the rest reach the agent, keyed by their index in the
// chunk, and an item the agent leaves out gets no pick. Suggestions come back one per item, in item order.
func TestSuggest_ResolvesExactNamesWithoutTheAgent(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{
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
	require.Equal(t, "cust_other", got[1].Customer.GetBestCustomerID())
	require.Equal(t, types.SuggestionSourceAI, got[1].Customer.Candidates[0].Evidence.Source)
	require.Equal(t, &suggestion.CustomerSuggestion{Candidates: []*suggestion.CustomerCandidate{}}, got[3].Customer)
	require.Empty(t, got[3].Customer.GetBestCustomerID())

	require.Len(t, llm.requests, 2)
	require.Equal(t, basePrompt+subjectPrompts[types.SuggestionSubjectBankPayment], llm.requests[0].Messages[0].Content[0].Text)
	require.JSONEq(t, `[{"item":0,"name":"NORTHWIND TRAD","amount":"500"},{"item":1,"narration":"INV 42 PAYMENT"}]`,
		llm.requests[0].Messages[1].Content[0].Text)
}

func TestSuggest_SendsUnresolvedItemsInChunks(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{toolReply(submit()), toolReply(submit())}}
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
	require.Equal(t, "cust_other", got[0].Customer.GetBestCustomerID())
	require.Equal(t, &suggestion.CustomerSuggestion{Candidates: []*suggestion.CustomerCandidate{}}, got[1].Customer)
	require.Empty(t, llm.requests)
}

func TestSuggest_ResolvedItemsNeedNoAgent(t *testing.T) {
	llm := &fakeLLM{}
	req := &CustomerRequest{Subject: types.SuggestionSubjectBankPayment, Items: []*CustomerQuery{{Name: "UPI-Northwind Traders"}}}

	got, err := newService(llm, customers(t), config.CustomerMatchConfig{Model: "m"}).Suggest(testutil.SetupContext(), req)
	require.NoError(t, err)
	require.Equal(t, "cust_other", got[0].Customer.GetBestCustomerID())
	require.Empty(t, llm.requests)
}

func TestNormalizeName_BankPrefixes(t *testing.T) {
	s := newService(&fakeLLM{}, customers(t), config.CustomerMatchConfig{})
	for in, want := range map[string]string{
		"NEFT/ACME-Corp.":       "ACME-Corp.",
		"upi  imps Acme":        "Acme",
		"A.B. Corp":             "A.B. Corp",
		"Müller & Söhne":        "Müller & Söhne",
		"RTGS":                  "",
		"Acme UPI Payments Ltd": "Acme UPI Payments Ltd",
	} {
		require.Equal(t, want, s.resolveName(types.SuggestionSubjectBankPayment, in), in)
	}
	// A contract's name is the customer's own: a leading rail word is part of it.
	require.Equal(t, "UPI Acme", s.resolveName(types.SuggestionSubjectContract, "UPI Acme"))
}

func TestMatch_KeepsOnlyItemsFromTheChunk(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{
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
		llm := &fakeLLM{configured: true, replies: []*openrouter.Response{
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
	require.Equal(t, map[string]int{"cust_supp": 70, "cust_supp_us": 70}, scores(got))
	require.Empty(t, best(got), "no best pick from the agent is no pick")

	got = answer(strPtr("cust_supp"), &matchCandidate{CustomerID: "cust_supp", Confidence: 30}, &matchCandidate{CustomerID: "cust_supp_us", Confidence: 60})
	require.Equal(t, map[string]int{"cust_supp_us": 60}, scores(got), "a candidate under 50 is dropped, the agent's best too")

	got = answer(strPtr("cust_supp"), &matchCandidate{CustomerID: "cust_supp", Confidence: 50}, &matchCandidate{CustomerID: "cust_supp_us", Confidence: 50})
	require.Equal(t, map[string]int{"cust_supp": 50}, scores(got), "a candidate held below a best at 50 falls under the floor")
}

func TestMatch_DropsIDsTheToolsNeverReturned(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{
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
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{
		toolReply(call("c1", toolSearchByEmail, emailSearchArgs{EmailOrDomain: "nobody.io"})),
		toolReply(submit(result(0, nil))),
	}}

	res, err := newService(llm, customers(t), config.CustomerMatchConfig{Model: "m"}).match(testutil.SetupContext(), types.SuggestionSubjectContract, items())
	require.NoError(t, err)
	require.Empty(t, res.Matches[0].Candidates)
}

func TestMatch_ForcesSubmitWhenToolBudgetIsSpent(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{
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
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{
		{Model: "test/model", Content: "thinking"},
		toolReply(submit()),
	}}

	res, err := newService(llm, customers(t), config.CustomerMatchConfig{Model: "m", MaxSteps: 1}).match(testutil.SetupContext(), types.SuggestionSubjectContract, items())
	require.NoError(t, err)
	require.Len(t, llm.requests, 2)
	require.Empty(t, res.Matches)
}

func TestMatch_MalformedSubmissionIsAnError(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{
		toolReply(openrouter.ToolCall{ID: "s", Function: openrouter.ToolCallFunction{Name: toolSubmitMatch, Arguments: "{not json"}}),
	}}

	_, err := newService(llm, customers(t), config.CustomerMatchConfig{Model: "m"}).match(testutil.SetupContext(), types.SuggestionSubjectContract, items())
	require.Error(t, err)
}

func TestMatch_ParallelCallsStayWithinTheLookupBudget(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{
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
		if m.Role == openrouter.RoleTool {
			results[m.ToolCallID] = m.Content[0].Text
		}
	}
	require.Len(t, results, 3, "every call gets a result")
	require.Contains(t, results["c2"], "budget used up")
	require.Contains(t, results["c3"], "budget used up")
}

func TestMatch_ToolProblemsGoBackToTheModel(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{
		toolReply(
			call("c1", toolSearchByName, nameSearchArgs{Query: "a"}),
			call("c2", toolGetCustomer, getCustomerArgs{CustomerID: "cust_missing"}),
			openrouter.ToolCall{ID: "c3", Function: openrouter.ToolCallFunction{Name: toolSearchByEmail, Arguments: "{not json"}},
			call("c4", "drop_table", map[string]string{}),
		),
		toolReply(submit()),
	}}

	_, err := newService(llm, customers(t), config.CustomerMatchConfig{Model: "m"}).match(testutil.SetupContext(), types.SuggestionSubjectContract, items())
	require.NoError(t, err)
	msgs := llm.requests[1].Messages
	results := map[string]string{}
	for _, m := range msgs {
		if m.Role == openrouter.RoleTool {
			results[m.ToolCallID] = m.Content[0].Text
		}
	}
	require.Contains(t, results["c1"], "2 to 100 characters")
	require.Contains(t, results["c2"], "customer not found")
	require.Contains(t, results["c3"], "invalid arguments")
	require.Contains(t, results["c4"], "unknown tool")
}

func TestMatch_SearchFailureAbortsTheRun(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{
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
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{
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
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{toolReply(submit())}}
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
		asked   string
		want    string
	}{
		{subject: types.SuggestionSubjectContract, learned: "Suppmayer GmbH", asked: "SUPPMAYER G.m.b.H", want: "cust_supp_us"},
		{subject: types.SuggestionSubjectBankPayment, learned: "NORTHWIND TRAD", asked: "NEFT/Northwind Trad", want: "cust_other"},
	} {
		t.Run(string(tt.subject), func(t *testing.T) {
			llm := &fakeLLM{configured: true}
			f := customers(t)
			f.learn(t, tt.learned, tt.subject, tt.want)

			got, err := newService(llm, f, config.CustomerMatchConfig{Model: "m"}).Suggest(testutil.SetupContext(),
				&CustomerRequest{Subject: tt.subject, Items: []*CustomerQuery{{Name: tt.asked}}})
			require.NoError(t, err)
			require.Empty(t, llm.requests)
			c := got[0].Customer
			require.Equal(t, tt.want, c.GetBestCustomerID())
			require.Equal(t, &suggestion.SuggestionEvidence{Source: types.SuggestionSourceRules, Confidence: 100, Signals: []string{SignalAlias},
				Reason: "A person confirmed this name for the customer"}, c.Candidates[0].Evidence)
		})
	}
}

// A contract's name never resolves by the exact-name rule: it goes to the agent even when one customer has it.
func TestSuggest_ContractNamesSkipTheExactNameRule(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{toolReply(submit())}}

	got, err := newService(llm, customers(t), config.CustomerMatchConfig{Model: "m"}).Suggest(testutil.SetupContext(),
		&CustomerRequest{Subject: types.SuggestionSubjectContract, Items: []*CustomerQuery{{Name: "Northwind Traders"}}})
	require.NoError(t, err)
	require.Len(t, llm.requests, 1)
	require.Empty(t, got[0].Customer.GetBestCustomerID())
}

// An alias of a customer that is no longer published resolves nothing: the item goes on to the agent.
func TestSuggest_AliasOfAnUnpublishedCustomerFallsBack(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{toolReply(submit())}}
	f := customers(t)
	f.learn(t, "Oldco", types.SuggestionSubjectContract, "cust_old")

	got, err := newService(llm, f, config.CustomerMatchConfig{Model: "m"}).Suggest(testutil.SetupContext(),
		&CustomerRequest{Subject: types.SuggestionSubjectContract, Items: []*CustomerQuery{{Name: "Oldco"}}})
	require.NoError(t, err)
	require.Len(t, llm.requests, 1)
	require.Empty(t, got[0].Customer.Candidates)
}
