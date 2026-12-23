//go:build pgintegration

package ent_test

import (
	"context"
	"fmt"
	"hash/crc32"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/flexprice/flexprice/internal/domain/collections"
	"github.com/flexprice/flexprice/internal/types"
)

// threadSpec is one email thread of an invoice. Archived threads and threads without an exchange never decide the reply
// state; closed ones (thread_status) still do.
type threadSpec struct {
	id, invoice        string
	awaiting, archived bool
	closed             bool
	exchangeAt         *time.Time
	// replies are the sent_at of the customer's published messages; the thread also gets an archived one, one of ours,
	// and a later unconfirmed copy from its own mailbox, stored inbound, which is not the customer's.
	replies []time.Time
}

// replyState is what the reads should derive for one invoice from its threads.
type replyState struct {
	awaiting  bool
	count     int
	lastReply *time.Time
}

// threadLog is one email log of a fixture thread.
type threadLog struct {
	direction, status, from string
	at                      time.Time
}

// mailbox records the thread mailbox of the scope in ctx, ar@flex.test in every scope, and returns its connection id.
func (f *reminderFixture) mailbox(t *testing.T, ctx context.Context) string {
	t.Helper()
	id := fmt.Sprintf("conn_%s_%08x", f.run, crc32.ChecksumIEEE([]byte(types.GetTenantID(ctx)+"/"+types.GetEnvironmentID(ctx))))
	_, err := f.client.Writer(ctx).ExecContext(ctx, `INSERT INTO connections (id, tenant_id, environment_id, name, provider_type, metadata,
		created_at, updated_at)
		VALUES ($1, $2, $3, 'AR mailbox', 'nylas', '{"email_address": "ar@flex.test"}'::jsonb, now(), now())
		ON CONFLICT (id) DO NOTHING`, id, types.GetTenantID(ctx), types.GetEnvironmentID(ctx))
	require.NoError(t, err)
	return id
}

func (f *reminderFixture) insertThread(t *testing.T, ctx context.Context, th threadSpec) {
	t.Helper()
	status, threadStatus := string(types.StatusPublished), "open"
	if th.archived {
		status = string(types.StatusArchived)
	}
	if th.closed {
		threadStatus = "closed"
	}
	db := f.client.Writer(ctx)
	_, err := db.ExecContext(ctx, `INSERT INTO email_threads (id, tenant_id, environment_id, status, created_at, updated_at, provider,
		provider_thread_id, thread_status, awaiting_reply, last_exchange_at, entity_type, entity_id, connection_id)
		VALUES ($1, $2, $3, $4, now(), now(), 'nylas', $1, $5, $6, $7, 'invoice', $8, $9)`,
		th.id, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), status, threadStatus, th.awaiting, th.exchangeAt, th.invoice,
		f.mailbox(t, ctx))
	require.NoError(t, err)
	logs := []threadLog{
		{"outbound", "published", "ar@flex.test", f.asOf.Add(-time.Minute)},
		{"inbound", "archived", "ap@acme.test", f.asOf.Add(-time.Second)},
		{"inbound", "published", "AR@Flex.test", f.asOf.Add(time.Minute)},
	}
	for _, at := range th.replies {
		logs = append(logs, threadLog{"inbound", "published", "ap@acme.test", at})
	}
	for k, l := range logs {
		_, err := db.ExecContext(ctx, `INSERT INTO email_logs (id, tenant_id, environment_id, status, entity_type, entity_id, customer_id,
			template_key, trigger, from_address, reply_to, to_addresses, subject, provider, delivery_status, direction, email_thread_id,
			sent_at, metadata, created_at, updated_at)
			VALUES ($1, $2, $3, $4, 'invoice', $5, 'cust_a', 'customer_reply', 'inbound', $9, '', '["ar@flex.test"]', 's',
			        'nylas', 'received', $6, $7, $8, '{}'::jsonb, now(), now())`,
			fmt.Sprintf("%s_m%d", th.id, k), types.GetTenantID(ctx), types.GetEnvironmentID(ctx), l.status, th.invoice, l.direction, th.id, l.at, l.from)
		require.NoError(t, err)
	}
}

// seedThreads gives the overdue invoices a mix of threads: awaiting, answered, closed, several per invoice (with ties on
// the newest exchange), archived ones and ones without an exchange; and look-alike threads of the other tenant and
// environment on the same invoice ids, which must not leak. It returns the reply state each invoice should read as.
func (f *reminderFixture) seedThreads(t *testing.T) map[string]replyState {
	t.Helper()
	hours := func(n int) *time.Time { return f.at(-time.Duration(n) * time.Hour) }
	var threads []threadSpec
	for i, s := range f.invoices {
		if !strings.Contains(s.id, "_od") || i%10 == 9 {
			continue
		}
		id := func(suffix string) string { return fmt.Sprintf("%s_t_%s", s.id, suffix) }
		reply := f.asOf.Add(-time.Duration(i%7) * time.Hour)
		switch i % 5 {
		case 0: // one thread, awaiting
			threads = append(threads, threadSpec{id: id("a"), invoice: s.id, awaiting: true, exchangeAt: hours(i + 1), replies: []time.Time{reply, reply.Add(-time.Hour)}})
		case 1: // an older awaiting thread was overtaken by a newer answered one
			threads = append(threads,
				threadSpec{id: id("a"), invoice: s.id, awaiting: true, exchangeAt: hours(10), replies: []time.Time{reply}},
				threadSpec{id: id("b"), invoice: s.id, exchangeAt: hours(1), replies: []time.Time{reply.Add(-time.Hour)}})
		case 2: // the newest live thread is closed and awaiting; a newer archived one does not count
			threads = append(threads,
				threadSpec{id: id("a"), invoice: s.id, exchangeAt: hours(10)},
				threadSpec{id: id("b"), invoice: s.id, awaiting: true, closed: true, exchangeAt: hours(2), replies: []time.Time{reply}},
				threadSpec{id: id("c"), invoice: s.id, archived: i%2 == 0, exchangeAt: hours(1), replies: []time.Time{f.asOf}})
		case 3: // two threads tie on the newest exchange; the larger id decides
			threads = append(threads,
				threadSpec{id: id("a"), invoice: s.id, awaiting: i%2 == 0, exchangeAt: hours(3)},
				threadSpec{id: id("b"), invoice: s.id, awaiting: i%2 == 1, exchangeAt: hours(3)})
		case 4: // a thread with no exchange yet never decides
			threads = append(threads, threadSpec{id: id("a"), invoice: s.id, awaiting: true, replies: []time.Time{reply}})
		}
	}

	want := map[string]replyState{}
	newest := map[string]threadSpec{}
	for _, th := range threads {
		f.insertThread(t, f.ctx, th)
		if th.archived {
			continue
		}
		st := want[th.invoice]
		for _, at := range th.replies {
			st.count++
			if st.lastReply == nil || at.After(*st.lastReply) {
				st.lastReply = lo.ToPtr(at)
			}
		}
		want[th.invoice] = st
		if n, ok := newest[th.invoice]; th.exchangeAt != nil &&
			(!ok || th.exchangeAt.After(*n.exchangeAt) || (th.exchangeAt.Equal(*n.exchangeAt) && th.id > n.id)) {
			newest[th.invoice] = th
		}
	}
	for invoice, th := range newest {
		st := want[invoice]
		st.awaiting = th.awaiting
		want[invoice] = st
	}

	for k, ctx := range []context.Context{f.other, f.otherEnv} {
		for _, s := range f.invoices {
			if strings.Contains(s.id, "_od") {
				f.insertThread(t, ctx, threadSpec{id: fmt.Sprintf("%s_iso%d", s.id, k), invoice: s.id, awaiting: true, exchangeAt: &f.asOf,
					replies: []time.Time{f.asOf, f.asOf}})
			}
		}
	}
	return want
}

// expectedReplies orders the invoices awaiting a reply as the Replies tab does: newest reply first, then largest balance.
func expectedReplies(rows []invSpec, state map[string]replyState) []invSpec {
	rows = lo.Filter(rows, func(s invSpec, _ int) bool { return state[s.id].awaiting })
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := state[rows[i].id].lastReply, state[rows[j].id].lastReply
		switch {
		case (a == nil) != (b == nil):
			return a != nil
		case a != nil && !a.Equal(*b):
			return a.After(*b)
		}
		if rows[i].remaining != rows[j].remaining {
			return rows[i].remaining > rows[j].remaining
		}
		return rows[i].id < rows[j].id
	})
	return rows
}

// expectedColumn is a board column with reply state: status columns leave out invoices awaiting a reply, which only
// the Replies column shows.
func (f *reminderFixture) expectedColumn(q collections.Query, column types.CollectionsColumnKey, state map[string]replyState) []invSpec {
	switch column {
	case types.CollectionsColumnReplied:
		return expectedReplies(f.expected(q, collections.InvoiceFilter{Column: types.CollectionsColumnOverdue}), state)
	case types.CollectionsColumnNotDue, types.CollectionsColumnPaidThisWeek:
		return f.expected(q, filterOfColumn(column))
	}
	return lo.Filter(f.expected(q, filterOfColumn(column)), func(s invSpec, _ int) bool { return !state[s.id].awaiting })
}

// The board totals, the reminder tab counts and the Replies list read the reply state of invoices with several threads
// exactly as the plain Go model derives it, and nothing from another tenant or environment.
func TestCollectionsRepository_ReplyStateReadsMatchThePlainGoExpectation(t *testing.T) {
	f := newReminderFixture(t)
	f.seed(t)
	state := f.seedThreads(t)
	awaitingCount := len(lo.PickBy(state, func(_ string, s replyState) bool { return s.awaiting }))
	require.Greater(t, awaitingCount, 5, "the fixture has invoices awaiting a reply")
	require.Greater(t, len(state)-awaitingCount, 5, "and invoices with threads that are not")

	for _, q := range f.queries() {
		board, err := f.board.Board(f.ctx, q, 4)
		require.NoError(t, err)
		for _, column := range types.CollectionsBoardColumns() {
			want := f.expectedColumn(q, column, state)
			col := board.Columns[column]
			label := fmt.Sprintf("q=%+v %s", q, column)
			require.Equal(t, len(want), col.Summary.Count, "%s count", label)
			require.Equal(t, totalsOf(want, column == types.CollectionsColumnPaidThisWeek), totalsMap(col.Summary.Totals), "%s totals", label)
			require.Equal(t, ids(want[:min(4, len(want))]), rowIDs(col.Rows), "%s rows", label)
			require.Equal(t, len(want) > 4, col.HasMore, "%s has_more", label)
		}

		summary, err := f.board.SummarizeReminders(f.ctx, q)
		require.NoError(t, err)
		overdue := f.expected(q, collections.InvoiceFilter{Column: types.CollectionsColumnOverdue})
		statuses := map[types.ReminderStatus]int{}
		for _, s := range overdue {
			statuses[f.status(s)] += lo.Ternary(state[s.id].awaiting, 0, 1)
		}
		require.Equal(t, len(expectedReplies(overdue, state)), summary.Replies, "q=%+v replies", q)
		require.Equal(t, statuses, summary.Statuses, "q=%+v statuses", q)
		require.Equal(t, len(overdue), summary.InvoiceCount, "q=%+v invoices", q)
		require.Equal(t, totalsOf(overdue, false), totalsMap(summary.Totals), "q=%+v totals", q)
	}
}

// Paging the Replies tab and a status tab walks the same rows in the same order, each with its reply count and latest
// reply drawn from its own scope's threads only.
func TestCollectionsRepository_RepliesPagesCarryTheirReplies(t *testing.T) {
	f := newReminderFixture(t)
	f.seed(t)
	state := f.seedThreads(t)
	awaiting, notAwaiting := true, false
	filters := []collections.InvoiceFilter{
		{Column: types.CollectionsColumnReplied, AwaitingReply: &awaiting},
		{Column: types.CollectionsColumnReplied, AwaitingReply: &awaiting, CustomerID: "cust_b"},
		{Column: types.CollectionsColumnOverdue, Statuses: types.ColumnStatuses(types.CollectionsColumnOverdue), AwaitingReply: &notAwaiting},
	}
	for _, filter := range filters {
		for _, q := range f.queries() {
			all := f.expected(q, collections.InvoiceFilter{Column: types.CollectionsColumnOverdue, Statuses: filter.Statuses, CustomerID: filter.CustomerID})
			want := expectedReplies(all, state)
			if !*filter.AwaitingReply {
				want = lo.Filter(all, func(s invSpec, _ int) bool { return !state[s.id].awaiting })
			}
			for _, size := range []int{1, 3, 7} {
				var got []collections.InvoiceWithReminder
				for page := 0; page < 200; page++ {
					rows, hasMore, err := f.board.ListInvoicesWithReminders(f.ctx, q, filter, page*size, size)
					require.NoError(t, err)
					got = append(got, rows...)
					if !hasMore {
						break
					}
				}
				label := fmt.Sprintf("filter=%+v q=%+v size=%d", filter, q, size)
				require.Equal(t, ids(want), rowIDs(got), label)
				for _, row := range got {
					st := state[row.InvoiceID]
					require.Equal(t, st.count, row.ReplyCount, "%s %s reply count", label, row.InvoiceID)
					require.Equal(t, st.lastReply != nil, row.LastReplyAt != nil, "%s %s last reply", label, row.InvoiceID)
					if st.lastReply != nil {
						require.True(t, st.lastReply.Equal(*row.LastReplyAt), "%s %s last reply %v, got %v", label, row.InvoiceID, st.lastReply, row.LastReplyAt)
					}
				}
			}
		}
	}
}
