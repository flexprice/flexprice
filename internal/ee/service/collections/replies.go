package collections

import (
	"context"
	"strings"
	"time"

	collectionsdomain "github.com/flexprice/flexprice/internal/domain/collections"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	"github.com/samber/lo"
)

// Customer replies are read here from the thread, email log and connection repositories' List calls. A customer
// reply is a live inbound message of a live invoice thread that does not claim the thread's mailbox as sender: an
// unconfirmed copy of the mailbox's own message is stored inbound.

// listInvoiceThreadRows returns the live threads of the invoices, without their messages.
func listInvoiceThreadRows(ctx context.Context, p service.ServiceParams, invoiceIDs []string) ([]*emailthread.EmailThread, error) {
	if len(invoiceIDs) == 0 {
		return []*emailthread.EmailThread{}, nil
	}

	return p.EmailThreadRepo.List(ctx, &types.EmailThreadFilter{
		QueryFilter: types.NewNoLimitQueryFilter(), EntityType: types.SystemEntityTypeInvoice, EntityIDs: invoiceIDs,
	})
}

// threadMailboxes maps each thread id to the address of its mailbox connection, removed or not: copies of a removed
// mailbox's own messages are still not the customer's. A thread without one is absent.
func threadMailboxes(ctx context.Context, p service.ServiceParams, threads []*emailthread.EmailThread) (map[string]string, error) {
	connIDs := lo.Uniq(lo.FilterMap(threads, func(t *emailthread.EmailThread, _ int) (string, bool) {
		return lo.FromPtr(t.ConnectionID), lo.FromPtr(t.ConnectionID) != ""
	}))

	out := map[string]string{}
	if len(connIDs) == 0 {
		return out, nil
	}

	filter := types.NewNoLimitConnectionFilter()
	filter.ConnectionIDs = connIDs
	filter.AnyStatus = true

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

// listCustomerReplies returns the customer replies in the threads.
func listCustomerReplies(ctx context.Context, p service.ServiceParams, threads []*emailthread.EmailThread) ([]*emaillog.EmailLog, error) {
	if len(threads) == 0 {
		return []*emaillog.EmailLog{}, nil
	}

	mailboxes, err := threadMailboxes(ctx, p, threads)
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

// newestExchangeAwaits reports whether the thread with the newest exchange, ties broken by id, awaits a reply.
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

// awaitingReplySince reports whether the invoice awaits an answer to a customer reply recorded after since. A reply
// counts by when Flexprice recorded it, not its sender's timestamp: one written before since but received after it
// was still unseen. Inside a transaction it first takes the invoice's conversation lock, so a reply being recorded
// waits for the transaction; each read after it is a fresh statement that sees a reply committed meanwhile.
func awaitingReplySince(ctx context.Context, p service.ServiceParams, invoiceID string, since time.Time) (bool, error) {
	if p.DB.TxFromContext(ctx) != nil {
		if err := lockInvoiceConversation(ctx, p, invoiceID); err != nil {
			return false, err
		}
	}

	ctx = types.WithForceWriter(ctx)

	threads, err := listInvoiceThreadRows(ctx, p, []string{invoiceID})
	if err != nil || !newestExchangeAwaits(threads) {
		return false, err
	}

	replies, err := listCustomerReplies(ctx, p, threads)
	if err != nil {
		return false, err
	}

	return lo.ContainsBy(replies, func(e *emaillog.EmailLog) bool { return e.CreatedAt.After(since) }), nil
}

// attachReplies sets each row's customer reply count and latest reply time from its invoice's threads.
func attachReplies(ctx context.Context, p service.ServiceParams, rows []collectionsdomain.InvoiceWithReminder) error {
	threads, err := listInvoiceThreadRows(ctx, p, lo.Map(rows, func(r collectionsdomain.InvoiceWithReminder, _ int) string { return r.InvoiceID }))
	if err != nil {
		return err
	}

	replies, err := listCustomerReplies(ctx, p, threads)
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
