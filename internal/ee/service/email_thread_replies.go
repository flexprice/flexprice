package service

import (
	"context"
	"strings"
	"time"

	collectionsdomain "github.com/flexprice/flexprice/internal/domain/collections"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	"github.com/samber/lo"
)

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
