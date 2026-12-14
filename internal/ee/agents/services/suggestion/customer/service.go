package customer

import (
	"context"
	"encoding/json"
	"github.com/flexprice/flexprice/internal/ee/agents/services/suggestion"
	"sort"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/ee/agents/providers/openrouter"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/samber/lo"
)

type CustomerSuggestionService struct {
	client       openrouter.OpenRouterClient
	logger       *logger.Logger
	model        string
	maxSteps     int
	maxToolCalls int
	timeout      time.Duration
}

func NewCustomerSuggestionService(client openrouter.OpenRouterClient, cfg *config.Configuration, logger *logger.Logger) suggestion.SuggestionService[*CustomerRequest] {
	s := &CustomerSuggestionService{
		client:       client,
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

func (s *CustomerSuggestionService) Type() suggestion.SuggestionType {
	return suggestion.SuggestionTypeCustomer
}

func (s *CustomerSuggestionService) IsConfigured() bool {
	return s.client != nil && s.client.IsConfigured() && s.modelName() != ""
}

// Suggest runs the matching agent over the request's directory and returns its candidates and best pick.
func (s *CustomerSuggestionService) Suggest(ctx context.Context, req *CustomerRequest) (*suggestion.Suggestion, error) {
	var directory CustomerDirectory
	if req != nil {
		directory = req.Directory
	}
	res, err := s.match(ctx, req, directory)
	if err != nil {
		return nil, err
	}
	customer := &suggestion.CustomerSuggestion{
		Evidence:   &suggestion.SuggestionEvidence{Source: suggestion.SuggestionSourceAI, Model: res.Model, Steps: res.Steps},
		Candidates: make([]*suggestion.CustomerCandidate, 0, len(res.Candidates)),
	}
	for _, c := range res.Candidates {
		evidence := &suggestion.SuggestionEvidence{Source: suggestion.SuggestionSourceAI, Confidence: c.Confidence, Signals: c.Evidence, Reason: c.Reason}
		record := res.records[c.CustomerID]
		customer.Candidates = append(customer.Candidates, &suggestion.CustomerCandidate{
			CustomerID: c.CustomerID,
			Name:       record.Name,
			Email:      record.Email,
			Evidence:   evidence,
		})
		if c.CustomerID == res.BestCustomerID {
			customer.CustomerID = c.CustomerID
			customer.Evidence.Confidence = evidence.Confidence
			customer.Evidence.Signals = evidence.Signals
			customer.Evidence.Reason = evidence.Reason
		}
	}
	return &suggestion.Suggestion{Type: suggestion.SuggestionTypeCustomer, Customer: customer}, nil
}

func (s *CustomerSuggestionService) match(ctx context.Context, req *CustomerRequest, directory CustomerDirectory) (*matchResult, error) {
	if err := s.validateRequest(req, directory); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	run := &matchRun{
		messages: []openrouter.Message{s.textMessage(openrouter.RoleSystem, systemPrompt), s.textMessage(openrouter.RoleUser, s.userPrompt(req))},
		seen:     map[string]*CustomerRecord{},
		result:   &matchResult{Candidates: []*matchCandidate{}, Usage: &openrouter.Usage{}},
	}

	for run.result.Steps < s.maxSteps {
		choice := openrouter.ToolChoice{Mode: openrouter.ToolChoiceRequired}
		if run.result.ToolCalls >= s.maxToolCalls {
			choice = openrouter.ToolChoice{Function: toolSubmitMatch}
		}
		done, err := s.step(ctx, run, directory, choice)
		if err != nil {
			return nil, err
		}
		if done {
			return s.finish(ctx, run), nil
		}
	}

	done, err := s.step(ctx, run, directory, openrouter.ToolChoice{Function: toolSubmitMatch})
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
	messages []openrouter.Message
	seen     map[string]*CustomerRecord
	result   *matchResult
}

// step sends one turn to the model and runs the tools it calls. It reports done once submit_match is called.
func (s *CustomerSuggestionService) step(ctx context.Context, run *matchRun, directory CustomerDirectory, choice openrouter.ToolChoice) (bool, error) {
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
		if run.result.ToolCalls < s.maxToolCalls {
			run.result.ToolCalls++
			if output, err = s.runTool(ctx, call, directory, run.seen); err != nil {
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

// applySubmission keeps only candidates the tools actually returned, so the model cannot invent ids.
func (s *CustomerSuggestionService) applySubmission(run *matchRun, arguments string) error {
	var sub submission
	if err := json.Unmarshal([]byte(arguments), &sub); err != nil {
		return ierr.WithError(err).
			WithHint("The AI returned an invalid customer match").
			Mark(ierr.ErrHTTPClient)
	}

	byID := map[string]*matchCandidate{}
	for _, c := range sub.Candidates {
		if c == nil {
			continue
		}
		id := strings.TrimSpace(c.CustomerID)
		if _, ok := run.seen[id]; !ok {
			continue
		}
		c.CustomerID = id
		c.Confidence = max(0, min(maxConfidence, c.Confidence))
		c.Evidence = lo.Uniq(lo.Filter(c.Evidence, func(e string, _ int) bool { return lo.Contains(customerSignals, e) }))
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
	run.result.Candidates = candidates

	if sub.BestCustomerID != nil {
		best := strings.TrimSpace(*sub.BestCustomerID)
		if _, ok := byID[best]; ok {
			run.result.BestCustomerID = best
		}
	}
	return nil
}

func (s *CustomerSuggestionService) finish(ctx context.Context, run *matchRun) *matchResult {
	run.result.records = run.seen
	s.logger.Info(ctx, "customer match finished",
		"model", run.result.Model,
		"steps", run.result.Steps,
		"tool_calls", run.result.ToolCalls,
		"candidates", len(run.result.Candidates),
		"has_best", run.result.BestCustomerID != "")
	return run.result
}

func (s *CustomerSuggestionService) validateRequest(req *CustomerRequest, directory CustomerDirectory) error {
	if directory == nil {
		return ierr.NewError("customer directory is required").
			WithHint("Customer matching is not set up").
			Mark(ierr.ErrInternal)
	}
	if req == nil || (strings.TrimSpace(req.LegalName) == "" && strings.TrimSpace(req.BillingEmail) == "") {
		return ierr.NewError("legal name or billing email is required").
			WithHint("The contract has no customer name or email to match").
			Mark(ierr.ErrValidation)
	}
	if !s.IsConfigured() {
		return ierr.NewError("customer matching not configured").
			WithHint("AI customer matching is not configured on this server").
			Mark(ierr.ErrServiceUnavailable)
	}
	return nil
}

func (s *CustomerSuggestionService) userPrompt(req *CustomerRequest) string {
	b, _ := json.MarshalIndent(req, "", "  ")
	return "Customer details extracted from the contract:\n" + string(b)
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
