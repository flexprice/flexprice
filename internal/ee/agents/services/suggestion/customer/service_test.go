package customer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	cerrors "github.com/cockroachdb/errors"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/ee/agents/providers/openrouter"
	"github.com/flexprice/flexprice/internal/ee/agents/services/suggestion"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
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

type fakeDirectory struct {
	customers    []*CustomerRecord
	nameCalls    []string
	resolveCalls [][]string
	err          error
	emailErr     error
}

func (d *fakeDirectory) Resolve(_ context.Context, names []string) (map[string]*CustomerRecord, error) {
	d.resolveCalls = append(d.resolveCalls, names)
	out := map[string]*CustomerRecord{}
	for _, name := range names {
		var found []*CustomerRecord
		for _, c := range d.customers {
			if strings.ToUpper(c.Name) == name {
				found = append(found, c)
			}
		}
		if len(found) == 1 {
			out[name] = found[0]
		}
	}
	return out, nil
}

func (d *fakeDirectory) SearchByName(_ context.Context, query string, limit int) ([]*CustomerRecord, error) {
	d.nameCalls = append(d.nameCalls, query)
	if d.err != nil {
		return nil, d.err
	}
	var out []*CustomerRecord
	for _, c := range d.customers {
		if strings.Contains(strings.ToLower(c.Name), strings.ToLower(query)) && len(out) < limit {
			out = append(out, c)
		}
	}
	return out, nil
}

func (d *fakeDirectory) SearchByEmail(_ context.Context, value string, _ int) ([]*CustomerRecord, error) {
	if d.emailErr != nil {
		return nil, d.emailErr
	}
	var out []*CustomerRecord
	for _, c := range d.customers {
		if c.Email == value || strings.HasSuffix(c.Email, "@"+value) {
			out = append(out, c)
		}
	}
	return out, nil
}

func (d *fakeDirectory) Get(_ context.Context, id string) (*CustomerRecord, error) {
	for _, c := range d.customers {
		if c.ID == id {
			return c, nil
		}
	}
	return nil, ierr.NewError("not found").Mark(ierr.ErrNotFound)
}

func directory() *fakeDirectory {
	return &fakeDirectory{customers: []*CustomerRecord{
		{ID: "cust_supp", Name: "Suppmayer GmbH", Email: "billing@suppmayer.de", Country: "DE"},
		{ID: "cust_supp_us", Name: "Suppmayer Inc", Email: "ap@suppmayer.com", Country: "US"},
		{ID: "cust_other", Name: "Northwind Traders"},
	}}
}

func call(id, name string, args any) openrouter.ToolCall {
	b, _ := json.Marshal(args)
	return openrouter.ToolCall{ID: id, Type: openrouter.ToolTypeFunction, Function: openrouter.ToolCallFunction{Name: name, Arguments: string(b)}}
}

func toolReply(calls ...openrouter.ToolCall) *openrouter.Response {
	return &openrouter.Response{Model: "test/model", ToolCalls: calls, FinishReason: openrouter.FinishReasonToolCalls,
		Usage: &openrouter.Usage{PromptTokens: 100, CompletionTokens: 10, CostUSD: 0.001}}
}

func submit(results ...*refSubmission) openrouter.ToolCall {
	return call("call_submit", toolSubmitMatch, submission{Results: results})
}

func result(ref string, best *string, candidates ...*matchCandidate) *refSubmission {
	return &refSubmission{Ref: ref, BestCustomerID: best, Candidates: candidates}
}

func strPtr(s string) *string { return &s }

func newService(llm *fakeLLM, dir CustomerDirectory, cfg config.CustomerMatchConfig) *CustomerSuggestionService {
	return NewCustomerSuggestionService(llm, dir, &config.Configuration{CustomerMatch: cfg}, logger.NewNoopLogger()).(*CustomerSuggestionService)
}

func items() []*CustomerQuery {
	return []*CustomerQuery{{Ref: "r1", Name: "Süppmayer GmbH", Email: "finance@suppmayer.de"}}
}

func TestMatch_SearchesThenSubmits(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{
		toolReply(call("c1", toolSearchByName, nameSearchArgs{Query: "Suppmayer"})),
		toolReply(call("c2", toolGetCustomer, getCustomerArgs{CustomerID: "cust_supp"})),
		toolReply(submit(result("r1", strPtr("cust_supp"),
			&matchCandidate{CustomerID: "cust_supp_us", Confidence: 45, Signals: []string{SignalNameVariant}, Reason: "Same name, US entity"},
			&matchCandidate{CustomerID: "cust_supp", Confidence: 93, Signals: []string{SignalNameVariant, SignalEmailDomain}, Reason: "Name and domain match"},
		))),
	}}
	dir := directory()

	res, err := newService(llm, dir, config.CustomerMatchConfig{Model: "match/model"}).match(context.Background(), types.SuggestionSubjectContract, items())
	require.NoError(t, err)
	m := res.Matches["r1"]
	require.Equal(t, "cust_supp", m.BestCustomerID)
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
	require.JSONEq(t, `[{"ref":"r1","name":"Süppmayer GmbH","email":"finance@suppmayer.de"}]`, first.Messages[1].Content[0].Text)

	last := llm.requests[2].Messages
	toolMsg := last[len(last)-1]
	require.Equal(t, openrouter.RoleTool, toolMsg.Role)
	require.Equal(t, "c2", toolMsg.ToolCallID)
	require.Contains(t, toolMsg.Content[0].Text, `"id":"cust_supp"`)
}

// Suggest returns the agent's candidates with the names and emails the tools returned, and its best pick.
func TestSuggest_ReturnsTheCustomerSuggestion(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{
		toolReply(call("c1", toolSearchByName, nameSearchArgs{Query: "Suppmayer"})),
		toolReply(submit(result("r1", strPtr("cust_supp"),
			&matchCandidate{CustomerID: "cust_supp", Confidence: 93, Signals: []string{SignalEmailDomain}, Reason: "Name and domain match"},
			&matchCandidate{CustomerID: "cust_supp_us", Confidence: 45, Signals: []string{SignalNameVariant}, Reason: "US entity"},
		))),
	}}
	req := &CustomerRequest{Subject: types.SuggestionSubjectContract, Items: items()}

	got, err := newService(llm, directory(), config.CustomerMatchConfig{Model: "m"}).Suggest(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, []*suggestion.Suggestion{{Ref: "r1", Type: types.SuggestionTypeCustomer, Customer: &suggestion.CustomerSuggestion{
		CustomerID: "cust_supp",
		Evidence: &suggestion.SuggestionEvidence{Source: types.SuggestionSourceAI, Model: "test/model", Steps: 2, Confidence: 93,
			Signals: []string{SignalEmailDomain}, Reason: "Name and domain match"},
		Candidates: []*suggestion.CustomerCandidate{
			{CustomerID: "cust_supp", Name: "Suppmayer GmbH", Email: "billing@suppmayer.de", Evidence: &suggestion.SuggestionEvidence{
				Source: types.SuggestionSourceAI, Confidence: 93, Signals: []string{SignalEmailDomain}, Reason: "Name and domain match"}},
			{CustomerID: "cust_supp_us", Name: "Suppmayer Inc", Email: "ap@suppmayer.com", Evidence: &suggestion.SuggestionEvidence{
				Source: types.SuggestionSourceAI, Confidence: 45, Signals: []string{SignalNameVariant}, Reason: "US entity"}},
		},
	}}}, got)
}

// Names one customer has exactly are resolved by rule; only the rest reach the agent, and a ref the agent
// leaves out gets no pick.
func TestSuggest_ResolvesExactNamesWithoutTheAgent(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{
		toolReply(call("c1", toolSearchByName, nameSearchArgs{Query: "Northwind"})),
		toolReply(submit(result("p2", strPtr("cust_other"), &matchCandidate{CustomerID: "cust_other", Confidence: 80, Reason: "Name variant"}))),
	}}
	dir := directory()
	req := &CustomerRequest{Subject: types.SuggestionSubjectBankPayment, Items: []*CustomerQuery{
		{Ref: "p1", Name: "NEFT/SUPPMAYER GMBH"},
		{Ref: "p2", Name: "NORTHWIND TRAD", Amount: decimal.NewFromInt(500)},
		{Ref: "p3", Name: "Suppmayer GmbH."},
		{Ref: "p4", Narration: "INV 42 PAYMENT"},
	}}

	got, err := newService(llm, dir, config.CustomerMatchConfig{Model: "m"}).Suggest(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, [][]string{{"SUPPMAYER GMBH", "NORTHWIND TRAD"}}, dir.resolveCalls)

	rules := &suggestion.SuggestionEvidence{Source: types.SuggestionSourceRules, Confidence: 100, Signals: []string{SignalExactName},
		Reason: "The name matches one customer exactly"}
	resolved := func(ref string) *suggestion.Suggestion {
		return &suggestion.Suggestion{Ref: ref, Type: types.SuggestionTypeCustomer, Customer: &suggestion.CustomerSuggestion{
			CustomerID: "cust_supp", Evidence: rules,
			Candidates: []*suggestion.CustomerCandidate{{CustomerID: "cust_supp", Name: "Suppmayer GmbH", Email: "billing@suppmayer.de", Evidence: rules}},
		}}
	}
	require.Equal(t, []string{"p1", "p2", "p3", "p4"}, []string{got[0].Ref, got[1].Ref, got[2].Ref, got[3].Ref})
	require.Equal(t, resolved("p1"), got[0])
	require.Equal(t, resolved("p3"), got[2])
	require.Equal(t, "cust_other", got[1].Customer.CustomerID)
	require.Equal(t, types.SuggestionSourceAI, got[1].Customer.Evidence.Source)
	require.Equal(t, &suggestion.CustomerSuggestion{
		Evidence:   &suggestion.SuggestionEvidence{Source: types.SuggestionSourceAI, Model: "test/model", Steps: 2},
		Candidates: []*suggestion.CustomerCandidate{},
	}, got[3].Customer)

	require.Len(t, llm.requests, 2)
	require.Equal(t, basePrompt+subjectPrompts[types.SuggestionSubjectBankPayment], llm.requests[0].Messages[0].Content[0].Text)
	require.JSONEq(t, `[{"ref":"p2","name":"NORTHWIND TRAD","amount":"500"},{"ref":"p4","narration":"INV 42 PAYMENT"}]`,
		llm.requests[0].Messages[1].Content[0].Text)
}

func TestSuggest_SendsUnresolvedItemsInChunks(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{toolReply(submit()), toolReply(submit())}}
	req := &CustomerRequest{Subject: types.SuggestionSubjectBankPayment}
	for i := range chunkSize + 1 {
		req.Items = append(req.Items, &CustomerQuery{Ref: fmt.Sprintf("p%d", i), Name: fmt.Sprintf("Payer %d", i)})
	}

	got, err := newService(llm, directory(), config.CustomerMatchConfig{Model: "m"}).Suggest(context.Background(), req)
	require.NoError(t, err)
	require.Len(t, got, chunkSize+1)
	require.Len(t, llm.requests, 2)
	var first, second []*CustomerQuery
	require.NoError(t, json.Unmarshal([]byte(llm.requests[0].Messages[1].Content[0].Text), &first))
	require.NoError(t, json.Unmarshal([]byte(llm.requests[1].Messages[1].Content[0].Text), &second))
	require.Len(t, first, chunkSize)
	require.Equal(t, fmt.Sprintf("p%d", chunkSize), second[0].Ref)
}

func TestSuggest_Errors(t *testing.T) {
	ok := func() []*CustomerQuery { return []*CustomerQuery{{Ref: "r1", Name: "Northwind"}} }
	tests := []struct {
		name  string
		llm   *fakeLLM
		req   *CustomerRequest
		mark  error
		noDir bool
	}{
		{name: "nil request", llm: &fakeLLM{configured: true}, req: nil, mark: ierr.ErrInternal},
		{name: "no directory", llm: &fakeLLM{configured: true}, req: &CustomerRequest{Subject: types.SuggestionSubjectContract, Items: ok()}, mark: ierr.ErrInternal, noDir: true},
		{name: "unknown subject", llm: &fakeLLM{configured: true}, req: &CustomerRequest{Subject: "invoice", Items: ok()}, mark: ierr.ErrValidation},
		{name: "no items", llm: &fakeLLM{configured: true}, req: &CustomerRequest{Subject: types.SuggestionSubjectContract}, mark: ierr.ErrValidation},
		{name: "duplicate ref", llm: &fakeLLM{configured: true}, req: &CustomerRequest{Subject: types.SuggestionSubjectContract,
			Items: append(ok(), ok()...)}, mark: ierr.ErrValidation},
		{name: "nothing to match", llm: &fakeLLM{configured: true}, req: &CustomerRequest{Subject: types.SuggestionSubjectContract,
			Items: []*CustomerQuery{{Ref: "r1", Address: "Berlin"}}}, mark: ierr.ErrValidation},
		{name: "not configured", llm: &fakeLLM{}, req: &CustomerRequest{Subject: types.SuggestionSubjectContract, Items: ok()}, mark: ierr.ErrServiceUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var dir CustomerDirectory = directory()
			if tt.noDir {
				dir = nil
			}
			_, err := newService(tt.llm, dir, config.CustomerMatchConfig{Model: "m"}).Suggest(context.Background(), tt.req)
			require.Error(t, err)
			require.True(t, cerrors.Is(err, tt.mark), err.Error())
		})
	}
}

func TestSuggest_ResolvedItemsNeedNoAgent(t *testing.T) {
	llm := &fakeLLM{}
	req := &CustomerRequest{Subject: types.SuggestionSubjectBankPayment, Items: []*CustomerQuery{{Ref: "p1", Name: "UPI-Northwind Traders"}}}

	got, err := newService(llm, directory(), config.CustomerMatchConfig{Model: "m"}).Suggest(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, "cust_other", got[0].Customer.CustomerID)
	require.Empty(t, llm.requests)
}

func TestNormalizeName(t *testing.T) {
	s := newService(&fakeLLM{}, directory(), config.CustomerMatchConfig{})
	for in, want := range map[string]string{
		"NEFT/ACME-Corp.":       "ACME CORP",
		"upi  imps Acme":        "ACME",
		"Müller & Söhne":        "MÜLLER SÖHNE",
		"RTGS":                  "",
		"Acme UPI Payments Ltd": "ACME UPI PAYMENTS LTD",
	} {
		require.Equal(t, want, s.normalizeName(types.SuggestionSubjectBankPayment, in), in)
	}
	// A contract's name is the customer's own: a leading rail word is part of it.
	require.Equal(t, "UPI ACME", s.normalizeName(types.SuggestionSubjectContract, "UPI Acme"))
}

func TestMatch_PaddedRefDoesNotTakeTheRealRefsAnswer(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{
		toolReply(call("c1", toolSearchByName, nameSearchArgs{Query: "Suppmayer"})),
		toolReply(submit(
			result(" r1 ", strPtr("cust_supp_us"), &matchCandidate{CustomerID: "cust_supp_us", Confidence: 60}),
			result("r1", strPtr("cust_supp"), &matchCandidate{CustomerID: "cust_supp", Confidence: 90}),
		)),
	}}

	res, err := newService(llm, directory(), config.CustomerMatchConfig{Model: "m"}).match(context.Background(), types.SuggestionSubjectContract, items())
	require.NoError(t, err)
	require.Equal(t, "cust_supp", res.Matches["r1"].BestCustomerID)

	llm = &fakeLLM{configured: true, replies: []*openrouter.Response{
		toolReply(call("c1", toolSearchByName, nameSearchArgs{Query: "Suppmayer"})),
		toolReply(submit(result(" r1 ", strPtr("cust_supp"), &matchCandidate{CustomerID: "cust_supp", Confidence: 90}))),
	}}
	res, err = newService(llm, directory(), config.CustomerMatchConfig{Model: "m"}).match(context.Background(), types.SuggestionSubjectContract, items())
	require.NoError(t, err)
	require.Equal(t, "cust_supp", res.Matches["r1"].BestCustomerID, "a padded answer still fills the one ref it trims to")
}

func TestMatch_KeepsOnlyRefsFromTheChunk(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{
		toolReply(call("c1", toolSearchByName, nameSearchArgs{Query: "Suppmayer"})),
		toolReply(submit(
			result("r1", strPtr("cust_supp"), &matchCandidate{CustomerID: "cust_supp", Confidence: 90}),
			result("r1", strPtr("cust_supp_us"), &matchCandidate{CustomerID: "cust_supp_us", Confidence: 95}),
			result("r9", strPtr("cust_supp"), &matchCandidate{CustomerID: "cust_supp", Confidence: 90}),
			nil,
		)),
	}}

	res, err := newService(llm, directory(), config.CustomerMatchConfig{Model: "m"}).match(context.Background(), types.SuggestionSubjectContract, items())
	require.NoError(t, err)
	require.Equal(t, []string{"r1"}, lo.Keys(res.Matches))
	require.Equal(t, "cust_supp", res.Matches["r1"].BestCustomerID, "the first answer for a ref stands")
}

func TestMatch_DropsIDsTheToolsNeverReturned(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{
		toolReply(call("c1", toolSearchByName, nameSearchArgs{Query: "Northwind"})),
		toolReply(submit(result("r1", strPtr("cust_invented"),
			&matchCandidate{CustomerID: "cust_invented", Confidence: 99},
			&matchCandidate{CustomerID: "cust_other", Confidence: 150, Signals: []string{"made_up", SignalExactName, SignalExactName}},
		))),
	}}

	res, err := newService(llm, directory(), config.CustomerMatchConfig{Model: "m"}).match(context.Background(), types.SuggestionSubjectContract, items())
	require.NoError(t, err)
	m := res.Matches["r1"]
	require.Empty(t, m.BestCustomerID)
	require.Len(t, m.Candidates, 1)
	require.Equal(t, &matchCandidate{CustomerID: "cust_other", Confidence: 100, Signals: []string{SignalExactName}}, m.Candidates[0])
}

func TestMatch_NoMatchIsAValidAnswer(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{
		toolReply(call("c1", toolSearchByEmail, emailSearchArgs{EmailOrDomain: "nobody.io"})),
		toolReply(submit(result("r1", nil))),
	}}

	res, err := newService(llm, directory(), config.CustomerMatchConfig{Model: "m"}).match(context.Background(), types.SuggestionSubjectContract, items())
	require.NoError(t, err)
	require.Empty(t, res.Matches["r1"].BestCustomerID)
	require.Empty(t, res.Matches["r1"].Candidates)
}

func TestMatch_ForcesSubmitWhenToolBudgetIsSpent(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{
		toolReply(call("c1", toolSearchByName, nameSearchArgs{Query: "Supp"}), call("c2", toolSearchByName, nameSearchArgs{Query: "mayer"})),
		toolReply(submit()),
	}}

	_, err := newService(llm, directory(), config.CustomerMatchConfig{Model: "m", MaxToolCalls: 2}).match(context.Background(), types.SuggestionSubjectContract, items())
	require.NoError(t, err)
	require.Len(t, llm.requests, 2)
	require.Equal(t, toolSubmitMatch, llm.requests[1].ToolChoice.Function)
}

func TestMatch_StopsAfterMaxStepsWithOneForcedSubmit(t *testing.T) {
	llm := &fakeLLM{configured: true}

	_, err := newService(llm, directory(), config.CustomerMatchConfig{Model: "m", MaxSteps: 3}).match(context.Background(), types.SuggestionSubjectContract, items())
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

	res, err := newService(llm, directory(), config.CustomerMatchConfig{Model: "m", MaxSteps: 1}).match(context.Background(), types.SuggestionSubjectContract, items())
	require.NoError(t, err)
	require.Len(t, llm.requests, 2)
	require.Empty(t, res.Matches)
}

func TestMatch_MalformedSubmissionIsAnError(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{
		toolReply(openrouter.ToolCall{ID: "s", Function: openrouter.ToolCallFunction{Name: toolSubmitMatch, Arguments: "{not json"}}),
	}}

	_, err := newService(llm, directory(), config.CustomerMatchConfig{Model: "m"}).match(context.Background(), types.SuggestionSubjectContract, items())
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
	dir := directory()

	res, err := newService(llm, dir, config.CustomerMatchConfig{Model: "m", MaxToolCalls: 1}).match(context.Background(), types.SuggestionSubjectContract, items())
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

	_, err := newService(llm, directory(), config.CustomerMatchConfig{Model: "m"}).match(context.Background(), types.SuggestionSubjectContract, items())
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
	dir := directory()
	dir.err = errors.New("db down")

	_, err := newService(llm, dir, config.CustomerMatchConfig{Model: "m"}).match(context.Background(), types.SuggestionSubjectContract, items())
	require.Error(t, err)
	require.True(t, ierr.IsDatabase(err))
	require.Len(t, llm.requests, 1, "a failed lookup is never sent to the model as an empty result")
}

func TestMatch_RefusedSearchGoesBackToTheModel(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{
		toolReply(call("c1", toolSearchByEmail, emailSearchArgs{EmailOrDomain: "gmail.com"})),
		toolReply(submit()),
	}}
	dir := directory()
	dir.emailErr = ierr.NewError("unsupported email domain").
		WithHint("Search a company domain, not a free mail provider").
		Mark(ierr.ErrValidation)

	_, err := newService(llm, dir, config.CustomerMatchConfig{Model: "m"}).match(context.Background(), types.SuggestionSubjectContract, items())
	require.NoError(t, err)
	msgs := llm.requests[1].Messages
	require.Contains(t, msgs[len(msgs)-1].Content[0].Text, "free mail provider")
}

func TestMatch_ProviderErrorIsReturned(t *testing.T) {
	llm := &fakeLLM{configured: true, err: ierr.NewError("x").Mark(ierr.ErrTooManyRequests)}
	_, err := newService(llm, directory(), config.CustomerMatchConfig{Model: "m"}).match(context.Background(), types.SuggestionSubjectContract, items())
	require.True(t, cerrors.Is(err, ierr.ErrTooManyRequests))
}

func TestMatch_FallsBackToClientDefaultModel(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{toolReply(submit())}}
	_, err := newService(llm, directory(), config.CustomerMatchConfig{}).match(context.Background(), types.SuggestionSubjectContract, items())
	require.NoError(t, err)
	require.Equal(t, "default/model", llm.requests[0].Model)
}

func TestTools_SchemasAreStrict(t *testing.T) {
	s := newService(&fakeLLM{}, directory(), config.CustomerMatchConfig{})
	for _, tool := range s.tools() {
		var schema map[string]any
		require.NoError(t, json.Unmarshal(tool.Function.Parameters, &schema))
		require.Equal(t, false, schema["additionalProperties"], tool.Function.Name)
		require.Len(t, schema["required"], len(schema["properties"].(map[string]any)), tool.Function.Name)
		require.True(t, tool.Function.Strict)
	}
}
