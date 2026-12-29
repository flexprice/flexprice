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
	suggestiondomain "github.com/flexprice/flexprice/internal/domain/suggestion"
	"github.com/flexprice/flexprice/internal/ee/agents/providers"
	"github.com/flexprice/flexprice/internal/ee/agents/providers/chat"
	"github.com/flexprice/flexprice/internal/ee/agents/services/suggestion"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

type CustomerSuggestionService struct {
	client       providers.Client
	customers    interfaces.CustomerService
	aliases      alias.Repository
	logger       *logger.Logger
	model        string
	maxSteps     int
	maxToolCalls int
	timeout      time.Duration
}

// NewCustomerSuggestionService matches against the published customers of the tenant and environment in ctx, and
// the aliases people confirmed for them.
func NewCustomerSuggestionService(client providers.Client, customers interfaces.CustomerService, aliases alias.Repository, cfg *config.Configuration, logger *logger.Logger) suggestion.SuggestionService[*CustomerRequest] {
	s := &CustomerSuggestionService{
		client:       client,
		customers:    customers,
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

// Suggest returns exactly one suggestion per item, in item order. Each step fills only the items still without a
// suggestion: a name a person confirmed for a published customer resolves by its alias; on a bank payment, a name
// exactly one customer has resolves by rule, then a narration that names exactly one customer; the rest go to the
// matching agent, or get no pick when it is not configured.
func (s *CustomerSuggestionService) Suggest(ctx context.Context, req *CustomerRequest) ([]*suggestiondomain.Suggestion, error) {
	if err := s.validateRequest(req); err != nil {
		return nil, err
	}

	suggestions := make([]*suggestiondomain.Suggestion, len(req.Items))
	keys := s.nameKeys(req)
	if err := s.resolveByAlias(ctx, keys, suggestions); err != nil {
		return nil, err
	}
	if req.Subject == types.SuggestionSubjectBankPayment {
		if err := s.resolveByExactName(ctx, keys, suggestions); err != nil {
			return nil, err
		}
		if err := s.resolveByNarration(ctx, req, suggestions); err != nil {
			return nil, err
		}
	}
	if err := s.resolveByAI(ctx, req, suggestions); err != nil {
		return nil, err
	}
	return suggestions, nil
}

// nameKeys is each item's name as AliasKey normalizes it, "" for an item without a name.
func (s *CustomerSuggestionService) nameKeys(req *CustomerRequest) []string {
	keys := make([]string, len(req.Items))
	for i, q := range req.Items {
		keys[i] = AliasKey(q.Name, req.Subject)
	}
	return keys
}

// resolveByAlias picks the published customer an item's name is a confirmed alias of.
func (s *CustomerSuggestionService) resolveByAlias(ctx context.Context, keys []string, suggestions []*suggestiondomain.Suggestion) error {
	wanted := uniqueKeys(keys, suggestions)
	if len(wanted) == 0 {
		return nil
	}
	ids, err := s.aliases.Find(ctx, types.AliasEntityTypeCustomer, wanted)
	if err != nil {
		return err
	}

	records := map[string]*CustomerRecord{}
	for i, key := range keys {
		id, ok := ids[key]
		if !ok || suggestions[i] != nil {
			continue
		}
		if _, read := records[id]; !read {
			record, err := s.getCustomer(ctx, id)
			if err != nil && !ierr.IsNotFound(err) {
				return customerLookupFailed(err)
			}
			// An alias of a customer that is no longer published resolves nothing.
			records[id] = record
		}
		if record := records[id]; record != nil {
			suggestions[i] = s.ruleSuggestion(record, maxConfidence, SignalAlias, "A person confirmed this name for the customer")
		}
	}
	return nil
}

// resolveByExactName picks the customer when exactly one has the item's name.
func (s *CustomerSuggestionService) resolveByExactName(ctx context.Context, keys []string, suggestions []*suggestiondomain.Suggestion) error {
	wanted := uniqueKeys(keys, suggestions)
	if len(wanted) == 0 {
		return nil
	}
	resolved, err := s.resolve(ctx, wanted)
	if err != nil {
		return customerLookupFailed(err)
	}

	for i, key := range keys {
		if record := resolved[key]; record != nil && suggestions[i] == nil {
			suggestions[i] = s.ruleSuggestion(record, maxConfidence, SignalExactName, "The name matches one customer exactly")
		}
	}
	return nil
}

// resolveByNarration picks the customer whose name, or a name a person confirmed for it, the narration writes out as
// whole words, when no other customer is named there. One alias lookup serves every item; each item reads one page
// of customers, searched on its longest word, and a full page resolves nothing.
func (s *CustomerSuggestionService) resolveByNarration(ctx context.Context, req *CustomerRequest, suggestions []*suggestiondomain.Suggestion) error {
	payee := AliasKey(req.Payee, types.SuggestionSubjectBankPayment)
	phrasesOf := make([][]string, len(req.Items))
	searchOf := make([]string, len(req.Items))
	wanted := []string{}
	for i, q := range req.Items {
		if suggestions[i] == nil {
			phrasesOf[i], searchOf[i] = s.narrationPhrases(q.Narration, payee)
			wanted = append(wanted, phrasesOf[i]...)
		}
	}
	if len(wanted) == 0 {
		return nil
	}
	aliasIDs, err := s.aliases.Find(ctx, types.AliasEntityTypeCustomer, lo.Uniq(wanted))
	if err != nil {
		return err
	}

	for i, phrases := range phrasesOf {
		if len(phrases) == 0 {
			continue
		}
		record, err := s.namedInNarration(ctx, phrases, searchOf[i], aliasIDs)
		if err != nil {
			return err
		}
		if record != nil {
			suggestions[i] = s.ruleSuggestion(record, confidenceNarration, SignalNarration, "The narration names the customer")
		}
	}
	return nil
}

// namedInNarration is the one published customer whose name or alias is among the phrases, or nil when none or
// several are, or when the name search fills its page.
func (s *CustomerSuggestionService) namedInNarration(ctx context.Context, phrases []string, search string, aliasIDs map[string]string) (*CustomerRecord, error) {
	named := map[string]*CustomerRecord{}
	for _, phrase := range phrases {
		if id, ok := aliasIDs[phrase]; ok {
			named[id] = nil
		}
	}
	if search != "" {
		rows, err := s.listCustomers(ctx, "name", search, resolveLimit)
		if err != nil {
			return nil, customerLookupFailed(err)
		}
		if len(rows) == resolveLimit {
			return nil, nil
		}
		for _, c := range rows {
			if lo.Contains(phrases, AliasKey(c.Name, types.SuggestionSubjectBankPayment)) {
				named[c.ID] = NewCustomerRecord(c)
			}
		}
	}
	if len(named) != 1 {
		return nil, nil
	}
	for id, record := range named {
		if record != nil {
			return record, nil
		}
		record, err := s.getCustomer(ctx, id)
		if err != nil && !ierr.IsNotFound(err) {
			return nil, customerLookupFailed(err)
		}
		return record, nil
	}
	return nil, nil
}

// narrationPhrases lists the runs of up to maxNarrationWords words of the normalized narration that could be a
// customer's name: at least minNarrationName letters or digits, not bank or rail words only, and not inside the
// payee's own name. It also returns the longest word without digits, other than a bank or rail word, to search
// customers on.
func (s *CustomerSuggestionService) narrationPhrases(narration, payee string) ([]string, string) {
	text := " " + NormalizeName(narration) + " "
	if payee != "" {
		text = strings.ReplaceAll(text, " "+payee+" ", " | ")
	}
	words := strings.Fields(text)
	bankWord := func(w string) bool {
		return lo.Contains(narrationWords, w) || lo.Contains(bankPrefixes, strings.ToUpper(w))
	}

	phrases, search := []string{}, ""
	for start := range words {
		for end := start + 1; end <= len(words) && end-start <= maxNarrationWords; end++ {
			run := words[start:end]
			if lo.Contains(run, "|") {
				break
			}
			if len(strings.Join(run, "")) >= minNarrationName && lo.SomeBy(run, func(w string) bool { return !bankWord(w) }) {
				phrases = append(phrases, strings.Join(run, " "))
			}
		}
		word := words[start]
		if len(word) > len(search) && len(word) >= minNarrationName && !bankWord(word) &&
			!strings.ContainsFunc(word, unicode.IsDigit) {
			search = word
		}
	}
	return phrases, search
}

// resolveByAI sends the items still without a suggestion to the matching agent in chunks. An item the agent does not
// answer, or every one when it is not configured, gets no pick.
func (s *CustomerSuggestionService) resolveByAI(ctx context.Context, req *CustomerRequest, suggestions []*suggestiondomain.Suggestion) error {
	pending := []int{}
	for i, sug := range suggestions {
		if sug == nil {
			pending = append(pending, i)
		}
	}
	if len(pending) == 0 {
		return nil
	}
	if !s.IsConfigured() {
		for _, i := range pending {
			suggestions[i] = s.customerSuggestion()
		}
		return nil
	}

	for _, chunk := range lo.Chunk(pending, chunkSize) {
		items := lo.Map(chunk, func(i int, _ int) *CustomerQuery { return req.Items[i] })
		res, err := s.match(ctx, req.Subject, items)
		if err != nil {
			return err
		}
		for key, i := range chunk {
			suggestions[i] = s.aiSuggestion(res.Matches[key], res)
		}
	}
	return nil
}

func (s *CustomerSuggestionService) ruleSuggestion(record *CustomerRecord, confidence int, signal, reason string) *suggestiondomain.Suggestion {
	return s.customerSuggestion(&suggestiondomain.CustomerCandidate{
		CustomerID: record.ID,
		Name:       record.Name,
		Email:      record.Email,
		Evidence: &suggestiondomain.SuggestionEvidence{
			Source:     types.SuggestionSourceRules,
			Confidence: confidence,
			Signals:    []string{signal},
			Reason:     reason,
		},
	})
}

// aiSuggestion turns the agent's answer for one item into a suggestion; an item it did not answer gets no pick.
// Each candidate's evidence carries the run's model and steps.
func (s *CustomerSuggestionService) aiSuggestion(m *itemMatch, res *matchResult) *suggestiondomain.Suggestion {
	candidates := []*suggestiondomain.CustomerCandidate{}
	if m == nil {
		return s.customerSuggestion(candidates...)
	}
	for _, c := range m.Candidates {
		record := res.records[c.CustomerID]
		candidates = append(candidates, &suggestiondomain.CustomerCandidate{
			CustomerID: c.CustomerID,
			Name:       record.Name,
			Email:      record.Email,
			Evidence: &suggestiondomain.SuggestionEvidence{
				Source:     types.SuggestionSourceAI,
				Model:      res.Model,
				Steps:      res.Steps,
				Confidence: c.Confidence,
				Signals:    c.Signals,
				Reason:     c.Reason,
			},
		})
	}
	return s.customerSuggestion(candidates...)
}

func (s *CustomerSuggestionService) customerSuggestion(candidates ...*suggestiondomain.CustomerCandidate) *suggestiondomain.Suggestion {
	if candidates == nil {
		candidates = []*suggestiondomain.CustomerCandidate{}
	}
	return &suggestiondomain.Suggestion{
		Type:     types.SuggestionTypeCustomer,
		Customer: &suggestiondomain.CustomerSuggestion{Candidates: candidates},
	}
}

// match runs the agent over one chunk of items. The lookup budget is per item.
func (s *CustomerSuggestionService) match(ctx context.Context, subject types.SuggestionSubject, items []*CustomerQuery) (*matchResult, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	run := &matchRun{
		messages:     []chat.Message{s.textMessage(chat.RoleSystem, basePrompt+subjectPrompts[subject]), s.textMessage(chat.RoleUser, s.userPrompt(items))},
		items:        len(items),
		maxToolCalls: s.maxToolCalls * len(items),
		seen:         map[string]*CustomerRecord{},
		result:       &matchResult{Matches: map[int]*itemMatch{}, Usage: &chat.Usage{}},
	}

	for run.result.Steps < s.maxSteps {
		choice := chat.ToolChoice{Mode: chat.ToolChoiceRequired}
		if run.result.ToolCalls >= run.maxToolCalls {
			choice = chat.ToolChoice{Function: toolSubmitMatch}
		}
		done, err := s.step(ctx, run, choice)
		if err != nil {
			return nil, err
		}
		if done {
			return s.finish(ctx, run), nil
		}
	}

	done, err := s.step(ctx, run, chat.ToolChoice{Function: toolSubmitMatch})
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
	messages     []chat.Message
	items        int
	maxToolCalls int
	seen         map[string]*CustomerRecord
	result       *matchResult
}

// step sends one turn to the model and runs the tools it calls. It reports done once submit_match is called.
func (s *CustomerSuggestionService) step(ctx context.Context, run *matchRun, choice chat.ToolChoice) (bool, error) {
	resp, err := s.client.Complete(ctx, &chat.Request{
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
			s.textMessage(chat.RoleAssistant, resp.Content),
			s.textMessage(chat.RoleUser, submitReminder))
		return false, nil
	}

	run.messages = append(run.messages, chat.Message{Role: chat.RoleAssistant, ToolCalls: resp.ToolCalls})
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
		run.messages = append(run.messages, chat.Message{
			Role:       chat.RoleTool,
			ToolCallID: call.ID,
			Content:    []chat.ContentPart{{Type: chat.ContentTypeText, Text: output}},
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

// toItemMatch is the agent's answer for one item: its clean candidates, ranked.
func (s *CustomerSuggestionService) toItemMatch(run *matchRun, r *itemSubmission) *itemMatch {
	byID := s.cleanCandidates(run, r.Candidates)
	best := byID[strings.TrimSpace(lo.FromPtr(r.BestCustomerID))]
	return &itemMatch{Candidates: s.rankCandidates(byID, best)}
}

// cleanCandidates keeps the candidates the tools returned, scores clamped to 0-100, with known signals; for a customer
// listed twice the higher score wins.
func (s *CustomerSuggestionService) cleanCandidates(run *matchRun, candidates []*matchCandidate) map[string]*matchCandidate {
	byID := map[string]*matchCandidate{}
	for _, c := range candidates {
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
	return byID
}

// rankCandidates holds every other candidate below the agent's best, sorts best first and keeps the top few.
func (s *CustomerSuggestionService) rankCandidates(byID map[string]*matchCandidate, best *matchCandidate) []*matchCandidate {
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
	if len(candidates) > maxCandidates {
		candidates = candidates[:maxCandidates]
	}
	return candidates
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
	if req == nil || s.customers == nil || s.aliases == nil {
		return ierr.NewError("customer service is required").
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

func (s *CustomerSuggestionService) textMessage(role, text string) chat.Message {
	return chat.Message{Role: role, Content: []chat.ContentPart{{Type: chat.ContentTypeText, Text: text}}}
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

func (s *CustomerSuggestionService) addUsage(total, u *chat.Usage) {
	if u == nil {
		return
	}
	total.PromptTokens += u.PromptTokens
	total.CompletionTokens += u.CompletionTokens
	total.CostUSD += u.CostUSD
}

// uniqueKeys lists each non-empty key of the items still without a suggestion once.
func uniqueKeys(keys []string, suggestions []*suggestiondomain.Suggestion) []string {
	out, seen := []string{}, map[string]bool{}
	for i, key := range keys {
		if key == "" || suggestions[i] != nil || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, key)
	}
	return out
}

func customerLookupFailed(err error) error {
	return ierr.WithError(err).
		WithHint("Customer lookup failed").
		Mark(ierr.ErrDatabase)
}
