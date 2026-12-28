package service

import (
	"context"
	"sort"
	"strings"

	"github.com/flexprice/flexprice/internal/api/dto"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/domain/promise"
	"github.com/flexprice/flexprice/internal/domain/suggestion"
	agentsuggestion "github.com/flexprice/flexprice/internal/ee/agents/services/suggestion"
	"github.com/flexprice/flexprice/internal/ee/agents/services/suggestion/replytriage"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/temporal/models"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// ReplyTriageService has Ferry read each customer reply in a dunning thread. ReplyTriageWorkflow runs it.
type ReplyTriageService interface {
	// SuggestReply reads the reply recorded as emailLogID and records its suggestion. A reply already read, or no
	// longer a customer reply, is left alone; without AI it gets the fallback.
	SuggestReply(ctx context.Context, emailLogID string) error
	// RecordReplyFallback leaves a reply Ferry could not read to a person: a rules suggestion, unsure at 0.
	RecordReplyFallback(ctx context.Context, emailLogID string) error
}

type replyTriageService struct {
	ServiceParams
	ai agentsuggestion.SuggestionService[*replytriage.ReplyTriageRequest]
}

func NewReplyTriageService(params ServiceParams, ai agentsuggestion.SuggestionService[*replytriage.ReplyTriageRequest]) ReplyTriageService {
	return &replyTriageService{ServiceParams: params, ai: ai}
}

func (s *replyTriageService) SuggestReply(ctx context.Context, emailLogID string) error {
	msg, err := s.replyToRead(ctx, emailLogID)
	if err != nil || msg == nil {
		return err
	}
	if s.ai == nil || !s.ai.IsConfigured() {
		return s.record(ctx, msg, fallbackTriage(msg, "ai_not_configured"))
	}
	req, err := s.triageRequest(ctx, msg)
	if err != nil {
		return err
	}
	got, err := s.ai.Suggest(ctx, req)
	if err != nil {
		return err
	}
	if len(got) != 1 || got[0].ReplyTriage == nil {
		return ierr.NewError("reply triage returned no suggestion").WithHint("Ferry did not read the reply").Mark(ierr.ErrInternal)
	}
	return s.record(ctx, msg, got[0].ReplyTriage)
}

func (s *replyTriageService) RecordReplyFallback(ctx context.Context, emailLogID string) error {
	msg, err := s.replyToRead(ctx, emailLogID)
	if err != nil || msg == nil {
		return err
	}
	return s.record(ctx, msg, fallbackTriage(msg, "ferry_unavailable"))
}

// replyToRead is the customer reply emailLogID still waiting for a suggestion, or nil. Checking first keeps a
// retried or restarted workflow from paying for a second read; the unique index still guards the write.
func (s *replyTriageService) replyToRead(ctx context.Context, emailLogID string) (*emaillog.EmailLog, error) {
	msg, err := s.EmailLogRepo.Get(ctx, emailLogID)
	if ierr.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if msg.Direction != types.EmailDirectionInbound || msg.IsAutoReply() || msg.EmailThreadID == nil ||
		msg.EntityType != types.SystemEntityTypeInvoice {
		return nil, nil
	}
	read, err := replyAlreadyRead(ctx, s.ServiceParams, emailLogID)
	if err != nil || read {
		return nil, err
	}
	return msg, nil
}

// replyAlreadyRead reports whether the message emailLogID has a reply_triage suggestion.
func replyAlreadyRead(ctx context.Context, p ServiceParams, emailLogID string) (bool, error) {
	filter := types.NewSuggestionFilter()
	filter.SourceEmailLogIDs, filter.SuggestionTypes = []string{emailLogID}, []types.SuggestionType{types.SuggestionTypeReplyTriage}
	n, err := p.SuggestionRepo.Count(ctx, filter)
	return n > 0, err
}

// triageRequest is the reply with its thread up to it, auto-replies left out, and the invoice it is about.
func (s *replyTriageService) triageRequest(ctx context.Context, msg *emaillog.EmailLog) (*replytriage.ReplyTriageRequest, error) {
	inv, err := s.InvoiceRepo.Get(ctx, msg.EntityID)
	if err != nil {
		return nil, err
	}
	req := &replytriage.ReplyTriageRequest{
		Invoice: replytriage.InvoiceContext{
			Number: lo.FromPtr(inv.InvoiceNumber), Currency: inv.Currency, AmountRemaining: inv.AmountRemaining, DueDate: inv.DueDate,
		},
		Today: clock.Now(),
	}
	// Signed as the reminders in the thread are (the reminder templates' "<tenant> Billing").
	if name := tenantName(ctx, s.ServiceParams); name != "" {
		req.SignOff = name + " Billing"
	}
	if cust, err := s.CustomerRepo.Get(ctx, inv.CustomerID); err == nil {
		req.Invoice.CustomerName, req.TimeZone = cust.Name, cust.Timezone
	} else if !ierr.IsNotFound(err) {
		return nil, err
	}
	threads, err := listInvoiceThreads(ctx, s.ServiceParams, msg.EntityID)
	if err != nil {
		return nil, err
	}
	for _, t := range threads {
		if t.thread.ID != lo.FromPtr(msg.EmailThreadID) {
			continue
		}
		for _, m := range t.messages {
			if m.IsAutoReply() && m.ID != msg.ID {
				continue
			}
			req.Messages = append(req.Messages, &replytriage.ThreadMessage{
				Inbound: m.Direction == types.EmailDirectionInbound, From: m.FromAddress, Subject: m.Subject,
				SentAt: lo.FromPtr(m.SentAt), Body: lo.FromPtr(m.BodyText),
			})
			if m.ID == msg.ID {
				return req, nil
			}
		}
	}
	return nil, ierr.NewError("reply is not in its thread").WithHint("The reply could not be found in its thread").Mark(ierr.ErrNotFound)
}

// record stores the reading, then supersedes the invoice's older pending readings. Lock order as triage: the
// invoice's pending readings, then its conversation lock. The guard is the read-once check under that lock (every
// suggestion write for the invoice holds it), backed by the unique (source message, type) index. The workflow writes
// after intake commits, so readings can land out of order: superseding compares the messages, not the writes.
func (s *replyTriageService) record(ctx context.Context, msg *emaillog.EmailLog, r *suggestion.ReplyTriageSuggestion) error {
	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := lockPendingReadings(txCtx, s.ServiceParams, msg.EntityID); err != nil {
			return err
		}
		if err := lockInvoiceConversation(txCtx, s.ServiceParams, msg.EntityID); err != nil {
			return err
		}
		read, err := replyAlreadyRead(txCtx, s.ServiceParams, msg.ID)
		if err != nil || read {
			return err
		}
		evidence := r.Evidence
		if err := s.SuggestionRepo.Create(txCtx, &suggestion.StoredSuggestion{
			ID:               types.GenerateUUIDWithPrefix(types.UUIDPrefixSuggestion),
			EnvironmentID:    types.GetEnvironmentID(txCtx),
			EntityType:       types.SystemEntityTypeInvoice,
			EntityID:         msg.EntityID,
			SourceEmailLogID: lo.ToPtr(msg.ID),
			SuggestionType:   types.SuggestionTypeReplyTriage,
			Source:           r.Source,
			Confidence:       r.Confidence,
			Evidence:         &evidence,
			Payload:          r.Payload,
			ReviewStatus:     types.SuggestionStatusPending,
			BaseModel:        types.GetDefaultBaseModel(txCtx),
		}); err != nil {
			return err
		}
		return supersedeOlderReadings(txCtx, s.ServiceParams, msg.EntityID)
	})
}

// listReplyReadings returns the invoices' reply_triage suggestions in one of statuses (any status when empty).
func listReplyReadings(ctx context.Context, p ServiceParams, invoiceIDs []string, statuses ...types.SuggestionStatus) ([]*suggestion.StoredSuggestion, error) {
	if len(invoiceIDs) == 0 {
		return []*suggestion.StoredSuggestion{}, nil
	}
	filter := types.NewSuggestionFilter()
	filter.EntityType, filter.EntityIDs = types.SystemEntityTypeInvoice, invoiceIDs
	filter.SuggestionTypes, filter.ReviewStatuses = []types.SuggestionType{types.SuggestionTypeReplyTriage}, statuses
	return p.SuggestionRepo.List(ctx, filter)
}

// lockPendingReadings locks the invoice's pending reply readings in id order, as triage locks the one it settles
// before the conversation lock.
func lockPendingReadings(ctx context.Context, p ServiceParams, invoiceID string) error {
	pending, err := listReplyReadings(ctx, p, []string{invoiceID}, types.SuggestionStatusPending)
	if err != nil {
		return err
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].ID < pending[j].ID })
	for _, x := range pending {
		if _, err := p.SuggestionRepo.GetForUpdate(ctx, x.ID); err != nil {
			return err
		}
	}
	return nil
}

// supersedeOlderReadings marks superseded each pending reading of the invoice whose message was written before the
// message of another of its readings that is not an auto-reply. It runs under the conversation lock; each row is
// re-read under its lock, so one settled meanwhile is left alone.
func supersedeOlderReadings(ctx context.Context, p ServiceParams, invoiceID string) error {
	readings, err := listReplyReadings(ctx, p, []string{invoiceID})
	if err != nil {
		return err
	}
	threads, err := listInvoiceThreads(ctx, p, invoiceID)
	if err != nil {
		return err
	}
	messages := map[string]*emaillog.EmailLog{}
	for _, t := range threads {
		for _, m := range t.messages {
			messages[m.ID] = m
		}
	}
	var newest *emaillog.EmailLog
	for _, x := range readings {
		m := messages[lo.FromPtr(x.SourceEmailLogID)]
		if m != nil && x.ReviewStatus != types.SuggestionStatusAutoApplied && (newest == nil || writtenAfter(m, newest)) {
			newest = m
		}
	}
	for _, x := range readings {
		m := messages[lo.FromPtr(x.SourceEmailLogID)]
		if newest == nil || m == nil || x.ReviewStatus != types.SuggestionStatusPending || !writtenAfter(newest, m) {
			continue
		}
		cur, err := p.SuggestionRepo.GetForUpdate(ctx, x.ID)
		if err != nil {
			return err
		}
		if cur.ReviewStatus != types.SuggestionStatusPending {
			continue
		}
		cur.ReviewStatus = types.SuggestionStatusSuperseded
		if err := p.SuggestionRepo.Update(ctx, cur); err != nil {
			return err
		}
	}
	return nil
}

// fallbackTriage is the reading a person starts from when Ferry could not read the reply.
func fallbackTriage(msg *emaillog.EmailLog, reason string) *suggestion.ReplyTriageSuggestion {
	return &suggestion.ReplyTriageSuggestion{
		Source:   types.SuggestionSourceRules,
		Evidence: types.ReplyTriageEvidence{Reason: reason, QuoteStart: -1, QuoteEnd: -1, QuoteStartUTF16: -1, QuoteEndUTF16: -1},
		Payload: types.ReplyTriagePayload{
			Intent: types.ReplyIntentUnsure, SuggestedAction: types.ReplyIntentUnsure.SuggestedAction(), Extracted: types.ReplyTriageExtracted{Tranches: []types.PromiseTranche{}},
			DraftReply: types.ReplyDraft{Subject: replySubject(msg.Subject)},
		},
	}
}

func replySubject(subject string) string {
	if strings.HasPrefix(strings.ToLower(subject), "re:") {
		return subject
	}
	return "Re: " + subject
}

// startReplyTriage has Ferry read a customer reply recorded as emailLogID, once intake has committed it, when the
// environment turned reply triage on. The workflow id is the message's, so a redelivery starts nothing new.
func startReplyTriage(ctx context.Context, p ServiceParams, emailLogID string) error {
	cfg, err := GetSetting[types.CollectionsConfig](NewSettingsService(p).(*settingsService), ctx, types.SettingKeyCollectionsConfig)
	if err != nil || !cfg.AIReplyTriageEnabled {
		return err
	}
	temporal := temporalservice.GetGlobalTemporalService()
	if temporal == nil {
		return ierr.NewError("temporal service not available").WithHint("Replies cannot be read right now").Mark(ierr.ErrServiceUnavailable)
	}
	input := models.ReplyTriageWorkflowInput{
		EmailLogID: emailLogID, TenantID: types.GetTenantID(ctx), EnvironmentID: types.GetEnvironmentID(ctx),
	}
	_, err = temporal.StartUniqueWorkflow(ctx, models.StartWorkflowOptions{
		ID:        input.WorkflowID(),
		TaskQueue: types.TemporalReplyTriageWorkflow.TaskQueueName(),
	}, types.TemporalReplyTriageWorkflow, input)
	if ierr.IsAlreadyExists(err) {
		return nil
	}
	return err
}

// replyTriageFields is the reply triage each invoice shows on its board card and reminder row: the settled intent of
// the reading of its newest customer reply in a thread awaiting an answer, whether a reading awaits review, and its
// newest open promise. Composed from List reads, so a page costs a fixed number of queries.
func replyTriageFields(ctx context.Context, p ServiceParams, invoiceIDs []string) (map[string]dto.ReplyTriageFields, error) {
	out := make(map[string]dto.ReplyTriageFields, len(invoiceIDs))
	if len(invoiceIDs) == 0 {
		return out, nil
	}
	readings, err := listReplyReadings(ctx, p, invoiceIDs)
	if err != nil {
		return nil, err
	}
	promises, err := listInvoicePromises(ctx, p, invoiceIDs, types.OpenPromiseStates()...)
	if err != nil {
		return nil, err
	}
	newest, err := newestAwaitingReplies(ctx, p, invoiceIDs)
	if err != nil {
		return nil, err
	}
	readingOf := map[string]*suggestion.StoredSuggestion{}
	for _, x := range readings {
		f := out[x.EntityID]
		f.TriagePending = f.TriagePending || x.ReviewStatus == types.SuggestionStatusPending
		out[x.EntityID] = f
		if x.ReviewStatus != types.SuggestionStatusAutoApplied {
			readingOf[lo.FromPtr(x.SourceEmailLogID)] = x
		}
	}
	for invoiceID, m := range newest {
		if x := readingOf[m.ID]; x != nil {
			f := out[invoiceID]
			f.ReplyIntent = lo.ToPtr(x.EffectivePayload().Intent)
			out[invoiceID] = f
		}
	}
	// Newest first: the first open promise of an invoice is its current one; its open instalments are counted.
	current := map[string]*promise.Promise{}
	for _, pr := range promises {
		f := out[pr.InvoiceID]
		if f.Promise == nil {
			current[pr.InvoiceID], f.Promise = pr, dto.NewPromiseSummary(pr)
		} else if g := lo.FromPtr(current[pr.InvoiceID].TrancheGroupID); g != "" && g == lo.FromPtr(pr.TrancheGroupID) {
			f.Promise.Tranches++
		}
		out[pr.InvoiceID] = f
	}
	return out, nil
}

// newestAwaitingReplies maps each invoice to its newest customer reply in a thread awaiting an answer.
func newestAwaitingReplies(ctx context.Context, p ServiceParams, invoiceIDs []string) (map[string]*emaillog.EmailLog, error) {
	threads, err := listInvoiceThreadRows(ctx, p, invoiceIDs)
	if err != nil {
		return nil, err
	}
	awaiting := lo.Filter(threads, func(t *emailthread.EmailThread, _ int) bool { return t.AwaitingReply })
	replies, err := listCustomerReplies(ctx, p, awaiting)
	if err != nil {
		return nil, err
	}
	invoiceOf := lo.SliceToMap(awaiting, func(t *emailthread.EmailThread) (string, string) { return t.ID, t.EntityID })
	newest := map[string]*emaillog.EmailLog{}
	for _, m := range replies {
		invoiceID := invoiceOf[lo.FromPtr(m.EmailThreadID)]
		if m.SentAt != nil && (newest[invoiceID] == nil || writtenAfter(m, newest[invoiceID])) {
			newest[invoiceID] = m
		}
	}
	return newest, nil
}

// messageReadings maps each message of the invoice that was read to its newest reading.
func messageReadings(ctx context.Context, p ServiceParams, invoiceID string) (map[string]*suggestion.StoredSuggestion, error) {
	readings, err := listReplyReadings(ctx, p, []string{invoiceID})
	if err != nil {
		return nil, err
	}
	out := map[string]*suggestion.StoredSuggestion{}
	// Newest first, so the first reading of a message is its latest.
	for _, x := range readings {
		if id := lo.FromPtr(x.SourceEmailLogID); id != "" && out[id] == nil {
			out[id] = x
		}
	}
	return out, nil
}

// detailPromises are the invoice's open promises and its latest closed one, newest first.
func detailPromises(ctx context.Context, p ServiceParams, invoiceID string) ([]dto.PromiseResponse, error) {
	all, err := listInvoicePromises(ctx, p, []string{invoiceID})
	if err != nil {
		return nil, err
	}
	shown := make([]*promise.Promise, 0, len(all))
	closedShown := false
	for _, x := range all {
		if x.State.IsOpen() {
			shown = append(shown, x)
		} else if !closedShown {
			shown, closedShown = append(shown, x), true
		}
	}
	return dto.NewPromiseResponses(shown), nil
}
