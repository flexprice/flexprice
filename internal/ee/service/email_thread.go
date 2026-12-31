package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/cockroachdb/errors"
	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	collectionsdomain "github.com/flexprice/flexprice/internal/domain/collections"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/email/emailtypes"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/nylas"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	"github.com/samber/lo"
)

// EmailThreadService keeps the email threads with an invoice's customer: the thread a mailbox send opens, the messages
// read back from the mailbox, and whether the customer is waiting for an answer. Its writes run in the caller's
// transaction, under the invoice's conversation lock, except CloseInvoiceThreads.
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

	// CloseInvoiceThreads closes the invoice's open threads.
	CloseInvoiceThreads(ctx context.Context, invoiceID string) error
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

// CloseInvoiceThreads skips the conversation lock so payment paths never wait on a send; no conversation write reads
// thread_status, and each thread is locked before it is written.
func (s *emailThreadService) CloseInvoiceThreads(ctx context.Context, invoiceID string) error {
	threads, err := s.EmailThreadRepo.List(ctx, &types.EmailThreadFilter{
		QueryFilter: types.NewNoLimitQueryFilter(),
		EntityType:  types.SystemEntityTypeInvoice,
		EntityIDs:   []string{invoiceID},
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

	customer := latestWritten(logs, func(e *emaillog.EmailLog) bool { return fromTheCustomer(e, mailbox) })
	if customer == nil {
		return replyState{}
	}

	state := replyState{
		awaiting:  true,
		replies:   lo.CountBy(logs, func(e *emaillog.EmailLog) bool { return fromTheCustomer(e, mailbox) }),
		lastReply: customer.SentAt,
	}
	for _, m := range logs {
		if !isMessage(m) {
			continue
		}

		var covers *emaillog.EmailLog
		switch {
		case m.Direction == types.EmailDirectionOutbound && m.Trigger == types.EmailTriggerExternal &&
			m.Metadata[emaillog.MetaHeldForConsoleReply] != "true":
			covers = m

		case m.TemplateKey == types.EmailTemplateDunningReply && m.DeliveryStatus == types.EmailDeliveryStatusSent:
			covers = sent[lo.FromPtr(m.AnsweredEmailLogID)]
		}

		if covers == nil {
			continue
		}

		if covers.ID == customer.ID || lo.FromPtr(covers.SentAt).After(lo.FromPtr(customer.SentAt)) {
			state.awaiting = false
		}
	}

	return state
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
	next.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_LOG)
	next.Metadata = sent.Metadata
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

// holdAnswer holds a mailbox answer out of the reply state, marked ambiguous with the console replies it may be a copy
// of when there are any.
func (s *emailThreadService) holdAnswer(ctx context.Context, id string, ambiguousFor []string) error {
	e, err := s.EmailLogRepo.Get(ctx, id)
	if err != nil {
		return err
	}

	next := *e

	next.Metadata = lo.Assign(types.Metadata{}, e.Metadata)
	next.Metadata[emaillog.MetaHeldForConsoleReply] = "true"
	if len(ambiguousFor) > 0 {
		next.Metadata[emaillog.MetaAmbiguousReplyCopy] = strings.Join(ambiguousFor, ",")
	}

	if maps.Equal(next.Metadata, e.Metadata) {
		return nil
	}

	return s.EmailLogRepo.Update(ctx, &next)
}

// releaseAnswer puts a held mailbox answer back into the reply state.
func (s *emailThreadService) releaseAnswer(ctx context.Context, id string) error {
	e, err := s.EmailLogRepo.Get(ctx, id)
	if err != nil {
		return err
	}

	next := *e

	next.Metadata = lo.Assign(types.Metadata{}, e.Metadata)
	delete(next.Metadata, emaillog.MetaHeldForConsoleReply)
	delete(next.Metadata, emaillog.MetaAmbiguousReplyCopy)

	return s.EmailLogRepo.Update(ctx, &next)
}

// emailMetaReconcileFailedAt is written when reconciling a marked thread fails, which requeues the email.
const emailMetaReconcileFailedAt = "nylas_reconcile_failed_at"

// lockInvoiceConversation takes the invoice's conversation advisory lock first, before any thread or message, for
// every writer to the invoice's threads (a reminder send, a recorded reply, a merchant's answer), so a reply cannot be
// recorded mid-send and the locks on threads and messages never cross.
func (s *emailThreadService) lockInvoiceConversation(ctx context.Context, invoiceID string) error {
	key := "collections_conversation:" + types.GetTenantID(ctx) + ":" + types.GetEnvironmentID(ctx) + ":" + invoiceID
	if err := s.DB.LockWithWait(ctx, postgres.LockRequest{Key: key}); err != nil {
		return ierr.WithError(err).WithHint("Failed to lock the invoice's email conversation").Mark(ierr.ErrDatabase)
	}

	return nil
}

func (s *emailThreadService) lockThreadInvoice(ctx context.Context, threadID string) error {
	t, err := s.EmailThreadRepo.Get(ctx, threadID)
	if err != nil {
		return err
	}

	return s.lockInvoiceConversation(ctx, t.EntityID)
}

// recordInvoiceThread locks the invoice, so a settlement either waits and closes this thread or commits first
// and the thread starts closed.
func (s *emailThreadService) recordInvoiceThread(ctx context.Context, t *emailthread.EmailThread) (string, error) {
	inv, err := s.InvoiceRepo.GetForUpdate(ctx, t.EntityID)
	if err != nil {
		return "", err
	}

	t.ThreadStatus = types.EmailThreadStatusOpen
	if inv.PaidInFull() {
		t.ThreadStatus = types.EmailThreadStatusClosed
	}

	return s.upsertProviderThread(ctx, t)
}

// RecordMailboxSend takes the conversation lock first; the mailbox's copy of the message, when recorded before the
// send, is archived, since it may have counted as the merchant's answer and the email replacing it never does.
func (s *emailThreadService) RecordMailboxSend(ctx context.Context, sent *emaillog.EmailLog, providerThreadID string) error {
	if err := s.lockInvoiceConversation(ctx, sent.EntityID); err != nil {
		return err
	}

	threadID, err := s.recordInvoiceThread(ctx, &emailthread.EmailThread{
		ID:               types.GenerateUUIDWithPrefix(types.UUIDPrefixEmailThread),
		EntityType:       types.SystemEntityTypeInvoice,
		EntityID:         sent.EntityID,
		ConnectionID:     sent.ConnectionID,
		Provider:         types.EmailProviderNylas,
		ProviderThreadID: providerThreadID,
		Subject:          lo.ToPtr(sent.Subject),
		BaseModel:        types.BaseModel{CreatedAt: lo.FromPtr(sent.SentAt)},
	})
	if err != nil {
		return err
	}

	mailbox := types.BareAddress(sent.FromAddress)
	if err := s.supersedeMailboxCopy(ctx, threadID, lo.FromPtr(sent.ProviderMessageID), mailbox); err != nil {
		return err
	}

	if err := s.EmailLogRepo.Update(ctx, emaillog.NewEmailLogBuilder(sent).WithThread(threadID).Build()); err != nil {
		return err
	}

	return s.recomputeReplyState(ctx, threadID, mailbox)
}

// recordNylasMessage ignores updates other than a message reaching the Sent folder (read state, labels).
func (s *emailThreadService) recordNylasMessage(ctx context.Context, msg *nylas.Message, truncated, updated bool) error {
	if msg.ID == "" || msg.GrantID == "" || msg.ThreadID == "" {
		return nil
	}

	match, err := s.findGrantThread(ctx, msg.GrantID, msg.ThreadID)
	if errors.Is(err, errThreadNotHeld) {
		// Nylas would redeliver an error for days, and the grant's mailbox will not come to hold the thread.
		s.Logger.Info(ctx, "nylas message thread is not held by its grant after a retry, ignoring", "provider_thread_id", msg.ThreadID)
		return nil
	}

	if err == nil && match == nil {
		match, err = s.matchUnrecordedSend(ctx, msg.GrantID, msg.ThreadID)
	}

	if err != nil || match == nil {
		return err
	}

	ctx = types.SetEnvironmentID(types.SetTenantID(ctx, match.TenantID), match.EnvironmentID)

	client, err := requireNylasClient(s.NylasClient)
	if err != nil {
		return err
	}

	if updated && !claimsMailbox(msg, match.MailboxAddress) {
		// A send-as alias's message is the merchant's only once filed in Sent.
		if sent, err := client.IsSent(ctx, msg); err != nil || !sent {
			return err
		}
	}

	grantID := msg.GrantID
	if truncated || msg.Body == "" {
		if msg, err = client.GetMessage(ctx, grantID, msg.ID); err != nil {
			return err
		}
	}

	inv, err := s.InvoiceRepo.Get(ctx, match.EntityID)
	if ierr.IsNotFound(err) {
		s.Logger.Info(ctx, "dunning thread's invoice is gone, ignoring its message", "thread_id", match.ThreadID)
		return nil
	}

	if err != nil {
		return err
	}

	messageLog := newMessageLog(match, inv.CustomerID, msg)
	if err := s.applySentFolder(ctx, client, grantID, match, msg, messageLog); err != nil {
		return err
	}

	recorded, err := s.storeNylasMessage(ctx, messageLog, grantID, match.MailboxAddress)
	if err != nil {
		return err
	}

	if recorded {
		s.Logger.Info(ctx, "dunning email recorded", "thread_id", match.ThreadID, "direction", messageLog.Direction)
	}

	return nil
}

// applySentFolder makes messageLog the merchant's when msg is filed in Sent. Anyone can forge From and the merchant may
// send as an alias, so only the Sent folder makes a message the merchant's; a copy claiming the mailbox outside Sent is
// stored inbound and leaves the reply state alone.
func (s *emailThreadService) applySentFolder(ctx context.Context, client nylas.Client, grantID string, match *grantThreadMatch, msg *nylas.Message, messageLog *emaillog.EmailLog) error {
	sent, err := client.IsSent(ctx, msg)
	if err != nil {
		return err
	}

	if !sent {
		if claimsMailbox(msg, match.MailboxAddress) {
			s.Logger.Info(ctx, "message claims the mailbox as sender but is not in its Sent folder", "thread_id", match.ThreadID)
		}

		return nil
	}

	if msg.Headers == nil {
		// A notification carries no headers; they are read only while a console reply in the thread is sending or may
		// have been sent, so its Sent copy may be this message.
		filter := threadLogFilter(match.ThreadID)
		filter.AnyStatus = false
		filter.TemplateKeys = []types.EmailTemplateKey{types.EmailTemplateDunningReply}
		filter.DeliveryStatuses = []types.EmailDeliveryStatus{types.EmailDeliveryStatusQueued, types.EmailDeliveryStatusFailed}

		replies, err := s.EmailLogRepo.List(types.WithForceWriter(ctx), filter)
		if err != nil {
			return err
		}

		awaits := lo.ContainsBy(replies, func(l *emaillog.EmailLog) bool {
			return l.DeliveryStatus == types.EmailDeliveryStatusQueued || replyMayHaveSent(l)
		})
		if awaits {
			if msg, err = client.GetMessage(ctx, grantID, msg.ID); err != nil {
				return err
			}
		}
	}

	asMailboxMessage(messageLog, match.MailboxAddress)

	if replyID := msg.Header(consoleReplyHeader); replyID != "" {
		messageLog.Metadata = types.Metadata{emaillog.MetaConsoleReplyID: replyID}
	}

	return nil
}

// storeNylasMessage skips a grant the mailbox no longer holds; its shared lock keeps it from changing until stored.
func (s *emailThreadService) storeNylasMessage(ctx context.Context, messageLog *emaillog.EmailLog, grantID, mailbox string) (bool, error) {
	recorded := false
	threadID := lo.FromPtr(messageLog.EmailThreadID)
	outbound := messageLog.Direction == types.EmailDirectionOutbound
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		held, err := NewMailboxService(s.ServiceParams).holdsGrant(txCtx, lo.FromPtr(messageLog.ConnectionID), s.EncryptionService.Hash(grantID), false)
		if err != nil {
			return err
		}

		if held == nil {
			s.Logger.Info(txCtx, "mailbox no longer holds the message's grant, ignoring it", "thread_id", threadID)
			return nil
		}

		if err := s.lockThreadInvoice(txCtx, threadID); err != nil {
			return err
		}

		id, isNew, err := s.recordThreadMessage(txCtx, messageLog)
		if err != nil {
			return err
		}

		recorded = isNew

		if id == "" {
			s.Logger.Info(txCtx, "provider message is already stored outside this thread, ignoring", "thread_id", threadID)
			return nil
		}

		if !recorded && outbound {
			// Seen before, outside Sent; now filed there, it is the merchant's answer after all.
			sentID, err := s.markMessageSent(txCtx, messageLog, mailbox)
			if err != nil {
				return err
			}

			if sentID != "" {
				id = sentID
				recorded = true
			}
		}

		if !recorded {
			return nil
		}

		return s.applyMessageReplyState(txCtx, messageLog, id, mailbox)
	})

	return recorded, err
}

func (s *emailThreadService) applyMessageReplyState(ctx context.Context, messageLog *emaillog.EmailLog, id, mailbox string) error {
	threadID := lo.FromPtr(messageLog.EmailThreadID)
	if messageLog.Direction == types.EmailDirectionOutbound {
		if err := s.recordConsoleReplyCopies(ctx, threadID, mailbox); err != nil {
			return err
		}

		// A console reply's copy cannot say which message it answered, so it is held until the console records it.
		held, err := s.consoleAnswerHeld(ctx, threadID)
		if err != nil {
			return err
		}

		if held {
			if err := s.holdAnswer(ctx, id, nil); err != nil {
				return err
			}
		}
	}

	return s.recomputeReplyState(ctx, threadID, mailbox)
}

func newMessageLog(match *grantThreadMatch, customerID string, msg *nylas.Message) *emaillog.EmailLog {
	from := ""
	fromName := ""
	if len(msg.From) > 0 {
		from = strings.ToLower(msg.From[0].Email)
		fromName = msg.From[0].Name
	}
	replyTo := from
	if len(msg.ReplyTo) > 0 && strings.TrimSpace(msg.ReplyTo[0].Email) != "" {
		replyTo = strings.ToLower(strings.TrimSpace(msg.ReplyTo[0].Email))
	}

	to := make([]string, 0, len(msg.To))
	for _, a := range msg.To {
		to = append(to, strings.ToLower(a.Email))
	}
	// The Date header is the sender's; a future one would outrank every later message and pin the reply state.
	sentAt := clock.Now()
	if sent := time.Unix(msg.Date, 0).UTC(); msg.Date > 0 && sent.Before(sentAt) {
		sentAt = sent
	}
	reply, _ := nylas.SplitQuoted(nylas.HTMLToText(msg.Body))

	return &emaillog.EmailLog{
		ID:                types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_LOG),
		EntityType:        match.EntityType,
		EntityID:          match.EntityID,
		CustomerID:        customerID,
		TemplateKey:       types.EmailTemplateCustomerReply,
		Trigger:           types.EmailTriggerInbound,
		FromAddress:       from,
		ReplyTo:           replyTo,
		ToAddresses:       to,
		Subject:           msg.Subject,
		Provider:          types.EmailProviderNylas,
		ProviderMessageID: lo.ToPtr(msg.ID),
		DeliveryStatus:    types.EmailDeliveryStatusReceived,
		SentAt:            &sentAt,
		Direction:         types.EmailDirectionInbound,
		EmailThreadID:     lo.ToPtr(match.ThreadID),
		ConnectionID:      lo.ToPtr(match.ConnectionID),
		FromName:          lo.EmptyableToPtr(fromName),
		BodyText:          lo.EmptyableToPtr(reply),
	}
}

func claimsMailbox(msg *nylas.Message, mailbox string) bool {
	return len(msg.From) > 0 && msg.From[0].Email != "" && strings.EqualFold(msg.From[0].Email, mailbox)
}

func asMailboxMessage(messageLog *emaillog.EmailLog, mailbox string) {
	messageLog.Direction = types.EmailDirectionOutbound
	messageLog.TemplateKey = types.EmailTemplateMailboxMessage
	messageLog.Trigger = types.EmailTriggerExternal
	messageLog.DeliveryStatus = types.EmailDeliveryStatusSent
	messageLog.ReplyTo = strings.ToLower(mailbox)
}

var errThreadNotHeld = errors.New("nylas message thread is not held by its grant")

// grantThreadRetryWait covers a reconnect that was installing the grant as the message arrived.
var grantThreadRetryWait = 2 * time.Second

func (s *emailThreadService) findGrantThread(ctx context.Context, grantID, providerThreadID string) (*grantThreadMatch, error) {
	match, err := s.findNylasThread(ctx, grantID, providerThreadID)
	if !errors.Is(err, errThreadNotHeld) {
		return match, err
	}

	timer := time.NewTimer(grantThreadRetryWait)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return nil, ierr.WithError(ctx.Err()).WithHint("The message was not recorded").Mark(ierr.ErrServiceUnavailable)
	case <-timer.C:
	}

	return s.findNylasThread(ctx, grantID, providerThreadID)
}

// findNylasThread checks every thread recorded for the provider thread id, which is unique only within one mailbox.
func (s *emailThreadService) findNylasThread(ctx context.Context, grantID, providerThreadID string) (*grantThreadMatch, error) {
	threads, err := s.EmailThreadRepo.List(types.WithForceWriter(ctx), &types.EmailThreadFilter{
		QueryFilter:       types.NewNoLimitQueryFilter(),
		AcrossTenants:     true,
		Provider:          types.EmailProviderNylas,
		ProviderThreadIDs: []string{providerThreadID},
	})
	if err != nil || len(threads) == 0 {
		return nil, err
	}

	mailboxes, err := s.grantThreadMailboxes(ctx, threads, s.EncryptionService.Hash(grantID))
	if err != nil {
		return nil, err
	}

	matches := matchGrantThreads(threads, mailboxes)
	if len(matches) == 0 {
		return nil, ierr.WithError(errThreadNotHeld).
			WithHint("No dunning thread for this provider thread belongs to the mailbox that received the message").
			WithReportableDetails(map[string]any{"provider_thread_id": providerThreadID}).
			Mark(ierr.ErrValidation)
	}
	// A mailbox connected in several environments shares its grant; two matches cannot be placed safely.
	if len(matches) > 1 {
		s.Logger.Info(ctx, "nylas message matches threads in several environments, ignoring", "provider_thread_id", providerThreadID)
		return nil, nil
	}

	return matches[0], nil
}

const consoleReplyWindow = 10 * time.Minute

// consoleAnswerHeld reports a console reply still sending, however long ago it was queued: until the stalled reply
// sweep takes it over, a mailbox copy may be its copy and so cannot say which message it answered.
func (s *emailThreadService) consoleAnswerHeld(ctx context.Context, threadID string) (bool, error) {
	filter := threadLogFilter(threadID)
	filter.AnyStatus = false
	filter.TemplateKeys = []types.EmailTemplateKey{types.EmailTemplateDunningReply}
	filter.DeliveryStatuses = []types.EmailDeliveryStatus{types.EmailDeliveryStatusQueued}

	queued, err := s.EmailLogRepo.Count(ctx, filter)

	return queued > 0, err
}

// recordConsoleReplyCopies records each console reply that may have been sent by its copy in the mailbox's Sent
// folder, however late the copy arrives, so the reply covers only the message it answered. A copy that may belong to
// more than one reply is held, answering nothing, and marked ambiguous; once every reply it matched is settled and no
// reply is sending, it is released. Any other mailbox message is the merchant's own answer.
func (s *emailThreadService) recordConsoleReplyCopies(ctx context.Context, threadID, mailbox string) error {
	logs, err := s.EmailLogRepo.List(ctx, threadLogFilter(threadID))
	if err != nil {
		return err
	}

	sort.SliceStable(logs, func(i, j int) bool { return writtenAfter(logs[j], logs[i]) })

	// A queued reply may own a copy too; its own request records it.
	replies := lo.Filter(logs, func(r *emaillog.EmailLog, _ int) bool {
		return r.Status == types.StatusPublished && r.TemplateKey == types.EmailTemplateDunningReply &&
			(r.DeliveryStatus == types.EmailDeliveryStatusQueued || (r.DeliveryStatus == types.EmailDeliveryStatusFailed && replyMayHaveSent(r)))
	})

	copies, ambiguous := consoleReplyCopies(replies, logs, mailbox)
	for _, r := range replies {
		copied := copies[r.ID]
		if copied == nil || r.DeliveryStatus != types.EmailDeliveryStatusFailed {
			continue
		}

		providerMessageID := lo.FromPtr(copied.ProviderMessageID)

		if err := s.supersedeMailboxCopy(ctx, threadID, providerMessageID, mailbox); err != nil {
			return err
		}

		sent := emaillog.NewEmailLogBuilder(r).
			WithProviderMessageID(providerMessageID).
			WithSentAt(lo.FromPtr(copied.SentAt)).
			WithDeliveryStatus(types.EmailDeliveryStatusSent).
			WithoutStatusReason().
			Build()

		if err := s.EmailLogRepo.Update(ctx, sent); err != nil {
			return err
		}
	}

	for _, m := range logs {
		if matched := ambiguous[m.ID]; len(matched) > 0 {
			if err := s.holdAnswer(ctx, m.ID, matched); err != nil {
				return err
			}
		}
	}

	settled := lo.MapToSlice(copies, func(_ string, m *emaillog.EmailLog) string { return m.ID })
	resolved := lo.FilterMap(logs, func(m *emaillog.EmailLog, _ int) (string, bool) {
		return m.ID, isMessage(m) && m.Metadata[emaillog.MetaAmbiguousReplyCopy] != "" && ambiguous[m.ID] == nil && !lo.Contains(settled, m.ID)
	})
	if len(resolved) == 0 {
		return nil
	}

	sending, err := s.consoleAnswerHeld(ctx, threadID)
	if err != nil || sending {
		return err
	}

	for _, id := range resolved {
		if err := s.releaseAnswer(ctx, id); err != nil {
			return err
		}
	}

	return nil
}

// consoleReplyCopies pairs replies with their copies among logs. A copy carrying a reply's header is that reply's. A
// headerless copy is a reply's only when it matches no other reply, the reply matches no other copy, and it was never
// ambiguous, unless every other reply it once matched was rejected and so sent nothing. The headerless copies left
// unpaired that match some reply are returned with every reply they have matched.
func consoleReplyCopies(replies, logs []*emaillog.EmailLog, mailbox string) (map[string]*emaillog.EmailLog, map[string][]string) {
	copies := map[string]*emaillog.EmailLog{}
	claimed := map[string]bool{}
	for _, r := range replies {
		copied, ok := lo.Find(logs, func(m *emaillog.EmailLog) bool {
			return !claimed[m.ID] && m.Metadata[emaillog.MetaConsoleReplyID] != "" && copyOfReply(m, r, mailbox)
		})
		if ok {
			copies[r.ID] = copied
			claimed[copied.ID] = true
		}
	}

	repliesOf := map[string][]string{}
	copiesOf := map[string][]*emaillog.EmailLog{}
	for _, r := range replies {
		if copies[r.ID] != nil {
			continue
		}

		for _, m := range logs {
			if !claimed[m.ID] && m.Metadata[emaillog.MetaConsoleReplyID] == "" && copyOfReply(m, r, mailbox) {
				repliesOf[m.ID] = append(repliesOf[m.ID], r.ID)
				copiesOf[r.ID] = append(copiesOf[r.ID], m)
			}
		}
	}

	// A mark left by one reply's several copies still stands: only a rival reply ruled out lifts it.
	rejected := lo.FilterMap(logs, func(l *emaillog.EmailLog, _ int) (string, bool) {
		return l.ID, l.TemplateKey == types.EmailTemplateDunningReply && l.DeliveryStatus == types.EmailDeliveryStatusFailed && !replyMayHaveSent(l)
	})
	for _, r := range replies {
		found := copiesOf[r.ID]
		if len(found) != 1 || len(repliesOf[found[0].ID]) != 1 {
			continue
		}

		ruledOut := append([]string{r.ID}, rejected...)
		if matched := ambiguousReplies(found[0]); len(matched) == 0 || (len(matched) > 1 && lo.Every(ruledOut, matched)) {
			copies[r.ID] = found[0]
			claimed[found[0].ID] = true
		}
	}

	ambiguous := map[string][]string{}
	for _, m := range logs {
		if len(repliesOf[m.ID]) > 0 && !claimed[m.ID] {
			matched := lo.Uniq(append(ambiguousReplies(m), repliesOf[m.ID]...))
			sort.Strings(matched)
			ambiguous[m.ID] = matched
		}
	}

	return copies, ambiguous
}

// ambiguousReplies is every console reply a held copy matched while it matched more than one reply or the reply
// matched more than one copy.
func ambiguousReplies(m *emaillog.EmailLog) []string {
	return lo.Compact(strings.Split(m.Metadata[emaillog.MetaAmbiguousReplyCopy], ","))
}

// copyClockSkew allows for a provider's clock behind ours when dating a reply's copy.
const copyClockSkew = time.Minute

// copyOfReply matches the mailbox's Sent message to the console reply by the reply id the send put in its header.
// A message without one, from a mailbox that does not return custom headers (IMAP, EWS) or written in the mailbox,
// matches only by recipient, a send date within the window the reply could have been sent in, and exactly the text
// Flexprice sent, quoted lines left out of both as intake stores it.
func copyOfReply(m, reply *emaillog.EmailLog, mailbox string) bool {
	if !isMessage(m) || m.Direction != types.EmailDirectionOutbound || m.Trigger != types.EmailTriggerExternal ||
		lo.FromPtr(m.ProviderMessageID) == "" || !strings.EqualFold(m.FromAddress, mailbox) {
		return false
	}

	if replyID := m.Metadata[emaillog.MetaConsoleReplyID]; replyID != "" {
		return replyID == reply.ID
	}

	if m.CreatedAt.Before(reply.CreatedAt) || len(reply.ToAddresses) == 0 ||
		!lo.ContainsBy(m.ToAddresses, func(a string) bool { return strings.EqualFold(a, reply.ToAddresses[0]) }) {
		return false
	}

	if m.SentAt.Before(reply.CreatedAt.Add(-copyClockSkew)) || m.SentAt.After(reply.CreatedAt.Add(consoleReplyWindow)) {
		return false
	}

	sentText, _ := nylas.SplitQuoted(lo.FromPtr(reply.BodyText))
	want := strings.Join(strings.Fields(sentText), " ")

	return want != "" && strings.Join(strings.Fields(lo.FromPtr(m.BodyText)), " ") == want
}

func (s *emailThreadService) settleAnswerHeldForConsoleReply(ctx context.Context, threadID, mailbox string) error {
	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := s.lockThreadInvoice(txCtx, threadID); err != nil {
			return err
		}

		if err := s.recordConsoleReplyCopies(txCtx, threadID, mailbox); err != nil {
			return err
		}

		held, err := s.consoleAnswerHeld(txCtx, threadID)
		if err != nil {
			return err
		}

		if held {
			return s.recomputeReplyState(txCtx, threadID, mailbox)
		}

		// No reply is sending, however long ago each was queued, so every answer held for one is released. A copy that
		// may be one of several replies' stays held until every reply it matched is settled.
		logs, err := s.EmailLogRepo.List(txCtx, threadLogFilter(threadID))
		if err != nil {
			return err
		}

		for _, m := range logs {
			if !isMessage(m) || m.Metadata[emaillog.MetaHeldForConsoleReply] != "true" || m.Metadata[emaillog.MetaAmbiguousReplyCopy] != "" {
				continue
			}

			if err := s.releaseAnswer(txCtx, m.ID); err != nil {
				return err
			}
		}

		return s.recomputeReplyState(txCtx, threadID, mailbox)
	})
}

// A customer reply excludes inbound messages claiming the thread's mailbox as sender: an unconfirmed copy of the
// mailbox's own message is stored inbound.

func (s *emailThreadService) listThreadsOfInvoices(ctx context.Context, invoiceIDs []string) ([]*emailthread.EmailThread, error) {
	if len(invoiceIDs) == 0 {
		return []*emailthread.EmailThread{}, nil
	}

	return s.EmailThreadRepo.List(ctx, &types.EmailThreadFilter{
		QueryFilter: types.NewNoLimitQueryFilter(),
		EntityType:  types.SystemEntityTypeInvoice,
		EntityIDs:   invoiceIDs,
	})
}

// threadMailboxes includes removed mailboxes: copies of a removed mailbox's own messages are still not the customer's.
func (s *emailThreadService) threadMailboxes(ctx context.Context, threads []*emailthread.EmailThread) (map[string]string, error) {
	connIDs := threadConnectionIDs(threads)

	out := map[string]string{}
	if len(connIDs) == 0 {
		return out, nil
	}

	filter := types.NewNoLimitConnectionFilter()
	filter.ConnectionIDs = connIDs
	filter.Filters = []*types.FilterCondition{types.ConnectionStatusIn(types.StatusPublished, types.StatusArchived)}

	conns, err := s.ConnectionRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	addresses := map[string]string{}
	for _, c := range conns {
		addresses[c.ID] = utils.MapString(c.Metadata, types.MailboxMetaEmailAddress)
	}

	for _, t := range threads {
		if address := addresses[lo.FromPtr(t.ConnectionID)]; address != "" {
			out[t.ID] = address
		}
	}

	return out, nil
}

func (s *emailThreadService) listCustomerReplies(ctx context.Context, threads []*emailthread.EmailThread) ([]*emaillog.EmailLog, error) {
	if len(threads) == 0 {
		return []*emaillog.EmailLog{}, nil
	}

	mailboxes, err := s.threadMailboxes(ctx, threads)
	if err != nil {
		return nil, err
	}

	filter := threadLogFilter(lo.Map(threads, func(t *emailthread.EmailThread, _ int) string { return t.ID })...)
	filter.AllDirections = false
	filter.AnyStatus = false
	filter.Direction = types.EmailDirectionInbound

	logs, err := s.EmailLogRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	replies := make([]*emaillog.EmailLog, 0, len(logs))
	for _, e := range logs {
		mailbox, ok := mailboxes[lo.FromPtr(e.EmailThreadID)]
		if ok && strings.EqualFold(e.FromAddress, mailbox) {
			continue
		}

		replies = append(replies, e)
	}

	return replies, nil
}

// AwaitingReplySince counts a reply by when Flexprice recorded it, not the sender's timestamp, and only in a thread
// still awaiting an answer: an answered conversation imported later does not undo an approval. In a transaction it
// takes the conversation lock first, so a reply being recorded commits before the reads.
func (s *emailThreadService) AwaitingReplySince(ctx context.Context, invoiceID string, since time.Time) (bool, error) {
	if s.DB.TxFromContext(ctx) != nil {
		if err := s.lockInvoiceConversation(ctx, invoiceID); err != nil {
			return false, err
		}
	}

	ctx = types.WithForceWriter(ctx)

	threads, err := s.listThreadsOfInvoices(ctx, []string{invoiceID})
	if err != nil {
		return false, err
	}

	unanswered := lo.Filter(threads, func(t *emailthread.EmailThread, _ int) bool { return t.AwaitingReply })
	if len(unanswered) == 0 {
		return false, nil
	}

	replies, err := s.listCustomerReplies(ctx, unanswered)
	if err != nil {
		return false, err
	}

	return lo.ContainsBy(replies, func(e *emaillog.EmailLog) bool { return e.CreatedAt.After(since) }), nil
}

func (s *emailThreadService) AttachReplies(ctx context.Context, invoices []collectionsdomain.InvoiceWithReminder) error {
	invoiceIDs := lo.Map(invoices, func(r collectionsdomain.InvoiceWithReminder, _ int) string { return r.InvoiceID })

	threads, err := s.listThreadsOfInvoices(ctx, invoiceIDs)
	if err != nil {
		return err
	}

	replies, err := s.listCustomerReplies(ctx, threads)
	if err != nil {
		return err
	}

	invoiceOf := lo.SliceToMap(threads, func(t *emailthread.EmailThread) (string, string) { return t.ID, t.EntityID })
	counts := map[string]int{}
	latest := map[string]*time.Time{}

	for _, e := range replies {
		invoiceID := invoiceOf[lo.FromPtr(e.EmailThreadID)]

		counts[invoiceID]++
		if e.SentAt != nil && (latest[invoiceID] == nil || e.SentAt.After(*latest[invoiceID])) {
			latest[invoiceID] = e.SentAt
		}
	}

	for i := range invoices {
		invoices[i].ReplyCount = counts[invoices[i].InvoiceID]
		invoices[i].LastReplyAt = latest[invoices[i].InvoiceID]
	}

	return nil
}

// A Nylas notification names only the grant, so these reads go across tenants, keep only threads and emails in their
// mailbox's tenant and environment, and read the writer since a replica may lag.

type grantThreadMatch struct {
	ThreadID       string
	TenantID       string
	EnvironmentID  string
	EntityType     types.SystemEntityType
	EntityID       string
	ConnectionID   string
	MailboxAddress string
}

type grantMailboxes map[string]*connection.Connection

func (m grantMailboxes) holder(connectionID, tenantID, environmentID string) *connection.Connection {
	c := m[connectionID]
	if c == nil || c.TenantID != tenantID || c.EnvironmentID != environmentID {
		return nil
	}

	return c
}

func (s *emailThreadService) grantThreads(ctx context.Context, mailboxes grantMailboxes, providerThreadID string) ([]*grantThreadMatch, error) {
	if len(mailboxes) == 0 {
		return nil, nil
	}

	threads, err := s.EmailThreadRepo.List(types.WithForceWriter(ctx), &types.EmailThreadFilter{
		QueryFilter:       types.NewNoLimitQueryFilter(),
		AcrossTenants:     true,
		ConnectionIDs:     lo.Keys(mailboxes),
		Provider:          types.EmailProviderNylas,
		ProviderThreadIDs: []string{providerThreadID},
	})
	if err != nil {
		return nil, err
	}

	return matchGrantThreads(threads, mailboxes), nil
}

// threadConnectionIDs is each mailbox the threads were sent from, once.
func threadConnectionIDs(threads []*emailthread.EmailThread) []string {
	ids := make([]string, 0, len(threads))
	seen := make(map[string]bool, len(threads))

	for _, t := range threads {
		id := lo.FromPtr(t.ConnectionID)
		if id == "" || seen[id] {
			continue
		}

		seen[id] = true
		ids = append(ids, id)
	}

	return ids
}

func (s *emailThreadService) grantThreadMailboxes(ctx context.Context, threads []*emailthread.EmailThread, grantHash string) (grantMailboxes, error) {
	ids := threadConnectionIDs(threads)
	if len(ids) == 0 {
		return nil, nil
	}

	conns, err := s.ConnectionRepo.List(types.WithForceWriter(ctx), &types.ConnectionFilter{
		ProviderType:  types.SecretProviderNylas,
		ConnectionIDs: ids,
		AcrossTenants: true,
	})
	if err != nil {
		return nil, err
	}

	held := lo.Filter(conns, func(c *connection.Connection, _ int) bool {
		return utils.MapString(c.Metadata, types.MailboxMetaGrantHash) == grantHash
	})

	return lo.KeyBy(held, func(c *connection.Connection) string { return c.ID }), nil
}

func matchGrantThreads(threads []*emailthread.EmailThread, mailboxes grantMailboxes) []*grantThreadMatch {
	var matches []*grantThreadMatch

	for _, t := range threads {
		c := mailboxes.holder(lo.FromPtr(t.ConnectionID), t.TenantID, t.EnvironmentID)
		if c == nil {
			continue
		}

		matches = append(matches, &grantThreadMatch{
			ThreadID:       t.ID,
			TenantID:       t.TenantID,
			EnvironmentID:  t.EnvironmentID,
			EntityType:     t.EntityType,
			EntityID:       t.EntityID,
			ConnectionID:   c.ID,
			MailboxAddress: utils.MapString(c.Metadata, types.MailboxMetaEmailAddress),
		})

		if len(matches) == 2 {
			break
		}
	}

	return matches
}

func (s *emailThreadService) grantEmails(ctx context.Context, mailboxes grantMailboxes, filter *types.EmailLogFilter) ([]*emaillog.EmailLog, error) {
	if len(mailboxes) == 0 {
		return nil, nil
	}

	filter.AcrossTenants = true
	filter.AllDirections = true
	filter.ConnectionIDs = lo.Keys(mailboxes)
	filter.Provider = types.EmailProviderNylas

	logs, err := s.EmailLogRepo.List(types.WithForceWriter(ctx), filter)
	if err != nil {
		return nil, err
	}

	return lo.Filter(logs, func(l *emaillog.EmailLog, _ int) bool {
		return mailboxes.holder(lo.FromPtr(l.ConnectionID), l.TenantID, l.EnvironmentID) != nil
	}), nil
}

type unmatchedGrantThread struct {
	threadVisible bool
	marked        []*emaillog.EmailLog
	sendActive    bool
}

// readUnmatchedGrantThread reads sends, then marks, then the thread: a send records or marks in one commit and a
// mark clears only once its thread exists, so this order misses no send moving on between reads.
func (s *emailThreadService) readUnmatchedGrantThread(ctx context.Context, grantHash, providerThreadID string) (*unmatchedGrantThread, error) {
	holders, err := NewMailboxService(s.ServiceParams).grantHolders(ctx, grantHash)
	if err != nil {
		return nil, err
	}

	mailboxes := grantMailboxes(holders)
	// A queued email with a stamped key may be out unrecorded: the stamp is committed before each send.
	queued, err := s.grantEmails(ctx, mailboxes, &types.EmailLogFilter{
		QueryFilter:      types.NewNoLimitQueryFilter(),
		DeliveryStatuses: []types.EmailDeliveryStatus{types.EmailDeliveryStatusQueued},
	})
	if err != nil {
		return nil, err
	}

	state := &unmatchedGrantThread{
		sendActive: lo.SomeBy(queued, func(l *emaillog.EmailLog) bool { return l.Metadata[types.EmailMetaKeyFirstUsed] != "" }),
	}

	marked, err := s.grantEmails(ctx, mailboxes, &types.EmailLogFilter{
		QueryFilter:              &types.QueryFilter{Limit: lo.ToPtr(2)},
		PendingProviderThreadIDs: []string{providerThreadID},
	})
	if err != nil {
		return nil, err
	}

	state.marked = marked

	threads, err := s.grantThreads(ctx, mailboxes, providerThreadID)
	if err != nil {
		return nil, err
	}

	state.threadVisible = len(threads) > 0

	return state, nil
}

// matchUnrecordedSend returns a retryable error while a send may be out unrecorded, so Nylas redelivers.
func (s *emailThreadService) matchUnrecordedSend(ctx context.Context, grantID, providerThreadID string) (*grantThreadMatch, error) {
	state, err := s.readUnmatchedGrantThread(ctx, s.EncryptionService.Hash(grantID), providerThreadID)
	if err != nil {
		return nil, err
	}

	switch {
	case state.threadVisible:
		return s.findNylasThread(ctx, grantID, providerThreadID)
	// Two marked emails for one provider thread cannot be placed safely, as in findNylasThread.
	case len(state.marked) == 1:
		u := state.marked[0]

		envCtx := types.SetEnvironmentID(types.SetTenantID(ctx, u.TenantID), u.EnvironmentID)
		if err := s.ReconcileMailboxThread(envCtx, u.ID); err != nil {
			return nil, err
		}

		return s.findNylasThread(ctx, grantID, providerThreadID)
	// The key stamp is committed before each send and cleared by a 429.
	case state.sendActive:
		return nil, ierr.NewError("mailbox send is still being recorded").
			WithHint("The message may answer an email that is still being recorded; deliver it again shortly").
			Mark(ierr.ErrServiceUnavailable)
	}

	return nil, nil
}

const mailboxReconcileBatch = 20

const mailboxReconcileGiveUp = 7 * 24 * time.Hour

// mailboxReconcileBudget leaves the run time for the queued delivery that follows.
const mailboxReconcileBudget = 3 * time.Minute

const mailboxReconcilePages = 20

// ReconcileMailboxThread clears the mark only after the last page, so a failure resumes from the saved cursor.
func (s *emailThreadService) ReconcileMailboxThread(ctx context.Context, logID string) error {
	e, err := s.EmailLogRepo.Get(ctx, logID)
	if err != nil {
		return err
	}

	providerThreadID := lo.FromPtr(e.PendingProviderThreadID)
	if providerThreadID == "" {
		return nil
	}

	connID := lo.FromPtr(e.ConnectionID)

	_, grantID, err := NewMailboxService(s.ServiceParams).grant(ctx, connID)
	if err != nil {
		return err
	}

	client, err := requireNylasClient(s.NylasClient)
	if err != nil {
		return err
	}

	sent, err := client.GetMessage(ctx, grantID, lo.FromPtr(e.ProviderMessageID))
	if err != nil {
		return err
	}

	if err := s.recordSentThread(ctx, logID, grantID, sent); err != nil {
		return err
	}

	cursor := lo.FromPtr(e.PendingProviderThreadCursor)
	recorded := 0
	for range mailboxReconcilePages {
		page, err := client.ListThreadMessagesPage(ctx, grantID, providerThreadID, cursor)
		if err != nil {
			return err
		}

		for i := range page.Messages {
			msg := page.Messages[i]

			msg.GrantID = grantID
			msg.ThreadID = providerThreadID
			if err := s.recordNylasMessage(ctx, &msg, false, false); err != nil {
				return err
			}
		}

		recorded += len(page.Messages)
		// A page read across a removal or reconnect was skipped by intake, so the cursor stays for the current grant.
		if err := s.mailboxStillHolds(ctx, connID, grantID); err != nil {
			return err
		}

		if page.NextCursor == "" {
			if err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
				if err := s.mailboxStillHolds(txCtx, connID, grantID); err != nil {
					return err
				}

				return s.clearReconcileMark(txCtx, logID, providerThreadID)
			}); err != nil {
				return err
			}

			s.Logger.Info(ctx, "reconciled the thread of a sent mailbox email from the mailbox", "email_log_id", logID, "messages", recorded)

			return nil
		}

		cursor = page.NextCursor

		if err := s.noteReconcile(ctx, logID, providerThreadID, func(next *emaillog.EmailLog) {
			next.PendingProviderThreadCursor = lo.ToPtr(cursor)
		}); err != nil {
			return err
		}
	}

	s.Logger.Info(ctx, "read part of a sent mailbox email's thread; the next run resumes it", "email_log_id", logID, "messages", recorded)

	return nil
}

// noteReconcile also moves updated_at, which orders the marked queue.
func (s *emailThreadService) noteReconcile(ctx context.Context, logID, providerThreadID string, note func(next *emaillog.EmailLog)) error {
	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		cur, err := s.EmailLogRepo.GetForUpdate(txCtx, logID)
		if err != nil || lo.FromPtr(cur.PendingProviderThreadID) != providerThreadID {
			return err
		}

		next := *cur
		next.Metadata = lo.Assign(types.Metadata{}, cur.Metadata)
		note(&next)

		return s.EmailLogRepo.Update(txCtx, &next)
	})
}

func (s *emailThreadService) recordSentThread(ctx context.Context, logID, grantID string, sent *nylas.Message) error {
	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		cur, err := s.EmailLogRepo.GetForUpdate(txCtx, logID)
		if err != nil {
			return err
		}

		providerThreadID := lo.FromPtr(cur.PendingProviderThreadID)
		if providerThreadID == "" {
			return nil // Another caller finished it first.
		}
		if err := s.mailboxStillHolds(txCtx, lo.FromPtr(cur.ConnectionID), grantID); err != nil {
			return err
		}

		// A send places its log in the thread it was sent in, so a log already in a thread has it recorded.
		if cur.EmailThreadID != nil {
			return nil
		}

		// As recordMailboxSend does: a reminder shows the approved text, not its rendered layout.
		bodyText := cur.Metadata[emaillog.MetaReminderBody]

		fromName := lo.FromPtr(cur.FromName)
		if fromName == "" && len(sent.From) > 0 {
			fromName = sent.From[0].Name
		}

		next := emaillog.NewEmailLogBuilder(cur).WithThreadMessage(fromName, bodyText, cur.Attachments).Build()

		return s.RecordMailboxSend(txCtx, next, providerThreadID)
	})
}

// mailboxStillHolds keeps the mailbox's shared lock for the transaction, so it cannot change before commit.
func (s *emailThreadService) mailboxStillHolds(ctx context.Context, connID, grantID string) error {
	held, err := NewMailboxService(s.ServiceParams).holdsGrant(ctx, connID, s.EncryptionService.Hash(grantID), false)
	if err != nil {
		return err
	}

	if held == nil {
		return ierr.NewError("mailbox changed while its thread was read").
			WithHint("The thread is read again with the mailbox's current connection").
			Mark(ierr.ErrVersionConflict)
	}

	return nil
}

func (s *emailThreadService) clearReconcileMark(ctx context.Context, logID, providerThreadID string) error {
	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		cur, err := s.EmailLogRepo.GetForUpdate(txCtx, logID)
		if err != nil || lo.FromPtr(cur.PendingProviderThreadID) != providerThreadID {
			return err
		}

		next := *cur
		next.PendingProviderThreadID = nil
		next.PendingProviderThreadCursor = nil
		next.Metadata = lo.Assign(types.Metadata{}, cur.Metadata)
		delete(next.Metadata, emailMetaReconcileFailedAt)

		return s.EmailLogRepo.Update(txCtx, &next)
	})
}

// markedMailboxEmails reads across tenants; each follow-up runs scoped to the email's tenant and environment.
func (s *emailThreadService) markedMailboxEmails(ctx context.Context, limit int) ([]*emaillog.EmailLog, error) {
	return s.EmailLogRepo.List(types.WithForceWriter(ctx), &types.EmailLogFilter{
		QueryFilter: &types.QueryFilter{
			Limit: lo.ToPtr(limit),
			Sort:  lo.ToPtr("updated_at"),
			Order: lo.ToPtr(types.OrderAsc),
		},
		AcrossTenants:            true,
		AllDirections:            true,
		Provider:                 types.EmailProviderNylas,
		HasPendingProviderThread: true,
	})
}

// SettleStalledConsoleReplies fails replies stuck past the window as possibly sent and applies any answer held for
// them. It reads only the database, so it works without Nylas configured.
func (s *emailThreadService) SettleStalledConsoleReplies(ctx context.Context) {
	// Reads across tenants; each follow-up runs scoped to the reply's tenant and environment.
	logs, err := s.EmailLogRepo.List(types.WithForceWriter(ctx), &types.EmailLogFilter{
		QueryFilter: &types.QueryFilter{
			Limit: lo.ToPtr(mailboxReconcileBatch),
			Sort:  lo.ToPtr("created_at"),
			Order: lo.ToPtr(types.OrderAsc),
		},
		TimeRangeFilter:  &types.TimeRangeFilter{EndTime: lo.ToPtr(clock.Now().Add(-consoleReplyWindow))},
		AcrossTenants:    true,
		AllDirections:    true,
		TemplateKeys:     []types.EmailTemplateKey{types.EmailTemplateDunningReply},
		DeliveryStatuses: []types.EmailDeliveryStatus{types.EmailDeliveryStatusQueued},
	})
	if err != nil {
		s.Logger.Error(ctx, "could not list stalled console replies", "error", err)
		return
	}

	for _, l := range logs {
		envCtx := types.SetEnvironmentID(types.SetTenantID(ctx, l.TenantID), l.EnvironmentID)
		if err := s.takeOverStalledReply(envCtx, l.ID); err != nil {
			s.Logger.Error(envCtx, "could not settle a stalled console reply", "error", err, "email_log_id", l.ID)
		}
	}
}

// takeOverStalledReply locks the invoice before the email, as recording a reply does; both writes commit together.
func (s *emailThreadService) takeOverStalledReply(ctx context.Context, logID string) error {
	log, err := s.EmailLogRepo.Get(ctx, logID)
	if err != nil {
		return err
	}

	threadID := lo.FromPtr(log.EmailThreadID)

	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := s.lockThreadInvoice(txCtx, threadID); err != nil {
			return err
		}

		cur, err := s.EmailLogRepo.GetForUpdate(txCtx, logID)
		if err != nil || cur.DeliveryStatus != types.EmailDeliveryStatusQueued {
			return err
		}

		next := failReplyMaybeSent(cur, "its request stopped before recording the outcome")
		if err := s.EmailLogRepo.Update(txCtx, next); err != nil {
			return err
		}

		return s.settleAnswerHeldForConsoleReply(txCtx, threadID, cur.FromAddress)
	})
}

// ReconcileMarkedMailboxEmails gives up on an email still failing a week after it was sent: the mark is cleared and
// the failure logged.
func (s *emailThreadService) ReconcileMarkedMailboxEmails(ctx context.Context) {
	if s.Config.Email.Nylas.APIKey == "" {
		return
	}

	budget, cancel := context.WithTimeout(ctx, mailboxReconcileBudget)
	defer cancel()

	marked, err := s.markedMailboxEmails(budget, mailboxReconcileBatch)
	if err != nil {
		s.Logger.Error(ctx, "could not list mailbox emails to reconcile", "error", err)
		return
	}

	for i, l := range marked {
		if budget.Err() != nil {
			s.Logger.Info(ctx, "stopped reconciling mailbox emails for this run; the rest wait for the next", "left", len(marked)-i)
			return
		}

		envCtx := types.SetEnvironmentID(types.SetTenantID(budget, l.TenantID), l.EnvironmentID)

		err := s.ReconcileMailboxThread(envCtx, l.ID)
		if err == nil {
			continue
		}

		s.Logger.Error(envCtx, "could not reconcile a mailbox email's thread", "error", err, "email_log_id", l.ID)
		s.afterFailedReconcile(envCtx, l.ID)
	}
}

const mailboxReconcileCleanup = 10 * time.Second

// afterFailedReconcile runs past the budget, often why it failed, so the email does not stay first and take every
// run's budget again.
func (s *emailThreadService) afterFailedReconcile(ctx context.Context, logID string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mailboxReconcileCleanup)
	defer cancel()

	e, err := s.EmailLogRepo.Get(ctx, logID)
	if err != nil {
		s.Logger.Error(ctx, "could not read a mailbox email that failed to reconcile", "error", err, "email_log_id", logID)
		return
	}

	thread := lo.FromPtr(e.PendingProviderThreadID)
	if e.SentAt != nil && clock.Now().Sub(*e.SentAt) > mailboxReconcileGiveUp {
		if err := s.clearReconcileMark(ctx, logID, thread); err != nil {
			s.Logger.Error(ctx, "could not stop reconciling a mailbox email", "error", err, "email_log_id", logID)
		}

		return
	}

	failedAt := clock.Now().UTC().Format(time.RFC3339)

	if err := s.noteReconcile(ctx, logID, thread, func(next *emaillog.EmailLog) { next.Metadata[emailMetaReconcileFailedAt] = failedAt }); err != nil {
		s.Logger.Error(ctx, "could not note a failed mailbox reconcile", "error", err, "email_log_id", logID)
	}
}

func (s *emailThreadService) HandleNylasWebhook(ctx context.Context, body []byte, header http.Header) error {
	event, err := nylas.ReadWebhook(body, header, s.Config.Email.Nylas.WebhookSecret)
	if err != nil {
		return err
	}

	switch {
	case event.Type.IsMessage():
		msg, err := nylas.DecodeWebhook[nylas.MessageWebhook](body)
		if err != nil {
			return err
		}

		return s.recordNylasMessage(ctx, &msg.Data.Object, event.Type.Truncated(), event.Type.Updated())
	case event.Type.IsGrant():
		grant, err := nylas.DecodeWebhook[nylas.GrantWebhook](body)
		if err != nil {
			return err
		}

		expiredAt := clock.Now()
		if grant.Time > 0 {
			expiredAt = time.Unix(grant.Time, 0).UTC()
		}

		return NewMailboxService(s.ServiceParams).markGrantDisconnected(ctx, grant.Data.Object.GrantID, expiredAt)
	default:
		// Acknowledged, so Nylas does not retry a notification the webhook was not subscribed to handle.
		s.Logger.Info(ctx, "ignoring nylas webhook of an unhandled type", "webhook_type", event.Type)
		return nil
	}
}

func (s *emailThreadService) ReplyToThread(ctx context.Context, invoiceID, threadID, idempotencyKey string, req *dto.SendEmailThreadReplyRequest) (*dto.EmailMessageResponse, error) {
	bodyText, idempotencyKey, err := validateThreadReply(threadID, idempotencyKey, req)
	if err != nil {
		return nil, err
	}

	if replayed, err := s.replayThreadReply(ctx, invoiceID, idempotencyKey); replayed != nil || err != nil {
		return replayed, err
	}
	// Checked after the replay, so retrying a reply that already went out still returns it.
	if err := NewEmailNotificationService(s.ServiceParams).RequireCustomerEmailsEnabled(ctx); err != nil {
		return nil, err
	}
	// As for reminders: without the webhook secret the customer's answer to this reply could not be received.
	if s.Config.Email.Nylas.WebhookSecret == "" {
		return nil, ierr.NewError("mailbox replies cannot be received").
			WithHint("Set the Nylas webhook secret so the customer's answer reaches this conversation").
			Mark(ierr.ErrInvalidOperation)
	}
	// Each send holds a writer connection; taken before the log exists so a refusal can be retried with the same key.
	release, err := acquireReplySendSlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	thread, err := s.loadReplyThread(ctx, invoiceID, threadID)
	if err != nil {
		return nil, err
	}

	// The send and everything after it run in the invoice's billing entity scope, as a reminder's do.
	ctx, err = NewBillingEntityService(s.ServiceParams).ScopeToInvoice(ctx, invoiceID)
	if err != nil {
		return nil, err
	}

	conn, grantID, err := s.replyMailbox(ctx, thread.connectionID)
	if err != nil {
		return nil, err
	}

	client, err := requireNylasClient(s.NylasClient)
	if err != nil {
		return nil, err
	}

	inv, err := s.InvoiceRepo.Get(ctx, invoiceID)
	if err != nil {
		return nil, err
	}

	log := &emaillog.EmailLog{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_LOG),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		EntityType:         types.SystemEntityTypeInvoice,
		EntityID:           invoiceID,
		CustomerID:         inv.CustomerID,
		TemplateKey:        types.EmailTemplateDunningReply,
		Trigger:            types.EmailTriggerManual,
		FromAddress:        utils.MapString(conn.Metadata, types.MailboxMetaEmailAddress),
		ReplyTo:            utils.MapString(conn.Metadata, types.MailboxMetaEmailAddress),
		ToAddresses:        []string{thread.recipient},
		Subject:            thread.subject,
		Provider:           types.EmailProviderNylas,
		DeliveryStatus:     types.EmailDeliveryStatusQueued,
		IdempotencyKey:     &idempotencyKey,
		Metadata:           types.Metadata{},
		Direction:          types.EmailDirectionOutbound,
		EmailThreadID:      &threadID,
		ConnectionID:       &conn.ID,
		FromName:           lo.EmptyableToPtr(utils.MapString(conn.Metadata, types.MailboxMetaDisplayName)),
		BodyText:           &bodyText,
		AnsweredEmailLogID: lo.EmptyableToPtr(thread.answeredID),
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	if replayed, err := s.reserveThreadReply(ctx, invoiceID, log); replayed != nil || err != nil {
		return replayed, err
	}

	result, reached, sendErr := s.sendThreadReply(ctx, client, conn.ID, grantID, emailtypes.OutboundEmail{
		IdempotencyKey: idempotencyKey,
		From:           log.FromAddress,
		ReplyTo:        log.ReplyTo,
		To:             []string{thread.recipient},
		Subject:        thread.subject,
		Text:           bodyText,
		Headers:        map[string]string{consoleReplyHeader: log.ID},
	}, thread.replyToMessageID)
	if sendErr != nil {
		s.abandonThreadReply(ctx, log, threadID, reached, sendErr)
		return nil, sendErr
	}

	return s.recordSentReply(ctx, log, threadID, result.ProviderMessageID)
}

func (s *emailThreadService) recordSentReply(ctx context.Context, log *emaillog.EmailLog, threadID, providerMessageID string) (*dto.EmailMessageResponse, error) {
	// Nylas accepted the reply; its record must land even if the request is cancelled.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), replyRecordWait)
	defer cancel()

	sentAt := clock.Now()
	sent := emaillog.NewEmailLogBuilder(log).
		WithProviderMessageID(providerMessageID).
		WithSentAt(sentAt).
		WithDeliveryStatus(types.EmailDeliveryStatusSent).
		Build()

	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := s.lockThreadInvoice(txCtx, threadID); err != nil {
			return err
		}
		if err := s.supersedeMailboxCopy(txCtx, threadID, providerMessageID, log.FromAddress); err != nil {
			return err
		}

		if err := s.EmailLogRepo.Update(txCtx, sent); err != nil {
			return err
		}
		// A mailbox answer held while this was sending is the merchant's now that its own copy is superseded.
		return s.settleAnswerHeldForConsoleReply(txCtx, threadID, log.FromAddress)
	})
	if err != nil {
		// Logged, not returned, so the cause's hint cannot replace "check the conversation".
		s.Logger.Error(ctx, "reply accepted by Nylas but not recorded", "thread_id", threadID, "email_log_id", log.ID, "error", err)

		return nil, ierr.NewError("reply sent but not recorded").
			WithHint("The reply was sent but could not be recorded. Check the conversation before sending it again.").
			Mark(ierr.ErrInternal)
	}

	return replyResponse(sent), nil
}

// replyMailbox is the thread's mailbox and its grant, refused unless the mailbox is in the billing entity scope of ctx,
// the invoice's, where a reminder picks its mailbox.
func (s *emailThreadService) replyMailbox(ctx context.Context, connectionID string) (*connection.Connection, string, error) {
	conn, grantID, err := NewMailboxService(s.ServiceParams).grant(ctx, connectionID)
	if err != nil {
		return nil, "", err
	}

	if len(connection.InScope(ctx, []*connection.Connection{conn})) == 0 {
		return nil, "", ierr.NewError("thread mailbox is unavailable").
			WithHint("The mailbox used by this conversation no longer belongs to the invoice's billing entity").
			Mark(ierr.ErrInvalidOperation)
	}

	return conn, grantID, nil
}

func replyResponse(log *emaillog.EmailLog) *dto.EmailMessageResponse {
	return &dto.EmailMessageResponse{
		ID:          log.ID,
		Direction:   string(types.EmailDirectionOutbound),
		FromAddress: log.FromAddress,
		FromName:    lo.FromPtr(log.FromName),
		ToAddresses: log.ToAddresses,
		Subject:     log.Subject,
		BodyText:    lo.FromPtr(log.BodyText),
		SentAt:      log.SentAt,
	}
}

func (s *emailThreadService) reserveThreadReply(ctx context.Context, invoiceID string, log *emaillog.EmailLog) (*dto.EmailMessageResponse, error) {
	err := s.EmailLogRepo.Create(ctx, log)
	if ierr.IsAlreadyExists(err) {
		return s.replayThreadReply(ctx, invoiceID, *log.IdempotencyKey)
	}

	return nil, err
}

func (s *emailThreadService) replayThreadReply(ctx context.Context, invoiceID, key string) (*dto.EmailMessageResponse, error) {
	existing, err := s.EmailLogRepo.GetByIdempotencyKey(types.WithForceWriter(ctx), key)
	if ierr.IsNotFound(err) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}
	// Keys share one space with invoice emails, whose keys clients choose; only this thread's reply is replayed.
	if existing.TemplateKey != types.EmailTemplateDunningReply {
		return nil, ierr.NewError("idempotency key used for another email").
			WithHint("This idempotency key was already used for a different email; send with a new key").
			Mark(ierr.ErrVersionConflict)
	}
	// The key is scoped to the thread; a retry naming another invoice is not shown this thread's reply.
	if existing.EntityID != invoiceID {
		return nil, ierr.NewError("email thread not found").
			WithHint("The conversation was not found for this invoice").
			Mark(ierr.ErrNotFound)
	}

	if existing.DeliveryStatus != types.EmailDeliveryStatusSent || existing.SentAt == nil {
		hint := "This reply was already attempted and did not go through. Send it again as a new reply."
		if existing.DeliveryStatus == types.EmailDeliveryStatusQueued || replyMayHaveSent(existing) {
			hint = "This reply may already have been sent. Check the conversation before sending it again."
		}

		return nil, ierr.NewError("reply already attempted").
			WithHint(hint).
			Mark(ierr.ErrVersionConflict)
	}

	return replyResponse(existing), nil
}

type replyThread struct {
	connectionID     string
	subject          string
	answeredID       string
	replyToMessageID string
	recipient        string
}

// loadReplyThread answers the customer's unanswered message while the thread awaits a reply, even when a reply
// recorded after it was written later; otherwise the latest message. It skips an inbound message claiming the thread's
// mailbox as sender: whoever forged it chose its recipients.
func (s *emailThreadService) loadReplyThread(ctx context.Context, invoiceID, threadID string) (*replyThread, error) {
	notFound := ierr.NewError("email thread not found").
		WithHint("This invoice has no matching email thread").
		Mark(ierr.ErrNotFound)

	thread, err := s.EmailThreadRepo.Get(ctx, threadID)
	if ierr.IsNotFound(err) {
		return nil, notFound
	}

	if err != nil {
		return nil, err
	}

	if thread.EntityID != invoiceID || thread.Status != types.StatusPublished {
		return nil, notFound
	}

	mailbox := ""

	if id := lo.FromPtr(thread.ConnectionID); id != "" {
		conn, err := s.ConnectionRepo.Get(ctx, id)
		if err != nil && !ierr.IsNotFound(err) {
			return nil, err
		}

		if conn != nil {
			mailbox = utils.MapString(conn.Metadata, types.MailboxMetaEmailAddress)
		}
	}

	logs, err := s.EmailLogRepo.List(ctx, threadLogFilter(threadID))
	if err != nil {
		return nil, err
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
		return nil, notFound
	}

	result := replyThread{
		connectionID:     lo.FromPtr(thread.ConnectionID),
		subject:          lo.FromPtr(thread.Subject),
		answeredID:       latest.ID,
		replyToMessageID: lo.FromPtr(latest.ProviderMessageID),
		recipient:        replyRecipient(latest),
	}
	if result.subject != "" && !strings.HasPrefix(strings.ToLower(result.subject), "re:") {
		result.subject = "Re: " + result.subject
	}

	return &result, nil
}

func replyRecipient(latest *emaillog.EmailLog) string {
	if latest.Direction == types.EmailDirectionOutbound && len(latest.ToAddresses) > 0 {
		return latest.ToAddresses[0]
	}

	return lo.CoalesceOrEmpty(latest.ReplyTo, latest.FromAddress)
}

// validateThreadReply scopes the key to the thread so a client key cannot collide with another email's.
func validateThreadReply(threadID, idempotencyKey string, req *dto.SendEmailThreadReplyRequest) (string, string, error) {
	bodyText := strings.TrimSpace(req.BodyText)
	if bodyText == "" || utf8.RuneCountInString(bodyText) > 50000 {
		return "", "", ierr.NewError("invalid reply body").
			WithHint("body_text must contain 1 to 50000 characters").
			Mark(ierr.ErrValidation)
	}

	if idempotencyKey == "" || utf8.RuneCountInString(idempotencyKey) > 128 {
		return "", "", ierr.NewError("idempotency key required").
			WithHint("Send an idempotency_key (or Idempotency-Key header) of up to 128 characters").
			Mark(ierr.ErrValidation)
	}

	sum := sha256.Sum256([]byte(idempotencyKey))

	return bodyText, "reply:" + threadID + ":" + hex.EncodeToString(sum[:16]), nil
}

// consoleReplyHeader carries a console reply's email log id, so its Sent copy is known by it rather than by its text.
const consoleReplyHeader = "X-Flexprice-Reply-Id"

const replyMayHaveSentReason = "the reply may have been sent"

func replyMayHaveSent(l *emaillog.EmailLog) bool {
	return strings.HasPrefix(lo.FromPtr(l.StatusReason), replyMayHaveSentReason)
}

func failReplyMaybeSent(log *emaillog.EmailLog, cause string) *emaillog.EmailLog {
	return emaillog.NewEmailLogBuilder(log).
		WithDeliveryStatus(types.EmailDeliveryStatusFailed).
		WithStatusReason(replyMayHaveSentReason + ": " + cause).
		Build()
}

// abandonThreadReply applies a held mailbox answer in the same transaction; if that fails the log stays queued for
// the stalled reply sweep. A log the sweep or its copy already settled is left as it is.
func (s *emailThreadService) abandonThreadReply(ctx context.Context, log *emaillog.EmailLog, threadID string, reached bool, sendErr error) {
	// The send often failed because the request was cancelled; these writes must land.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), replyRecordWait)
	defer cancel()

	uncertain := reached && replySendUncertain(sendErr)

	// The reason is shown with the email, so it carries the error's hints, never its message.
	reason := errors.FlattenHints(sendErr)
	if reason == "" {
		reason = "The reply could not be sent"
	}

	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := s.lockThreadInvoice(txCtx, threadID); err != nil {
			return err
		}

		cur, err := s.EmailLogRepo.GetForUpdate(txCtx, log.ID)
		if err != nil || cur.DeliveryStatus != types.EmailDeliveryStatusQueued {
			return err
		}

		next := emaillog.NewEmailLogBuilder(cur).
			WithDeliveryStatus(types.EmailDeliveryStatusFailed).
			WithStatusReason(reason).
			Build()
		if uncertain {
			next = failReplyMaybeSent(cur, reason)
		}

		if err := s.EmailLogRepo.Update(txCtx, next); err != nil {
			return err
		}

		return s.settleAnswerHeldForConsoleReply(txCtx, threadID, log.FromAddress)
	})
	if err != nil {
		s.Logger.Error(ctx, "failed to record a console reply that did not go through", "thread_id", threadID, "email_log_id", log.ID, "uncertain", uncertain, "error", err)
	}
}

// replySendUncertain: only a 4xx or a rate limit is known to have sent nothing.
func replySendUncertain(err error) bool {
	return !(nylas.IsRateLimited(err) || ierr.IsNotFound(err) || ierr.IsInvalidOperation(err) || ierr.IsValidation(err))
}

// sendThreadReply holds the mailbox's shared lock so a removal waits for a reply going out. reached reports whether
// Nylas was called.
func (s *emailThreadService) sendThreadReply(ctx context.Context, client nylas.Client, connectionID, grantID string, email emailtypes.OutboundEmail, replyTo string) (result emailtypes.SendResult, reached bool, err error) {
	var sendErr error

	sent := false
	err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
		held, err := NewMailboxService(s.ServiceParams).holdsGrant(txCtx, connectionID, s.EncryptionService.Hash(grantID), false)
		if err != nil {
			return err
		}

		if held == nil {
			sendErr = ierr.NewError("thread mailbox is unavailable").
				WithHint("The mailbox used by this conversation was removed or reconnected; reconnect it to reply").
				Mark(ierr.ErrInvalidOperation)

			return nil
		}

		reached = true
		result, sendErr = client.Send(ctx, grantID, email, replyTo)
		sent = sendErr == nil

		return nil
	})

	switch {
	case sent:
		// Out already: a failed commit of this read-only lock does not undo it.
		return result, true, nil
	case sendErr != nil && !replySendUncertain(sendErr):
		return result, reached, sendErr
	case sendErr != nil:
		return result, reached, ierr.WithError(sendErr).
			WithHint("The reply may have been sent. Check the conversation before sending it again.").
			Mark(ierr.ErrServiceUnavailable)
	default:
		return result, reached, err
	}
}

// replySendSlots leaves the rest of the writer pool to other work. replyRecordWait bounds recording an outcome after
// the request has gone, so a cleanup waiting on an exhausted pool still frees its slot.
var (
	replySendSlots  = make(chan struct{}, 3)
	replySendWait   = 10 * time.Second
	replyRecordWait = 30 * time.Second
)

func acquireReplySendSlot(ctx context.Context) (func(), error) {
	timer := time.NewTimer(replySendWait)
	defer timer.Stop()

	select {
	case replySendSlots <- struct{}{}:
		return func() { <-replySendSlots }, nil
	case <-ctx.Done():
		return nil, ierr.WithError(ctx.Err()).WithHint("The reply was not sent").Mark(ierr.ErrServiceUnavailable)
	case <-timer.C:
		return nil, ierr.NewError("too many replies being sent").
			WithHint("Other replies are being sent right now; try again in a moment").
			Mark(ierr.ErrServiceUnavailable)
	}
}
