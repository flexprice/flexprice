package collections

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

func (p *conversationService) listInvoiceThreadRows(ctx context.Context, invoiceIDs []string) ([]*emailthread.EmailThread, error) {
	if len(invoiceIDs) == 0 {
		return []*emailthread.EmailThread{}, nil
	}

	return p.EmailThreadRepo.List(ctx, &types.EmailThreadFilter{
		QueryFilter: types.NewNoLimitQueryFilter(), EntityType: types.SystemEntityTypeInvoice, EntityIDs: invoiceIDs,
	})
}

// threadMailboxes includes removed mailboxes: copies of a removed mailbox's own messages are still not the customer's.
func (p *conversationService) threadMailboxes(ctx context.Context, threads []*emailthread.EmailThread) (map[string]string, error) {
	connIDs := lo.Uniq(lo.FilterMap(threads, func(t *emailthread.EmailThread, _ int) (string, bool) {
		return lo.FromPtr(t.ConnectionID), lo.FromPtr(t.ConnectionID) != ""
	}))

	out := map[string]string{}
	if len(connIDs) == 0 {
		return out, nil
	}

	filter := types.NewNoLimitConnectionFilter()
	filter.ConnectionIDs = connIDs
	filter.Filters = []*types.FilterCondition{types.ConnectionStatusIn(types.StatusPublished, types.StatusArchived)}

	conns, err := p.ConnectionRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	addresses := map[string]string{}
	for _, c := range conns {
		addresses[c.ID] = utils.MapString(c.Metadata, "email_address")
	}

	for _, t := range threads {
		if address := addresses[lo.FromPtr(t.ConnectionID)]; address != "" {
			out[t.ID] = address
		}
	}

	return out, nil
}

func (p *conversationService) listCustomerReplies(ctx context.Context, threads []*emailthread.EmailThread) ([]*emaillog.EmailLog, error) {
	if len(threads) == 0 {
		return []*emaillog.EmailLog{}, nil
	}

	mailboxes, err := p.threadMailboxes(ctx, threads)
	if err != nil {
		return nil, err
	}

	filter := threadLogFilter(lo.Map(threads, func(t *emailthread.EmailThread, _ int) string { return t.ID })...)
	filter.AllDirections, filter.AnyStatus, filter.Direction = false, false, types.EmailDirectionInbound

	logs, err := p.EmailLogRepo.List(ctx, filter)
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

func newestExchangeAwaits(threads []*emailthread.EmailThread) bool {
	var newest *emailthread.EmailThread

	for _, t := range threads {
		if t.LastExchangeAt == nil {
			continue
		}

		if newest == nil || t.LastExchangeAt.After(*newest.LastExchangeAt) ||
			(t.LastExchangeAt.Equal(*newest.LastExchangeAt) && t.ID > newest.ID) {
			newest = t
		}
	}

	return newest != nil && newest.AwaitingReply
}

// awaitingReplySince counts a reply by when Flexprice recorded it, not the sender's timestamp. In a transaction it
// takes the conversation lock first, so a reply being recorded commits before the reads.
func (p *conversationService) awaitingReplySince(ctx context.Context, invoiceID string, since time.Time) (bool, error) {
	if p.DB.TxFromContext(ctx) != nil {
		if err := p.lockInvoiceConversation(ctx, invoiceID); err != nil {
			return false, err
		}
	}

	ctx = types.WithForceWriter(ctx)

	threads, err := p.listInvoiceThreadRows(ctx, []string{invoiceID})
	if err != nil || !newestExchangeAwaits(threads) {
		return false, err
	}

	replies, err := p.listCustomerReplies(ctx, threads)
	if err != nil {
		return false, err
	}

	return lo.ContainsBy(replies, func(e *emaillog.EmailLog) bool { return e.CreatedAt.After(since) }), nil
}

func (p *conversationService) attachReplies(ctx context.Context, rows []collectionsdomain.InvoiceWithReminder) error {
	threads, err := p.listInvoiceThreadRows(ctx, lo.Map(rows, func(r collectionsdomain.InvoiceWithReminder, _ int) string { return r.InvoiceID }))
	if err != nil {
		return err
	}

	replies, err := p.listCustomerReplies(ctx, threads)
	if err != nil {
		return err
	}

	invoiceOf := lo.SliceToMap(threads, func(t *emailthread.EmailThread) (string, string) { return t.ID, t.EntityID })
	counts, latest := map[string]int{}, map[string]*time.Time{}

	for _, e := range replies {
		invoiceID := invoiceOf[lo.FromPtr(e.EmailThreadID)]

		counts[invoiceID]++
		if e.SentAt != nil && (latest[invoiceID] == nil || e.SentAt.After(*latest[invoiceID])) {
			latest[invoiceID] = e.SentAt
		}
	}

	for i := range rows {
		rows[i].ReplyCount, rows[i].LastReplyAt = counts[rows[i].InvoiceID], latest[rows[i].InvoiceID]
	}

	return nil
}
