package service

import (
	"context"
	"maps"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	collectionsdomain "github.com/flexprice/flexprice/internal/domain/collections"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	"github.com/samber/lo"
)

// EmailThreadService keeps the email threads with an invoice's customer: the thread a mailbox send opens, the messages
// read back from the mailbox, and whether the customer is waiting for an answer. Its writes run in the caller's
// transaction, under the invoice's conversation lock, except CloseEntityThreads.
type EmailThreadService interface {
	// RecordMailboxSend stores a sent mailbox email to an invoice's customer as a message of the thread it opened or
	// joined in providerThreadID. sent is the log as stored once sent, with what the thread shows of it.
	RecordMailboxSend(ctx context.Context, sent *emaillog.EmailLog, providerThreadID string) error

	// ReconcileMailboxThread reads a mailbox send's thread from the mailbox and records what it finds.
	ReconcileMailboxThread(ctx context.Context, emailLogID string) error

	// ReconcileMarkedMailboxEmails reconciles the mailbox sends marked for it, within a time budget.
	ReconcileMarkedMailboxEmails(ctx context.Context)

	// SettleStalledConsoleReplies fails console replies stuck past their window as possibly sent.
	SettleStalledConsoleReplies(ctx context.Context)

	// ReplyToThread sends the merchant's answer in the thread from its mailbox, once per idempotency key.
	ReplyToThread(ctx context.Context, invoiceID, threadID, idempotencyKey string, req *dto.SendEmailThreadReplyRequest) (*dto.EmailMessageResponse, error)

	// AwaitingReplySince reports whether the invoice's customer wrote after since and is awaiting an answer.
	AwaitingReplySince(ctx context.Context, invoiceID string, since time.Time) (bool, error)

	// ListInvoiceThreads lists the invoice's threads with their sent messages, the newest conversation first.
	ListInvoiceThreads(ctx context.Context, invoiceID string) (*dto.EmailThreadsResponse, error)

	// AttachReplies sets each invoice's customer reply count and latest reply time.
	AttachReplies(ctx context.Context, invoices []collectionsdomain.InvoiceWithReminder) error

	// HandleNylasWebhook records a message the mailbox sent or received, or marks the mailboxes of an expired or
	// deleted grant for reconnection.
	HandleNylasWebhook(ctx context.Context, body []byte, header http.Header) error

	// CloseEntityThreads closes the entity's open threads.
	CloseEntityThreads(ctx context.Context, entityType types.SystemEntityType, entityID string) error
}

type emailThreadService struct {
	ServiceParams
}

func NewEmailThreadService(params ServiceParams) EmailThreadService {
	return &emailThreadService{ServiceParams: params}
}

func threadLogFilter(threadIDs ...string) *types.EmailLogFilter {
	return &types.EmailLogFilter{
		QueryFilter:    types.NewNoLimitQueryFilter(),
		AllDirections:  true,
		AnyStatus:      true,
		EmailThreadIDs: threadIDs,
	}
}

func isMessage(e *emaillog.EmailLog) bool {
	return e.Status == types.StatusPublished && e.SentAt != nil
}

func fromTheCustomer(e *emaillog.EmailLog, mailbox string) bool {
	return isMessage(e) && e.Direction == types.EmailDirectionInbound && !strings.EqualFold(e.FromAddress, mailbox)
}

// writtenAfter orders messages by send time, then by provider message id, so the order never depends on which message
// was recorded first.
func writtenAfter(a, b *emaillog.EmailLog) bool {
	as := lo.FromPtr(a.SentAt)
	bs := lo.FromPtr(b.SentAt)
	if !as.Equal(bs) {
		return as.After(bs)
	}

	return lo.FromPtr(a.ProviderMessageID) > lo.FromPtr(b.ProviderMessageID)
}

func latestWritten(logs []*emaillog.EmailLog, keep func(*emaillog.EmailLog) bool) *emaillog.EmailLog {
	var latest *emaillog.EmailLog
	for _, e := range logs {
		if keep(e) && (latest == nil || writtenAfter(e, latest)) {
			latest = e
		}
	}

	return latest
}

func (s *emailThreadService) threadInvoiceID(ctx context.Context, threadID string) (string, error) {
	t, err := s.EmailThreadRepo.Get(ctx, threadID)
	if err != nil {
		return "", err
	}

	if t.EntityType != types.SystemEntityTypeInvoice {
		return "", ierr.NewError("email thread not found").WithHint("Email thread was not found").Mark(ierr.ErrNotFound)
	}

	return t.EntityID, nil
}

// upsertProviderThread returns the live thread of the connection's provider thread, or creates t dated by its
// CreatedAt (the first message); an existing thread is left as it is, so a reminder never clears awaiting_reply and a
// closed thread stays closed.
func (s *emailThreadService) upsertProviderThread(ctx context.Context, t *emailthread.EmailThread) (string, error) {
	if t.ConnectionID != nil {
		existing, err := s.EmailThreadRepo.List(ctx, &types.EmailThreadFilter{
			QueryFilter:       types.NewNoLimitQueryFilter(),
			ConnectionIDs:     []string{*t.ConnectionID},
			ProviderThreadIDs: []string{t.ProviderThreadID},
		})
		if err != nil {
			return "", err
		}

		if len(existing) > 0 {
			return existing[0].ID, nil
		}
	}

	at := t.CreatedAt
	t.BaseModel = types.GetDefaultBaseModel(ctx)
	if !at.IsZero() {
		t.CreatedAt = at
		t.UpdatedAt = at
	}

	if err := s.EmailThreadRepo.Create(ctx, t); err != nil {
		return "", err
	}

	return t.ID, nil
}

// CloseEntityThreads skips the conversation lock so payment paths never wait on a send; no conversation write reads
// thread_status, and each thread is locked before it is written.
func (s *emailThreadService) CloseEntityThreads(ctx context.Context, entityType types.SystemEntityType, entityID string) error {
	threads, err := s.EmailThreadRepo.List(ctx, &types.EmailThreadFilter{
		QueryFilter: types.NewNoLimitQueryFilter(),
		EntityType:  entityType,
		EntityIDs:   []string{entityID},
	})
	if err != nil {
		return err
	}

	for _, listed := range threads {
		if listed.ThreadStatus == types.EmailThreadStatusClosed {
			continue
		}

		t, err := s.EmailThreadRepo.GetForUpdate(ctx, listed.ID)
		if err != nil {
			return err
		}

		if t.Status != types.StatusPublished || t.ThreadStatus == types.EmailThreadStatusClosed {
			continue
		}

		t.ThreadStatus = types.EmailThreadStatusClosed
		if err := s.EmailThreadRepo.Update(ctx, t); err != nil {
			return err
		}
	}

	return nil
}

type replyState struct {
	awaiting  bool
	replies   int
	lastReply *time.Time
}

// computeReplyState: a mailbox answer (unless held for a console reply) answers the customer's messages sent before it;
// a sent console reply answers up to the message it answered. A mailbox answer sent in the same second may have been
// written first, so it answers nothing and the customer stays awaiting. A merchant follow-up before any customer
// message answers nothing.
func computeReplyState(logs []*emaillog.EmailLog, mailbox string) replyState {
	sent := make(map[string]*emaillog.EmailLog, len(logs))
	for _, e := range logs {
		if e.SentAt != nil {
			sent[e.ID] = e
		}
	}

	fromCustomer := func(e *emaillog.EmailLog) bool { return fromTheCustomer(e, mailbox) }

	customer := latestWritten(logs, fromCustomer)
	if customer == nil {
		return replyState{}
	}

	state := replyState{
		awaiting:  true,
		replies:   lo.CountBy(logs, fromCustomer),
		lastReply: customer.SentAt,
	}
	for _, m := range logs {
		covers := answerCovers(m, sent)
		if covers == nil {
			continue
		}

		if covers.ID == customer.ID || lo.FromPtr(covers.SentAt).After(lo.FromPtr(customer.SentAt)) {
			state.awaiting = false
		}
	}

	return state
}

func answerCovers(m *emaillog.EmailLog, sent map[string]*emaillog.EmailLog) *emaillog.EmailLog {
	if !isMessage(m) {
		return nil
	}

	if m.Direction == types.EmailDirectionOutbound && m.Trigger == types.EmailTriggerExternal &&
		m.Metadata[emaillog.MetaHeldForConsoleReply] != "true" {
		return m
	}

	if m.TemplateKey == types.EmailTemplateDunningReply && m.DeliveryStatus == types.EmailDeliveryStatusSent {
		return sent[lo.FromPtr(m.AnsweredEmailLogID)]
	}

	return nil
}

func (s *emailThreadService) recomputeReplyState(ctx context.Context, threadID, mailbox string) error {
	t, err := s.EmailThreadRepo.GetForUpdate(ctx, threadID)
	if err != nil {
		return err
	}

	logs, err := s.EmailLogRepo.List(ctx, threadLogFilter(threadID))
	if err != nil {
		return err
	}

	state := computeReplyState(logs, mailbox)
	if t.AwaitingReply == state.awaiting && t.ReplyCount == state.replies && utils.SameTime(state.lastReply, t.LastReplyAt) {
		return nil
	}

	t.AwaitingReply = state.awaiting
	t.ReplyCount = state.replies
	t.LastReplyAt = state.lastReply

	return s.EmailThreadRepo.Update(ctx, t)
}

// replyTarget is the customer's unanswered message while the thread awaits a reply, even when a reply recorded after
// it was written later; otherwise the latest message. It skips an inbound message claiming the thread's mailbox as
// sender: whoever forged it chose its recipients.
func (s *emailThreadService) replyTarget(ctx context.Context, invoiceID, threadID string) (*emailthread.EmailThread, *emaillog.EmailLog, error) {
	notFound := ierr.NewError("email thread not found").WithHint("This invoice has no matching email thread").Mark(ierr.ErrNotFound)

	t, err := s.EmailThreadRepo.Get(ctx, threadID)
	if ierr.IsNotFound(err) {
		return nil, nil, notFound
	}

	if err != nil {
		return nil, nil, err
	}

	if t.EntityType != types.SystemEntityTypeInvoice || t.EntityID != invoiceID || t.Status != types.StatusPublished {
		return nil, nil, notFound
	}

	mailbox := ""

	if id := lo.FromPtr(t.ConnectionID); id != "" {
		conn, err := s.ConnectionRepo.Get(ctx, id)
		if err != nil && !ierr.IsNotFound(err) {
			return nil, nil, err
		}

		if conn != nil {
			mailbox = utils.MapString(conn.Metadata, "email_address")
		}
	}

	logs, err := s.EmailLogRepo.List(ctx, threadLogFilter(threadID))
	if err != nil {
		return nil, nil, err
	}

	// An inbound copy claiming the mailbox as sender is skipped: only the provider's Sent folder makes it the merchant's.
	latest := latestWritten(logs, func(e *emaillog.EmailLog) bool {
		claimsMailbox := e.Direction == types.EmailDirectionInbound && strings.EqualFold(e.FromAddress, mailbox)
		return isMessage(e) && !claimsMailbox
	})
	if computeReplyState(logs, mailbox).awaiting {
		latest = latestWritten(logs, func(e *emaillog.EmailLog) bool { return fromTheCustomer(e, mailbox) })
	}

	if latest == nil {
		return nil, nil, notFound
	}

	return t, latest, nil
}

func (s *emailThreadService) ListInvoiceThreads(ctx context.Context, invoiceID string) (*dto.EmailThreadsResponse, error) {
	threads, err := s.EmailThreadRepo.List(ctx, &types.EmailThreadFilter{
		QueryFilter: types.NewNoLimitQueryFilter(),
		EntityType:  types.SystemEntityTypeInvoice,
		EntityIDs:   []string{invoiceID},
	})
	if err != nil {
		return nil, err
	}

	resp := &dto.EmailThreadsResponse{Threads: make([]*dto.EmailThreadResponse, 0, len(threads))}
	if len(threads) == 0 {
		return resp, nil
	}

	threadsByID := make(map[string]*dto.EmailThreadResponse, len(threads))
	for _, t := range threads {
		thread := &dto.EmailThreadResponse{
			ID:       t.ID,
			Provider: string(t.Provider),
			Status:   string(t.ThreadStatus),
			Subject:  lo.FromPtr(t.Subject),
			Messages: []*dto.EmailMessageResponse{},
		}
		threadsByID[t.ID] = thread
		resp.Threads = append(resp.Threads, thread)
	}

	filter := threadLogFilter(lo.Keys(threadsByID)...)
	filter.AnyStatus = false
	filter.SentOnly = true

	messages, err := s.EmailLogRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	// Messages run oldest first, so each thread's last message, and its LastMessageAt, is its newest.
	sort.SliceStable(messages, func(i, j int) bool { return writtenAfter(messages[j], messages[i]) })

	newestByThread := make(map[string]*emaillog.EmailLog, len(threads))
	for _, m := range messages {
		threadID := lo.FromPtr(m.EmailThreadID)

		thread, ok := threadsByID[threadID]
		if !ok {
			continue
		}

		newestByThread[threadID] = m
		thread.LastMessageAt = m.SentAt
		// A sent email's From may carry a display name, which the thread shows apart.
		thread.Messages = append(thread.Messages, &dto.EmailMessageResponse{
			ID:          m.ID,
			Direction:   string(m.Direction),
			FromAddress: types.BareAddress(m.FromAddress),
			FromName:    lo.FromPtr(m.FromName),
			ToAddresses: m.ToAddresses,
			Subject:     m.Subject,
			BodyText:    lo.FromPtr(m.BodyText),
			SentAt:      m.SentAt,
			Attachments: m.Attachments,
		})
	}

	// The thread with the newest message comes first.
	sort.SliceStable(resp.Threads, func(i, j int) bool {
		a := newestByThread[resp.Threads[i].ID]
		b := newestByThread[resp.Threads[j].ID]

		return a != nil && (b == nil || writtenAfter(a, b))
	})

	return resp, nil
}

// recordThreadMessage returns the stored message's id and false for a repeat, or "" when the provider message is stored
// outside the thread.
func (s *emailThreadService) recordThreadMessage(ctx context.Context, e *emaillog.EmailLog) (string, bool, error) {
	providerMessageID := lo.FromPtr(e.ProviderMessageID)
	if providerMessageID != "" {
		filter := threadLogFilter(lo.FromPtr(e.EmailThreadID))
		filter.ProviderMessageIDs = []string{providerMessageID}

		existing, err := s.EmailLogRepo.List(ctx, filter)
		if err != nil {
			return "", false, err
		}

		if len(existing) > 0 {
			return existing[0].ID, false, nil
		}
		// Provider message ids are unique across tenants; a count reads no other tenant's email.
		elsewhere, err := s.EmailLogRepo.Count(ctx, &types.EmailLogFilter{
			QueryFilter:        types.NewNoLimitQueryFilter(),
			AllDirections:      true,
			AnyStatus:          true,
			AcrossTenants:      true,
			Provider:           e.Provider,
			ProviderMessageIDs: []string{providerMessageID},
		})
		if err != nil || elsewhere > 0 {
			return "", false, err
		}
	}

	message := *e
	message.BaseModel = types.GetDefaultBaseModel(ctx)
	message.EnvironmentID = types.GetEnvironmentID(ctx)
	message.FromAddress = strings.ToLower(e.FromAddress)
	message.ReplyTo = strings.ToLower(e.ReplyTo)
	message.ProviderMessageID = lo.EmptyableToPtr(providerMessageID)
	message.ConnectionID = lo.EmptyableToPtr(lo.FromPtr(e.ConnectionID))
	message.FromName = lo.EmptyableToPtr(lo.FromPtr(e.FromName))
	message.BodyText = lo.EmptyableToPtr(lo.FromPtr(e.BodyText))

	message.Metadata = types.Metadata{}
	if replyID := e.Metadata[emaillog.MetaConsoleReplyID]; replyID != "" {
		message.Metadata[emaillog.MetaConsoleReplyID] = replyID
	}

	if len(e.Attachments) == 0 {
		message.Attachments = nil
	}

	if err := s.EmailLogRepo.Create(ctx, &message); err != nil {
		return "", false, err
	}

	return message.ID, true, nil
}

// markMessageSent archives the inbound copy and records a new outbound message, since a log's template and trigger
// never change.
func (s *emailThreadService) markMessageSent(ctx context.Context, sent *emaillog.EmailLog, mailbox string) (string, error) {
	filter := threadLogFilter(lo.FromPtr(sent.EmailThreadID))
	filter.ProviderMessageIDs = []string{lo.FromPtr(sent.ProviderMessageID)}

	logs, err := s.EmailLogRepo.List(ctx, filter)
	if err != nil {
		return "", err
	}
	// Any inbound copy counts: the provider filed it in Sent, so it is the merchant's even when sent as an alias.
	copyLog, ok := lo.Find(logs, func(l *emaillog.EmailLog) bool {
		return l.Direction == types.EmailDirectionInbound && l.Status == types.StatusPublished
	})
	if !ok {
		return "", nil
	}

	archived := *copyLog

	archived.Status = types.StatusArchived
	archived.ProviderMessageID = nil
	if err := s.EmailLogRepo.Update(ctx, &archived); err != nil {
		return "", err
	}

	next := *copyLog
	next.ID, next.Metadata = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_LOG), sent.Metadata
	asMailboxMessage(&next, mailbox)
	id, _, err := s.recordThreadMessage(ctx, &next)

	return id, err
}

// supersedeMailboxCopy archives a copy recorded from the mailbox before the log that sent it reached the thread,
// freeing its provider id for that log.
func (s *emailThreadService) supersedeMailboxCopy(ctx context.Context, threadID, providerMessageID, mailbox string) error {
	if providerMessageID == "" {
		return nil
	}

	filter := threadLogFilter(threadID)
	filter.ProviderMessageIDs = []string{providerMessageID}

	logs, err := s.EmailLogRepo.List(ctx, filter)
	if err != nil {
		return err
	}

	for _, l := range logs {
		if (l.Trigger != types.EmailTriggerInbound && l.Trigger != types.EmailTriggerExternal) || !strings.EqualFold(l.FromAddress, mailbox) {
			continue
		}

		next := *l

		next.Status = types.StatusArchived
		next.ProviderMessageID = nil
		if err := s.EmailLogRepo.Update(ctx, &next); err != nil {
			return err
		}
	}

	return nil
}

// setAnswerHeld holds a mailbox answer out of the reply state, marked ambiguous with the console replies it may be a
// copy of, or releases it.
func (s *emailThreadService) setAnswerHeld(ctx context.Context, threadID, id string, held bool, ambiguousFor []string) error {
	e, err := s.EmailLogRepo.Get(ctx, id)
	if err == nil && lo.FromPtr(e.EmailThreadID) != threadID {
		err = ierr.NewError("email not in thread").WithHint("Email was not found in the thread").Mark(ierr.ErrNotFound)
	}

	if err != nil {
		return err
	}

	next := *e

	next.Metadata = lo.Assign(types.Metadata{}, e.Metadata)
	if held {
		next.Metadata[emaillog.MetaHeldForConsoleReply] = "true"
	} else {
		delete(next.Metadata, emaillog.MetaHeldForConsoleReply)
		delete(next.Metadata, emaillog.MetaAmbiguousReplyCopy)
	}

	if len(ambiguousFor) > 0 {
		next.Metadata[emaillog.MetaAmbiguousReplyCopy] = strings.Join(ambiguousFor, ",")
	}

	if maps.Equal(next.Metadata, e.Metadata) {
		return nil
	}

	return s.EmailLogRepo.Update(ctx, &next)
}
