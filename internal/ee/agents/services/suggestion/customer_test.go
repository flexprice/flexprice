package suggestion

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	cerrors "github.com/cockroachdb/errors"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/ee/agents/providers/openrouter"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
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
	customers []CustomerRecord
	nameCalls []string
	err       error
	emailErr  error
}

func (d *fakeDirectory) SearchByName(_ context.Context, query string, limit int) ([]CustomerRecord, error) {
	d.nameCalls = append(d.nameCalls, query)
	if d.err != nil {
		return nil, d.err
	}
	var out []CustomerRecord
	for _, c := range d.customers {
		if strings.Contains(strings.ToLower(c.Name), strings.ToLower(query)) && len(out) < limit {
			out = append(out, c)
		}
	}
	return out, nil
}

func (d *fakeDirectory) SearchByEmail(_ context.Context, value string, _ int) ([]CustomerRecord, error) {
	if d.emailErr != nil {
		return nil, d.emailErr
	}
	var out []CustomerRecord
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
			return &c, nil
		}
	}
	return nil, ierr.NewError("not found").Mark(ierr.ErrNotFound)
}

func directory() *fakeDirectory {
	return &fakeDirectory{customers: []CustomerRecord{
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

func submit(best *string, candidates ...matchCandidate) openrouter.ToolCall {
	return call("call_submit", toolSubmitMatch, submission{BestCustomerID: best, Candidates: candidates})
}

func strPtr(s string) *string { return &s }

func newService(llm *fakeLLM, cfg config.CustomerMatchConfig) *CustomerSuggestionService {
	return NewCustomerSuggestionService(llm, &config.Configuration{CustomerMatch: cfg}, logger.NewNoopLogger()).(*CustomerSuggestionService)
}

func request() *CustomerRequest {
	return &CustomerRequest{LegalName: "Süppmayer GmbH", BillingEmail: "finance@suppmayer.de"}
}

func TestMatch_SearchesThenSubmits(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{
		toolReply(call("c1", toolSearchByName, nameSearchArgs{Query: "Suppmayer"})),
		toolReply(call("c2", toolGetCustomer, getCustomerArgs{CustomerID: "cust_supp"})),
		toolReply(submit(strPtr("cust_supp"),
			matchCandidate{CustomerID: "cust_supp_us", Confidence: 45, Evidence: []string{SignalNameVariant}, Reason: "Same name, US entity"},
			matchCandidate{CustomerID: "cust_supp", Confidence: 93, Evidence: []string{SignalNameVariant, SignalEmailDomain}, Reason: "Name and domain match"},
		)),
	}}
	dir := directory()

	res, err := newService(llm, config.CustomerMatchConfig{Model: "match/model"}).match(context.Background(), request(), dir)
	require.NoError(t, err)
	require.Equal(t, "cust_supp", res.BestCustomerID)
	require.Equal(t, []string{"cust_supp", "cust_supp_us"}, []string{res.Candidates[0].CustomerID, res.Candidates[1].CustomerID})
	require.Equal(t, 3, res.Steps)
	require.Equal(t, 2, res.ToolCalls)
	require.Equal(t, 300, res.Usage.PromptTokens)
	require.InDelta(t, 0.003, res.Usage.CostUSD, 1e-9)
	require.Equal(t, []string{"Suppmayer"}, dir.nameCalls)

	first := llm.requests[0]
	require.Equal(t, "match/model", first.Model)
	require.Len(t, first.Tools, 4)
	require.Equal(t, openrouter.ToolChoiceRequired, first.ToolChoice.Mode)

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
		toolReply(submit(strPtr("cust_supp"),
			matchCandidate{CustomerID: "cust_supp", Confidence: 93, Evidence: []string{SignalEmailDomain}, Reason: "Name and domain match"},
			matchCandidate{CustomerID: "cust_supp_us", Confidence: 45, Evidence: []string{SignalNameVariant}, Reason: "US entity"},
		)),
	}}
	req := request()
	req.Directory = directory()

	got, err := newService(llm, config.CustomerMatchConfig{Model: "m"}).Suggest(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, &Suggestion{Type: TypeCustomer, Customer: &CustomerSuggestion{
		CustomerID: "cust_supp",
		Evidence: &SuggestionEvidence{Source: SourceAI, Model: "test/model", Steps: 2, Confidence: 93,
			Signals: []string{SignalEmailDomain}, Reason: "Name and domain match"},
		Candidates: []*CustomerCandidate{
			{CustomerID: "cust_supp", Name: "Suppmayer GmbH", Email: "billing@suppmayer.de", Evidence: &SuggestionEvidence{
				Source: SourceAI, Confidence: 93, Signals: []string{SignalEmailDomain}, Reason: "Name and domain match"}},
			{CustomerID: "cust_supp_us", Name: "Suppmayer Inc", Email: "ap@suppmayer.com", Evidence: &SuggestionEvidence{
				Source: SourceAI, Confidence: 45, Signals: []string{SignalNameVariant}, Reason: "US entity"}},
		},
	}}, got)

	_, err = newService(&fakeLLM{configured: true}, config.CustomerMatchConfig{Model: "m"}).Suggest(context.Background(), nil)
	require.Error(t, err)
}

func TestTypeAndSourceValidate(t *testing.T) {
	require.NoError(t, TypeCustomer.Validate())
	require.NoError(t, TypeInvoice.Validate())
	require.Error(t, Type("reminder").Validate())
	require.NoError(t, SourceAI.Validate())
	require.NoError(t, SourceRules.Validate())
	require.Error(t, Source("").Validate())
}

func TestMatch_DropsIDsTheToolsNeverReturned(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{
		toolReply(call("c1", toolSearchByName, nameSearchArgs{Query: "Northwind"})),
		toolReply(submit(strPtr("cust_invented"),
			matchCandidate{CustomerID: "cust_invented", Confidence: 99},
			matchCandidate{CustomerID: "cust_other", Confidence: 150, Evidence: []string{"made_up", SignalExactName, SignalExactName}},
		)),
	}}

	res, err := newService(llm, config.CustomerMatchConfig{Model: "m"}).match(context.Background(), request(), directory())
	require.NoError(t, err)
	require.Empty(t, res.BestCustomerID)
	require.Len(t, res.Candidates, 1)
	require.Equal(t, matchCandidate{CustomerID: "cust_other", Confidence: 100, Evidence: []string{SignalExactName}}, res.Candidates[0])
}

func TestMatch_NoMatchIsAValidAnswer(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{
		toolReply(call("c1", toolSearchByEmail, emailSearchArgs{EmailOrDomain: "nobody.io"})),
		toolReply(submit(nil)),
	}}

	res, err := newService(llm, config.CustomerMatchConfig{Model: "m"}).match(context.Background(), request(), directory())
	require.NoError(t, err)
	require.Empty(t, res.BestCustomerID)
	require.Empty(t, res.Candidates)
}

func TestMatch_ForcesSubmitWhenToolBudgetIsSpent(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{
		toolReply(call("c1", toolSearchByName, nameSearchArgs{Query: "Supp"}), call("c2", toolSearchByName, nameSearchArgs{Query: "mayer"})),
		toolReply(submit(nil)),
	}}

	_, err := newService(llm, config.CustomerMatchConfig{Model: "m", MaxToolCalls: 2}).match(context.Background(), request(), directory())
	require.NoError(t, err)
	require.Len(t, llm.requests, 2)
	require.Equal(t, toolSubmitMatch, llm.requests[1].ToolChoice.Function)
}

func TestMatch_StopsAfterMaxStepsWithOneForcedSubmit(t *testing.T) {
	llm := &fakeLLM{configured: true}

	_, err := newService(llm, config.CustomerMatchConfig{Model: "m", MaxSteps: 3}).match(context.Background(), request(), directory())
	require.Error(t, err, "a run that never submits is not a no-match answer")
	require.Len(t, llm.requests, 4)
	require.Equal(t, toolSubmitMatch, llm.requests[3].ToolChoice.Function)
	require.Equal(t, submitReminder, llm.requests[1].Messages[len(llm.requests[1].Messages)-1].Content[0].Text)
}

func TestMatch_ForcedSubmitAfterMaxStepsIsKept(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{
		{Model: "test/model", Content: "thinking"},
		toolReply(submit(nil)),
	}}

	res, err := newService(llm, config.CustomerMatchConfig{Model: "m", MaxSteps: 1}).match(context.Background(), request(), directory())
	require.NoError(t, err)
	require.Len(t, llm.requests, 2)
	require.Empty(t, res.Candidates)
}

func TestMatch_MalformedSubmissionIsAnError(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{
		toolReply(openrouter.ToolCall{ID: "s", Function: openrouter.ToolCallFunction{Name: toolSubmitMatch, Arguments: "{not json"}}),
	}}

	_, err := newService(llm, config.CustomerMatchConfig{Model: "m"}).match(context.Background(), request(), directory())
	require.Error(t, err)
}

func TestMatch_ParallelCallsStayWithinTheLookupBudget(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{
		toolReply(
			call("c1", toolSearchByName, nameSearchArgs{Query: "Supp"}),
			call("c2", toolSearchByName, nameSearchArgs{Query: "mayer"}),
			call("c3", toolSearchByName, nameSearchArgs{Query: "North"}),
		),
		toolReply(submit(nil)),
	}}
	dir := directory()

	res, err := newService(llm, config.CustomerMatchConfig{Model: "m", MaxToolCalls: 1}).match(context.Background(), request(), dir)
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
		toolReply(submit(nil)),
	}}

	_, err := newService(llm, config.CustomerMatchConfig{Model: "m"}).match(context.Background(), request(), directory())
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
		toolReply(submit(nil)),
	}}
	dir := directory()
	dir.err = errors.New("db down")

	_, err := newService(llm, config.CustomerMatchConfig{Model: "m"}).match(context.Background(), request(), dir)
	require.Error(t, err)
	require.True(t, ierr.IsDatabase(err))
	require.Len(t, llm.requests, 1, "a failed lookup is never sent to the model as an empty result")
}

func TestMatch_RefusedSearchGoesBackToTheModel(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{
		toolReply(call("c1", toolSearchByEmail, emailSearchArgs{EmailOrDomain: "gmail.com"})),
		toolReply(submit(nil)),
	}}
	dir := directory()
	dir.emailErr = ierr.NewError("unsupported email domain").
		WithHint("Search a company domain, not a free mail provider").
		Mark(ierr.ErrValidation)

	_, err := newService(llm, config.CustomerMatchConfig{Model: "m"}).match(context.Background(), request(), dir)
	require.NoError(t, err)
	msgs := llm.requests[1].Messages
	require.Contains(t, msgs[len(msgs)-1].Content[0].Text, "free mail provider")
}

func TestMatch_Errors(t *testing.T) {
	tests := []struct {
		name string
		llm  *fakeLLM
		req  *CustomerRequest
		dir  CustomerDirectory
		mark error
	}{
		{name: "nothing to match", llm: &fakeLLM{configured: true}, req: &CustomerRequest{BillingAddress: "Berlin"}, dir: directory(), mark: ierr.ErrValidation},
		{name: "not configured", llm: &fakeLLM{}, req: request(), dir: directory(), mark: ierr.ErrServiceUnavailable},
		{name: "no directory", llm: &fakeLLM{configured: true}, req: request(), dir: nil, mark: ierr.ErrInternal},
		{name: "provider error", llm: &fakeLLM{configured: true, err: ierr.NewError("x").Mark(ierr.ErrTooManyRequests)}, req: request(), dir: directory(), mark: ierr.ErrTooManyRequests},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := newService(tt.llm, config.CustomerMatchConfig{Model: "m"}).match(context.Background(), tt.req, tt.dir)
			require.Error(t, err)
			require.True(t, cerrors.Is(err, tt.mark), err.Error())
		})
	}
}

func TestMatch_FallsBackToClientDefaultModel(t *testing.T) {
	llm := &fakeLLM{configured: true, replies: []*openrouter.Response{toolReply(submit(nil))}}
	_, err := newService(llm, config.CustomerMatchConfig{}).match(context.Background(), request(), directory())
	require.NoError(t, err)
	require.Equal(t, "default/model", llm.requests[0].Model)
}

func TestTools_SchemasAreStrict(t *testing.T) {
	s := newService(&fakeLLM{}, config.CustomerMatchConfig{})
	for _, tool := range s.tools() {
		var schema map[string]any
		require.NoError(t, json.Unmarshal(tool.Function.Parameters, &schema))
		require.Equal(t, false, schema["additionalProperties"], tool.Function.Name)
		require.Len(t, schema["required"], len(schema["properties"].(map[string]any)), tool.Function.Name)
		require.True(t, tool.Function.Strict)
	}
}
