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
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

type CustomerSuggestionService struct {
	client       openrouter.OpenRouterClient
	directory    *directory
	logger       *logger.Logger
	model        string
	maxSteps     int
	maxToolCalls int
	timeout      time.Duration
}

// NewCustomerSuggestionService matches against the published customers of the tenant and environment in ctx.
func NewCustomerSuggestionService(client openrouter.OpenRouterClient, customers interfaces.CustomerService, cfg *config.Configuration, logger *logger.Logger) suggestion.SuggestionService[*CustomerRequest] {
	s := &CustomerSuggestionService{
		client:       client,
		directory:    &directory{customers: customers},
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

// Suggest returns exactly one suggestion per item, in item order. Names that match exactly one customer are
// resolved by rule; the rest go to the matching agent in chunks, and an item it does not answer gets no pick.
func (s *CustomerSuggestionService) Suggest(ctx context.Context, req *CustomerRequest) ([]*suggestion.Suggestion, error) {
	if err := s.validateRequest(req); err != nil {
		return nil, err
	}

	names, seen := []string{}, map[string]bool{}
	for _, q := range req.Items {
		if name := s.normalizeName(req.Subject, q.Name); name != "" && !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	resolved := map[string]*CustomerRecord{}
	if len(names) > 0 {
		var err error
		if resolved, err = s.directory.resolve(ctx, names); err != nil {
			return nil, ierr.WithError(err).
				WithHint("Customer lookup failed").
				Mark(ierr.ErrDatabase)
		}
	}

	out := make([]*suggestion.Suggestion, len(req.Items))
	pending := []int{}
	for i, q := range req.Items {
		record := resolved[s.normalizeName(req.Subject, q.Name)]
		if record == nil {
			pending = append(pending, i)
			continue
		}
		out[i] = s.customerSuggestion(&suggestion.CustomerCandidate{CustomerID: record.ID, Name: record.Name, Email: record.Email,
			Evidence: &suggestion.SuggestionEvidence{
				Source:     types.SuggestionSourceRules,
				Confidence: maxConfidence,
				Signals:    []string{SignalExactName},
				Reason:     "The name matches one customer exactly",
			}})
	}

	if len(pending) > 0 && !s.IsConfigured() {
		return nil, ierr.NewError("customer matching not configured").
			WithHint("AI customer matching is not configured on this server").
			Mark(ierr.ErrServiceUnavailable)
	}
	for _, chunk := range lo.Chunk(pending, chunkSize) {
		res, err := s.match(ctx, req.Subject, lo.Map(chunk, func(i int, _ int) *CustomerQuery { return req.Items[i] }))
		if err != nil {
			return nil, err
		}
		for key, i := range chunk {
			out[i] = s.aiSuggestion(res.Matches[key], res)
		}
	}
	return out, nil
}

func (s *CustomerSuggestionService) customerSuggestion(candidates ...*suggestion.CustomerCandidate) *suggestion.Suggestion {
	return &suggestion.Suggestion{Type: types.SuggestionTypeCustomer, Customer: &suggestion.CustomerSuggestion{Candidates: candidates}}
}

// aiSuggestion turns the agent's answer for one item into a suggestion; an item it did not answer gets no pick.
// Each candidate's evidence carries the run's model and steps.
func (s *CustomerSuggestionService) aiSuggestion(m *itemMatch, res *matchResult) *suggestion.Suggestion {
	candidates := []*suggestion.CustomerCandidate{}
	if m == nil {
		return s.customerSuggestion(candidates...)
	}
	for _, c := range m.Candidates {
		record := res.records[c.CustomerID]
		candidates = append(candidates, &suggestion.CustomerCandidate{
			CustomerID: c.CustomerID,
			Name:       record.Name,
			Email:      record.Email,
			Evidence: &suggestion.SuggestionEvidence{Source: types.SuggestionSourceAI, Model: res.Model, Steps: res.Steps,
				Confidence: c.Confidence, Signals: c.Signals, Reason: c.Reason},
		})
	}
	return s.customerSuggestion(candidates...)
}

// match runs the agent over one chunk of items. The lookup budget is per item.
func (s *CustomerSuggestionService) match(ctx context.Context, subject types.SuggestionSubject, items []*CustomerQuery) (*matchResult, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	run := &matchRun{
		messages:     []openrouter.Message{s.textMessage(openrouter.RoleSystem, basePrompt+subjectPrompts[subject]), s.textMessage(openrouter.RoleUser, s.userPrompt(items))},
		items:        len(items),
		maxToolCalls: s.maxToolCalls * len(items),
		seen:         map[string]*CustomerRecord{},
		result:       &matchResult{Matches: map[int]*itemMatch{}, Usage: &openrouter.Usage{}},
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
	items        int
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

// applySubmission keeps only candidates the tools actually returned, so the model cannot invent ids, and only
// items of the chunk, the first answer for each.
func (s *CustomerSuggestionService) applySubmission(run *matchRun, arguments string) error {
	var sub submission
	if err := json.Unmarshal([]byte(arguments), &sub); err != nil {
		return ierr.WithError(err).
			WithHint("The AI returned an invalid customer match").
			Mark(ierr.ErrHTTPClient)
	}
	for _, r := range lo.Compact(sub.Results) {
		if r.Item < 0 || r.Item >= run.items || run.result.Matches[r.Item] != nil {
			continue
		}
		run.result.Matches[r.Item] = s.toItemMatch(run, r)
	}
	return nil
}

// toItemMatch keeps the known candidates, best first. The agent's best_customer_id stays the single highest
// confidence: every other candidate is held below it. With no best, the top is held level with the runner-up, so
// no candidate stands out as the pick.
func (s *CustomerSuggestionService) toItemMatch(run *matchRun, r *itemSubmission) *itemMatch {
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

	best := byID[strings.TrimSpace(lo.FromPtr(r.BestCustomerID))]
	if best != nil && best.Confidence == 0 {
		// A best scored 0 cannot be held above the rest.
		best = nil
	}
	for _, c := range byID {
		if best != nil && c != best && c.Confidence >= best.Confidence {
			c.Confidence = max(0, best.Confidence-1)
		}
	}
	candidates := lo.Values(byID)
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].Confidence != candidates[j].Confidence {
			return candidates[i].Confidence > candidates[j].Confidence
		}
		return candidates[i].CustomerID < candidates[j].CustomerID
	})
	if best == nil && len(candidates) > 1 {
		candidates[0].Confidence = candidates[1].Confidence
	}
	if len(candidates) > maxCandidates {
		candidates = candidates[:maxCandidates]
	}
	return &itemMatch{Candidates: candidates}
}

func (s *CustomerSuggestionService) finish(ctx context.Context, run *matchRun) *matchResult {
	run.result.records = run.seen
	s.logger.Info(ctx, "customer match finished",
		"model", run.result.Model,
		"steps", run.result.Steps,
		"tool_calls", run.result.ToolCalls,
		"items", run.items,
		"answered", len(run.result.Matches))
	return run.result
}

func (s *CustomerSuggestionService) validateRequest(req *CustomerRequest) error {
	if req == nil || s.directory.customers == nil {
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
	for i, q := range req.Items {
		if q == nil || (strings.TrimSpace(q.Name) == "" && strings.TrimSpace(q.Email) == "" && strings.TrimSpace(q.Narration) == "") {
			return ierr.NewErrorf("item %d has no name, email or narration", i).
				WithHint("Each item needs a name, email or narration to match").
				Mark(ierr.ErrValidation)
		}
	}
	return nil
}

// userPrompt lists the items keyed by their index in the chunk, the key the agent answers with.
func (s *CustomerSuggestionService) userPrompt(items []*CustomerQuery) string {
	keyed := make([]promptItem, len(items))
	for i, q := range items {
		keyed[i] = promptItem{Item: i, CustomerQuery: q}
	}
	b, _ := json.MarshalIndent(keyed, "", "  ")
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
