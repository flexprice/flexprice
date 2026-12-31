package service

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	collectionsdomain "github.com/flexprice/flexprice/internal/domain/collections"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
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

// computeReplyState: a message the merchant sent from the mailbox answers the customer's messages sent before it. One
// sent in the same second may have been written first, so it answers nothing and the customer stays awaiting. A
// merchant follow-up before any customer message answers nothing.
func computeReplyState(logs []*emaillog.EmailLog, mailbox string) replyState {
	fromCustomer := func(e *emaillog.EmailLog) bool {
		return isMessage(e) && e.Direction == types.EmailDirectionInbound && !strings.EqualFold(e.FromAddress, mailbox)
	}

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
		if !isMessage(m) || m.Direction != types.EmailDirectionOutbound || m.Trigger != types.EmailTriggerExternal {
			continue
		}

		if lo.FromPtr(m.SentAt).After(lo.FromPtr(customer.SentAt)) {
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
func (s *emailThreadService) markMessageSent(ctx context.Context, threadID, providerMessageID, mailbox string) (string, error) {
	filter := threadLogFilter(threadID)
	filter.ProviderMessageIDs = []string{providerMessageID}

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
	// Anyone can forge From and the merchant may send as an alias, so only the Sent folder makes a message the
	// merchant's; a copy claiming the mailbox outside Sent is stored inbound and leaves the reply state alone.
	sent, err := client.IsSent(ctx, msg)
	if err != nil {
		return err
	}

	if sent {
		asMailboxMessage(messageLog, match.MailboxAddress)
	}

	if !sent && claimsMailbox(msg, match.MailboxAddress) {
		s.Logger.Info(ctx, "message claims the mailbox as sender but is not in its Sent folder", "thread_id", match.ThreadID)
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

// storeNylasMessage skips a grant the mailbox no longer holds; its shared lock keeps it from changing until stored.
func (s *emailThreadService) storeNylasMessage(ctx context.Context, messageLog *emaillog.EmailLog, grantID, mailbox string) (bool, error) {
	recorded := false
	threadID := lo.FromPtr(messageLog.EmailThreadID)
	providerMessageID := lo.FromPtr(messageLog.ProviderMessageID)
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
			sentID, err := s.markMessageSent(txCtx, threadID, providerMessageID, mailbox)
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

		return s.recomputeReplyState(txCtx, lo.FromPtr(messageLog.EmailThreadID), mailbox)
	})

	return recorded, err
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
