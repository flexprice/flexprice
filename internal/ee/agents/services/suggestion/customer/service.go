package customer

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/alias"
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
	aliases      alias.Repository
	logger       *logger.Logger
	model        string
	maxSteps     int
	maxToolCalls int
	timeout      time.Duration
}

// NewCustomerSuggestionService matches against the published customers of the tenant and environment in ctx, and
// the aliases people confirmed for them.
func NewCustomerSuggestionService(client openrouter.OpenRouterClient, customers interfaces.CustomerService, aliases alias.Repository, cfg *config.Configuration, logger *logger.Logger) suggestion.SuggestionService[*CustomerRequest] {
	s := &CustomerSuggestionService{
		client:       client,
		directory:    &directory{customers: customers},
		aliases:      aliases,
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

// Suggest returns exactly one suggestion per item, in item order. A name a person confirmed for a published customer
// resolves by its alias; for a bank payment, a name that matches exactly one customer resolves by rule too. The rest
// go to the matching agent in chunks, and an item it does not answer, or every one when it is not configured, gets
// no pick.
func (s *CustomerSuggestionService) Suggest(ctx context.Context, req *CustomerRequest) ([]*suggestion.Suggestion, error) {
	if err := s.validateRequest(req); err != nil {
		return nil, err
	}

	learned, err := s.learned(ctx, req)
	if err != nil {
		return nil, err
	}
	resolved := map[string]*CustomerRecord{}
	if req.Subject == types.SuggestionSubjectBankPayment {
		if resolved, err = s.exactNames(ctx, req, learned); err != nil {
			return nil, err
		}
	}

	out := make([]*suggestion.Suggestion, len(req.Items))
	pending := []int{}
	for i, q := range req.Items {
		if record := learned[i]; record != nil {
			out[i] = s.ruleSuggestion(record, SignalAlias, "A person confirmed this name for the customer")
			continue
		}
		if record := resolved[s.resolveName(req.Subject, q.Name)]; record != nil {
			out[i] = s.ruleSuggestion(record, SignalExactName, "The name matches one customer exactly")
			continue
		}
		pending = append(pending, i)
	}

	if !s.IsConfigured() {
		for _, i := range pending {
			out[i] = s.customerSuggestion()
		}
		pending = nil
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

// learned returns, by item index, the published customer each item's name is an alias of.
func (s *CustomerSuggestionService) learned(ctx context.Context, req *CustomerRequest) (map[int]*CustomerRecord, error) {
	keys, seen := []string{}, map[string]bool{}
	for _, q := range req.Items {
		if key := AliasKey(q.Name, req.Subject); key != "" && !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
	}
	out := map[int]*CustomerRecord{}
	if len(keys) == 0 {
		return out, nil
	}
	ids, err := s.aliases.Find(ctx, types.AliasEntityTypeCustomer, keys)
	if err != nil {
		return nil, err
	}
	records := map[string]*CustomerRecord{}
	for i, q := range req.Items {
		id, ok := ids[AliasKey(q.Name, req.Subject)]
		if !ok {
			continue
		}
		if _, read := records[id]; !read {
			record, err := s.directory.get(ctx, id)
			if err != nil && !ierr.IsNotFound(err) {
				return nil, ierr.WithError(err).WithHint("Customer lookup failed").Mark(ierr.ErrDatabase)
			}
			// An alias of a customer that is no longer published resolves nothing.
			records[id] = record
		}
		if records[id] != nil {
			out[i] = records[id]
		}
	}
	return out, nil
}

// exactNames resolves the names, of items no alias resolved, that exactly one customer has.
func (s *CustomerSuggestionService) exactNames(ctx context.Context, req *CustomerRequest, learned map[int]*CustomerRecord) (map[string]*CustomerRecord, error) {
	names, seen := []string{}, map[string]bool{}
	for i, q := range req.Items {
		if name := s.resolveName(req.Subject, q.Name); name != "" && learned[i] == nil && !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return map[string]*CustomerRecord{}, nil
	}
	resolved, err := s.directory.resolve(ctx, names)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Customer lookup failed").
			Mark(ierr.ErrDatabase)
	}
	return resolved, nil
}

func (s *CustomerSuggestionService) ruleSuggestion(record *CustomerRecord, signal, reason string) *suggestion.Suggestion {
	return s.customerSuggestion(&suggestion.CustomerCandidate{CustomerID: record.ID, Name: record.Name, Email: record.Email,
		Evidence: &suggestion.SuggestionEvidence{
			Source:     types.SuggestionSourceRules,
			Confidence: maxConfidence,
			Signals:    []string{signal},
			Reason:     reason,
		}})
}

func (s *CustomerSuggestionService) customerSuggestion(candidates ...*suggestion.CustomerCandidate) *suggestion.Suggestion {
	if candidates == nil {
		candidates = []*suggestion.CustomerCandidate{}
	}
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

// toItemMatch keeps the known candidates scored 50 or more, best first. The agent's best_customer_id stays the single highest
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
		if c.Confidence < minAIConfidence {
			continue
		}
		c.Signals = lo.Uniq(lo.Filter(c.Signals, func(e string, _ int) bool { return lo.Contains(customerSignals, e) }))
		c.Reason = strings.TrimSpace(c.Reason)
		if prev, ok := byID[id]; !ok || c.Confidence > prev.Confidence {
			byID[id] = c
		}
	}

	best := byID[strings.TrimSpace(lo.FromPtr(r.BestCustomerID))]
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
	// A candidate held below a best scored at the floor falls under it too.
	candidates = lo.Filter(candidates, func(c *matchCandidate, _ int) bool { return c.Confidence >= minAIConfidence })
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
	if req == nil || s.directory.customers == nil || s.aliases == nil {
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

// resolveName is the name the directory resolves: the name as given, less leading payment-rail prefixes such as NEFT
// or UPI on a bank payment; a contract's name keeps them. The directory normalizes the name itself, so its
// punctuation is kept: "A.B. Corp" must not become "A B CORP".
func (s *CustomerSuggestionService) resolveName(subject types.SuggestionSubject, name string) string {
	separator := func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }
	name = strings.TrimLeftFunc(strings.TrimSpace(name), separator)
	for subject == types.SuggestionSubjectBankPayment {
		word := name
		if end := strings.IndexFunc(name, separator); end >= 0 {
			word = name[:end]
		}
		if word == "" || !lo.Contains(bankPrefixes, strings.ToUpper(word)) {
			break
		}
		name = strings.TrimLeftFunc(strings.TrimPrefix(name, word), separator)
	}
	return strings.TrimRightFunc(name, unicode.IsSpace)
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
