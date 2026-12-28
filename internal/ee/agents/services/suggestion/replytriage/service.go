// Package replytriage reads a customer's reply in a dunning thread with Ferry: its intent, the terms it states, a
// verified quote and a drafted answer.
package replytriage

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/config"
	suggestiondomain "github.com/flexprice/flexprice/internal/domain/suggestion"
	"github.com/flexprice/flexprice/internal/ee/agents/providers"
	"github.com/flexprice/flexprice/internal/ee/agents/providers/chat"
	"github.com/flexprice/flexprice/internal/ee/agents/services/suggestion"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
)

type ReplyTriageSuggestionService struct {
	client  providers.Client
	logger  *logger.Logger
	model   string
	timeout time.Duration
}

func NewReplyTriageSuggestionService(client providers.Client, cfg *config.Configuration, logger *logger.Logger) suggestion.SuggestionService[*ReplyTriageRequest] {
	s := &ReplyTriageSuggestionService{client: client, logger: logger, timeout: defaultTimeout}
	if cfg == nil {
		return s
	}
	s.model = strings.TrimSpace(cfg.ReplyTriage.Model)
	if cfg.ReplyTriage.TimeoutSeconds > 0 {
		s.timeout = time.Duration(cfg.ReplyTriage.TimeoutSeconds) * time.Second
	}
	return s
}

func (s *ReplyTriageSuggestionService) Type() types.SuggestionType {
	return types.SuggestionTypeReplyTriage
}

func (s *ReplyTriageSuggestionService) IsConfigured() bool {
	return s.client != nil && s.client.IsConfigured() && s.modelName() != ""
}

func (s *ReplyTriageSuggestionService) modelName() string {
	if s.model != "" || s.client == nil {
		return s.model
	}
	return s.client.DefaultModel()
}

// Suggest reads the request's newest reply and returns one suggestion. A malformed answer is asked for once more;
// a provider error is returned for the caller to retry or fall back on.
func (s *ReplyTriageSuggestionService) Suggest(ctx context.Context, req *ReplyTriageRequest) ([]*suggestiondomain.Suggestion, error) {
	if err := req.validate(); err != nil {
		return nil, err
	}
	if !s.IsConfigured() {
		return nil, ierr.NewError("reply triage AI is not configured").
			WithHint("Ferry is not set up to read replies").
			Mark(ierr.ErrServiceUnavailable)
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	request := &chat.Request{
		Model: s.modelName(),
		Messages: []chat.Message{
			{Role: chat.RoleSystem, Content: []chat.ContentPart{{Type: chat.ContentTypeText, Text: systemPrompt}}},
			{Role: chat.RoleUser, Content: []chat.ContentPart{{Type: chat.ContentTypeText, Text: userPrompt(req)}}},
		},
		ResponseFormat: &chat.ResponseFormat{
			Type:       chat.ResponseFormatJSONSchema,
			JSONSchema: &chat.JSONSchema{Name: "reply_triage", Strict: true, Schema: outputSchema},
		},
		Temperature: new(float64),
	}
	var lastErr error
	for range attempts {
		resp, err := s.client.Complete(ctx, request)
		if err != nil {
			return nil, err
		}
		var out modelOutput
		if lastErr = decode(resp.Content, &out); lastErr == nil {
			return []*suggestiondomain.Suggestion{s.suggestion(req, &out, resp.Model)}, nil
		}
		s.logger.Info(ctx, "reply triage answer was not valid JSON, asking again", "model", resp.Model)
	}
	return nil, lastErr
}

// decode reads the model's answer strictly: unknown fields or trailing text make it malformed.
func decode(content string, out *modelOutput) error {
	dec := json.NewDecoder(strings.NewReader(strings.TrimSpace(content)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil || dec.More() {
		return ierr.NewError("reply triage answer is not the expected JSON").
			WithHint("Ferry's answer could not be read").
			Mark(ierr.ErrInvalidOperation)
	}
	return nil
}

func (s *ReplyTriageSuggestionService) suggestion(req *ReplyTriageRequest, out *modelOutput, model string) *suggestiondomain.Suggestion {
	payload, confidence := sanitize(req, out)
	quote := VerifyQuote(req.newest().Body, out.Quote)
	return &suggestiondomain.Suggestion{
		Type: types.SuggestionTypeReplyTriage,
		ReplyTriage: &suggestiondomain.ReplyTriageSuggestion{
			Source:     types.SuggestionSourceAI,
			Confidence: confidence,
			Payload:    payload,
			Evidence: types.ReplyTriageEvidence{
				Reason: truncateRunes(strings.TrimSpace(out.Reason), maxReasonRunes), Model: model, PromptVersion: PromptVersion,
				Quote: quote.Text, QuoteStart: quote.Start, QuoteEnd: quote.End,
				QuoteStartUTF16: quote.StartUTF16, QuoteEndUTF16: quote.EndUTF16,
			},
		},
	}
}
