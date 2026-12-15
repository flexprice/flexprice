package customer

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/ee/agents/providers/openrouter"
	"github.com/flexprice/flexprice/internal/ee/agents/services/suggestion"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

type CustomerSuggestionService struct {
	client       openrouter.OpenRouterClient
	directory    CustomerDirectory
	logger       *logger.Logger
	model        string
	maxSteps     int
	maxToolCalls int
	timeout      time.Duration
}

// NewCustomerSuggestionService matches against directory, the caller's read-only view of its customers.
func NewCustomerSuggestionService(client openrouter.OpenRouterClient, directory CustomerDirectory, cfg *config.Configuration, logger *logger.Logger) suggestion.SuggestionService[*CustomerRequest] {
	s := &CustomerSuggestionService{
		client:       client,
		directory:    directory,
		logger:       logger,
		maxSteps:     defaultMaxSteps,
		maxToolCalls: defaultMaxToolCalls,
		timeout:      defaultTimeout,
	}
	if cfg == nil {
		return s
	}
	m := cfg.CustomerMatch
	s.model = strings.TrimSpace(m.Model)
	if m.MaxSteps > 0 {
		s.maxSteps = m.MaxSteps
	}
	if m.MaxToolCalls > 0 {
		s.maxToolCalls = m.MaxToolCalls
	}
	if m.TimeoutSeconds > 0 {
		s.timeout = time.Duration(m.TimeoutSeconds) * time.Second
	}
	return s
}

func (s *CustomerSuggestionService) Type() types.SuggestionType {
	return types.SuggestionTypeCustomer
}

func (s *CustomerSuggestionService) IsConfigured() bool {
	return s.client != nil && s.client.IsConfigured() && s.modelName() != ""
}

// Suggest returns one suggestion per item, in item order. Names that match exactly one customer are
// resolved by rule; the rest go to the matching agent in chunks.
func (s *CustomerSuggestionService) Suggest(ctx context.Context, req *CustomerRequest) ([]*suggestion.Suggestion, error) {
	if err := s.validateRequest(req); err != nil {
		return nil, err
	}

	names := lo.Uniq(lo.FilterMap(req.Items, func(q *CustomerQuery, _ int) (string, bool) {
		name := s.normalizeName(req.Subject, q.Name)
		return name, name != ""
	}))
	resolved := map[string]*CustomerRecord{}
	if len(names) > 0 {
		var err error
		if resolved, err = s.directory.Resolve(ctx, names); err != nil {
			return nil, ierr.WithError(err).
				WithHint("Customer lookup failed").
				Mark(ierr.ErrDatabase)
		}
	}

	byRef := map[string]*suggestion.Suggestion{}
	pending := []*CustomerQuery{}
	for _, q := range req.Items {
		record := resolved[s.normalizeName(req.Subject, q.Name)]
		if record == nil {
			pending = append(pending, q)
			continue
		}
		evidence := &suggestion.SuggestionEvidence{
			Source:     types.SuggestionSourceRules,
			Confidence: maxConfidence,
			Signals:    []string{SignalExactName},
			Reason:     "The name matches one customer exactly",
		}
		byRef[q.Ref] = &suggestion.Suggestion{Ref: q.Ref, Type: types.SuggestionTypeCustomer, Customer: &suggestion.CustomerSuggestion{
			CustomerID: record.ID,
			Evidence:   evidence,
			Candidates: []*suggestion.CustomerCandidate{{CustomerID: record.ID, Name: record.Name, Email: record.Email, Evidence: evidence}},
		}}
	}

	if len(pending) > 0 && !s.IsConfigured() {
		return nil, ierr.NewError("customer matching not configured").
			WithHint("AI customer matching is not configured on this server").
			Mark(ierr.ErrServiceUnavailable)
	}
	for _, chunk := range lo.Chunk(pending, chunkSize) {
		res, err := s.match(ctx, req.Subject, chunk)
		if err != nil {
			return nil, err
		}
		for _, q := range chunk {
			byRef[q.Ref] = s.aiSuggestion(q.Ref, res)
		}
	}

	return lo.Map(req.Items, func(q *CustomerQuery, _ int) *suggestion.Suggestion { return byRef[q.Ref] }), nil
}

// aiSuggestion turns the agent's answer for one ref into a suggestion; a ref it did not answer gets no pick.
func (s *CustomerSuggestionService) aiSuggestion(ref string, res *matchResult) *suggestion.Suggestion {
	customer := &suggestion.CustomerSuggestion{
		Evidence:   &suggestion.SuggestionEvidence{Source: types.SuggestionSourceAI, Model: res.Model, Steps: res.Steps},
		Candidates: []*suggestion.CustomerCandidate{},
	}
	m := res.Matches[ref]
	if m == nil {
		return &suggestion.Suggestion{Ref: ref, Type: types.SuggestionTypeCustomer, Customer: customer}
	}
	for _, c := range m.Candidates {
		evidence := &suggestion.SuggestionEvidence{Source: types.SuggestionSourceAI, Confidence: c.Confidence, Signals: c.Signals, Reason: c.Reason}
		record := res.records[c.CustomerID]
		customer.Candidates = append(customer.Candidates, &suggestion.CustomerCandidate{
			CustomerID: c.CustomerID,
			Name:       record.Name,
			Email:      record.Email,
			Evidence:   evidence,
		})
		if c.CustomerID == m.BestCustomerID {
			customer.CustomerID = c.CustomerID
			customer.Evidence.Confidence = evidence.Confidence
			customer.Evidence.Signals = evidence.Signals
			customer.Evidence.Reason = evidence.Reason
		}
	}
	return &suggestion.Suggestion{Ref: ref, Type: types.SuggestionTypeCustomer, Customer: customer}
}

// match runs the agent over one chunk of items. The lookup budget is per item.
func (s *CustomerSuggestionService) match(ctx context.Context, subject types.SuggestionSubject, items []*CustomerQuery) (*matchResult, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	run := &matchRun{
		messages:     []openrouter.Message{s.textMessage(openrouter.RoleSystem, basePrompt+subjectPrompts[subject]), s.textMessage(openrouter.RoleUser, s.userPrompt(items))},
		refs:         lo.Map(items, func(q *CustomerQuery, _ int) string { return q.Ref }),
		maxToolCalls: s.maxToolCalls * len(items),
		seen:         map[string]*CustomerRecord{},
		result:       &matchResult{Matches: map[string]*refMatch{}, Usage: &openrouter.Usage{}},
	}

	for run.result.Steps < s.maxSteps {
		choice := openrouter.ToolChoice{Mode: openrouter.ToolChoiceRequired}
		if run.result.ToolCalls >= run.maxToolCalls {
			choice = openrouter.ToolChoice{Function: toolSubmitMatch}
		}
		done, err := s.step(ctx, run, choice)
		if err != nil {
			return nil, err
		}
		if done {
			return s.finish(ctx, run), nil
		}
	}

	done, err := s.step(ctx, run, openrouter.ToolChoice{Function: toolSubmitMatch})
	if err != nil {
		return nil, err
	}
	if !done {
		return nil, ierr.NewError("model did not submit a customer match").
			WithHint("The AI did not finish matching the customer").
			Mark(ierr.ErrHTTPClient)
	}
	return s.finish(ctx, run), nil
}

type matchRun struct {
	messages     []openrouter.Message
	refs         []string
	maxToolCalls int
	seen         map[string]*CustomerRecord
	result       *matchResult
}

// step sends one turn to the model and runs the tools it calls. It reports done once submit_match is called.
func (s *CustomerSuggestionService) step(ctx context.Context, run *matchRun, choice openrouter.ToolChoice) (bool, error) {
	resp, err := s.client.Complete(ctx, &openrouter.Request{
		Model:      s.modelName(),
		Messages:   run.messages,
		Tools:      s.tools(),
		ToolChoice: &choice,
	})
	if err != nil {
		return false, err
	}
	run.result.Steps++
	run.result.Model = resp.Model
	s.addUsage(run.result.Usage, resp.Usage)

	if len(resp.ToolCalls) == 0 {
		run.messages = append(run.messages,
			s.textMessage(openrouter.RoleAssistant, resp.Content),
			s.textMessage(openrouter.RoleUser, submitReminder))
		return false, nil
	}

	run.messages = append(run.messages, openrouter.Message{Role: openrouter.RoleAssistant, ToolCalls: resp.ToolCalls})
	for _, call := range resp.ToolCalls {
		if call.Function.Name == toolSubmitMatch {
			if err := s.applySubmission(run, call.Function.Arguments); err != nil {
				return false, err
			}
			return true, nil
		}
		output := budgetSpentOutput
		if run.result.ToolCalls < run.maxToolCalls {
			run.result.ToolCalls++
			if output, err = s.runTool(ctx, call, run.seen); err != nil {
				return false, err
			}
		}
		run.messages = append(run.messages, openrouter.Message{
			Role:       openrouter.RoleTool,
			ToolCallID: call.ID,
			Content:    []openrouter.ContentPart{{Type: openrouter.ContentTypeText, Text: output}},
		})
	}
	return false, nil
}

// applySubmission keeps only candidates the tools actually returned, so the model cannot invent ids,
// and only refs from the chunk.
func (s *CustomerSuggestionService) applySubmission(run *matchRun, arguments string) error {
	var sub submission
	if err := json.Unmarshal([]byte(arguments), &sub); err != nil {
		return ierr.WithError(err).
			WithHint("The AI returned an invalid customer match").
			Mark(ierr.ErrHTTPClient)
	}

	results := lo.Compact(sub.Results)
	// Exact refs first, so an answer for a padded ref cannot take the place of the real ref's answer.
	for _, exact := range []bool{true, false} {
		for _, r := range results {
			ref, ok := s.chunkRef(run.refs, r.Ref, exact)
			if !ok || run.result.Matches[ref] != nil {
				continue
			}
			run.result.Matches[ref] = s.toRefMatch(run, r)
		}
	}
	return nil
}

// chunkRef finds the chunk's ref an answer is for: the same ref, or when not exact the one ref equal to it once
// trimmed.
func (s *CustomerSuggestionService) chunkRef(refs []string, answered string, exact bool) (string, bool) {
	if exact {
		return answered, lo.Contains(refs, answered)
	}
	trimmed := lo.Filter(refs, func(ref string, _ int) bool { return strings.TrimSpace(ref) == strings.TrimSpace(answered) })
	if len(trimmed) != 1 {
		return "", false
	}
	return trimmed[0], true
}

func (s *CustomerSuggestionService) toRefMatch(run *matchRun, r *refSubmission) *refMatch {
	byID := map[string]*matchCandidate{}
	for _, c := range r.Candidates {
		if c == nil {
			continue
		}
		id := strings.TrimSpace(c.CustomerID)
		if _, ok := run.seen[id]; !ok {
			continue
		}
		c.CustomerID = id
		c.Confidence = max(0, min(maxConfidence, c.Confidence))
		c.Signals = lo.Uniq(lo.Filter(c.Signals, func(e string, _ int) bool { return lo.Contains(customerSignals, e) }))
		c.Reason = strings.TrimSpace(c.Reason)
		if prev, ok := byID[id]; !ok || c.Confidence > prev.Confidence {
			byID[id] = c
		}
	}
	candidates := lo.Values(byID)
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].Confidence != candidates[j].Confidence {
			return candidates[i].Confidence > candidates[j].Confidence
		}
		return candidates[i].CustomerID < candidates[j].CustomerID
	})
	if len(candidates) > maxCandidates {
		candidates = candidates[:maxCandidates]
	}

	m := &refMatch{Candidates: candidates}
	if r.BestCustomerID != nil {
		best := strings.TrimSpace(*r.BestCustomerID)
		if _, ok := byID[best]; ok {
			m.BestCustomerID = best
		}
	}
	return m
}

func (s *CustomerSuggestionService) finish(ctx context.Context, run *matchRun) *matchResult {
	run.result.records = run.seen
	s.logger.Info(ctx, "customer match finished",
		"model", run.result.Model,
		"steps", run.result.Steps,
		"tool_calls", run.result.ToolCalls,
		"items", len(run.refs),
		"answered", len(run.result.Matches))
	return run.result
}

func (s *CustomerSuggestionService) validateRequest(req *CustomerRequest) error {
	if req == nil || s.directory == nil {
		return ierr.NewError("customer directory is required").
			WithHint("Customer matching is not set up").
			Mark(ierr.ErrInternal)
	}
	if err := req.Subject.Validate(); err != nil {
		return err
	}
	if len(req.Items) == 0 {
		return ierr.NewError("items are required").
			WithHint("There is nothing to match").
			Mark(ierr.ErrValidation)
	}
	refs := map[string]bool{}
	for _, q := range req.Items {
		if q == nil || strings.TrimSpace(q.Ref) == "" || refs[q.Ref] {
			return ierr.NewError("every item needs a unique ref").
				WithHint("Each item to match needs its own reference").
				Mark(ierr.ErrValidation)
		}
		refs[q.Ref] = true
		if strings.TrimSpace(q.Name) == "" && strings.TrimSpace(q.Email) == "" && strings.TrimSpace(q.Narration) == "" {
			return ierr.NewErrorf("item %q has no name, email or narration", q.Ref).
				WithHint("Each item needs a name, email or narration to match").
				Mark(ierr.ErrValidation)
		}
	}
	return nil
}

func (s *CustomerSuggestionService) userPrompt(items []*CustomerQuery) string {
	b, _ := json.MarshalIndent(items, "", "  ")
	return string(b)
}

// normalizeName uppercases a name, turns punctuation into spaces and collapses spaces. For a bank payment it also
// drops leading payment-rail prefixes such as NEFT or UPI; a contract's name keeps them.
func (s *CustomerSuggestionService) normalizeName(subject types.SuggestionSubject, name string) string {
	words := strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return r
		}
		return ' '
	}, strings.ToUpper(name)))
	for subject == types.SuggestionSubjectBankPayment && len(words) > 0 && lo.Contains(bankPrefixes, words[0]) {
		words = words[1:]
	}
	return strings.Join(words, " ")
}

func (s *CustomerSuggestionService) textMessage(role, text string) openrouter.Message {
	return openrouter.Message{Role: role, Content: []openrouter.ContentPart{{Type: openrouter.ContentTypeText, Text: text}}}
}

func (s *CustomerSuggestionService) modelName() string {
	if s.model != "" {
		return s.model
	}
	if s.client == nil {
		return ""
	}
	return s.client.DefaultModel()
}

func (s *CustomerSuggestionService) addUsage(total, u *openrouter.Usage) {
	if u == nil {
		return
	}
	total.PromptTokens += u.PromptTokens
	total.CompletionTokens += u.CompletionTokens
	total.CostUSD += u.CostUSD
}
