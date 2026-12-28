package service

import (
	"context"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/promise"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// promiseStates lists the state of each of the invoice's promises.
func (f *reminderFixture) promiseStates(ctx context.Context, t *testing.T, invoiceID string) []string {
	t.Helper()
	all, err := listInvoicePromises(ctx, f.params(f.reminders), []string{invoiceID})
	require.NoError(t, err)
	return lo.Map(all, func(p *promise.Promise, _ int) string { return string(p.State) })
}

func (f *reminderFixture) reminderStatus(ctx context.Context, t *testing.T, invoiceID string) types.ReminderStatus {
	t.Helper()
	got, err := f.svc.Get(ctx, invoiceID)
	require.NoError(t, err)
	return got.Status
}

func (f *reminderFixture) accept(ctx context.Context, t *testing.T, invoiceID string, payload types.ReplyTriagePayload) *dto.TriageReplyResponse {
	t.Helper()
	x := f.reading(ctx, t, invoiceID, payload)
	got, err := f.svc.TriageReply(ctx, invoiceID, &dto.TriageReplyRequest{SuggestionID: x.ID, Decision: types.ReplyTriageAccept})
	require.NoError(t, err)
	return got
}

// What accepting a promise records: one dated promise, one per tranche sharing a group, or one needing a date; each
// holds the pending reminder, and a newer promise supersedes the open ones.
func TestPromise_AcceptRecordsAndHolds(t *testing.T) {
	tranches := types.ReplyTriagePayload{Intent: types.ReplyIntentPromiseToPay, Extracted: types.ReplyTriageExtracted{
		Tranches: []types.PromiseTranche{{Amount: decimal.NewFromInt(40), Date: dayFromNow(2)}, {Amount: decimal.NewFromInt(60), Date: dayFromNow(9)}}}}
	tests := []struct {
		name       string
		payload    types.ReplyTriagePayload
		wantStates []types.PromiseState
		wantGroup  bool
	}{
		{name: "dated", payload: promiseOn(dayFromNow(3)), wantStates: []types.PromiseState{types.PromiseStateActive}},
		{name: "undated needs a date", payload: types.ReplyTriagePayload{Intent: types.ReplyIntentPromiseToPay},
			wantStates: []types.PromiseState{types.PromiseStateNeedsDate}},
		{name: "tranches share a group", payload: tranches, wantGroup: true,
			wantStates: []types.PromiseState{types.PromiseStateActive, types.PromiseStateActive}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, ctx := emailFixture(t, emailsOn)
			got := f.accept(ctx, t, "a1", tt.payload)

			require.Equal(t, tt.wantStates, lo.Map(got.Promises, func(p dto.PromiseResponse, _ int) types.PromiseState { return p.State }))
			groups := lo.Uniq(lo.Map(got.Promises, func(p dto.PromiseResponse, _ int) string { return lo.FromPtr(p.TrancheGroupID) }))
			require.Equal(t, tt.wantGroup, len(groups) == 1 && groups[0] != "")
			require.Equal(t, types.ReminderStatusHeld, f.reminderStatus(ctx, t, "a1"))
			rows, err := replyTriageFields(ctx, f.params(f.reminders), []string{"a1"})
			require.NoError(t, err)
			require.Equal(t, len(tt.wantStates), rows["a1"].Promise.Tranches, "the row counts the open instalments")

			f.accept(ctx, t, "a1", promiseOn(dayFromNow(20)))
			open, err := listInvoicePromises(ctx, f.params(f.reminders), []string{"a1"}, types.OpenPromiseStates()...)
			require.NoError(t, err)
			require.Len(t, open, 1, "the newer promise supersedes the earlier ones")
		})
	}
}

// A queued reminder email is skipped at dispatch while a promise holds the invoice, and goes once it no longer does.
func TestPromise_DispatchSkipsTheReminderEmailWhileHeld(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	_, err := f.svc.UpdateReminder(ctx, "a1", setStatus(types.ReminderStatusApproved, ""))
	require.NoError(t, err)
	f.accept(ctx, t, "a1", promiseOn(dayFromNow(3)))

	f.dispatch(t, ctx)
	require.Empty(t, f.sent.all(), "the promise holds the reminder back")
	e, ok := lo.Find(f.emails(t, ctx, "a1"), func(e *emaillog.EmailLog) bool { return e.TemplateKey == types.EmailTemplateInvoicePaymentReminder })
	require.True(t, ok)
	require.Equal(t, types.EmailDeliveryStatusSkipped, e.DeliveryStatus)
	require.Equal(t, promiseHoldReason, lo.FromPtr(e.StatusReason))
}

// A promise needing a date is dated in place, a dated one is moved by a new row, and a cancelled one releases the
// reminder it held; a closed promise cannot change.
func TestPromise_UpdateDatesMovesAndCancels(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	undated := f.accept(ctx, t, "a1", types.ReplyTriagePayload{Intent: types.ReplyIntentPromiseToPay}).Promises[0]

	dated, err := f.svc.UpdatePromise(ctx, undated.ID, &dto.UpdatePromiseRequest{PromisedDate: lo.ToPtr(dayFromNow(4))})
	require.NoError(t, err)
	require.Equal(t, undated.ID, dated.ID)
	require.Equal(t, types.PromiseStateActive, dated.State)

	moved, err := f.svc.UpdatePromise(ctx, dated.ID, &dto.UpdatePromiseRequest{PromisedDate: lo.ToPtr(dayFromNow(8))})
	require.NoError(t, err)
	require.NotEqual(t, dated.ID, moved.ID)
	require.Equal(t, dayFromNow(8), lo.FromPtr(moved.PromisedDate))
	require.ElementsMatch(t, []string{"superseded", "active"}, f.promiseStates(ctx, t, "a1"))

	cancelled, err := f.svc.UpdatePromise(ctx, moved.ID, &dto.UpdatePromiseRequest{Cancel: true})
	require.NoError(t, err)
	require.Equal(t, types.PromiseStateCancelled, cancelled.State)
	require.Equal(t, types.ReminderStatusPending, f.reminderStatus(ctx, t, "a1"), "no promise holds the invoice any more")

	_, err = f.svc.UpdatePromise(ctx, moved.ID, &dto.UpdatePromiseRequest{Cancel: true})
	requireKind(t, err, ierr.ErrVersionConflict)
}

// The sweep marks a promise past its grace broken and returns the reminder it held to pending; one within its grace
// is left alone.
func TestPromise_SweepBreaksExpiredPromisesAndReleasesTheirReminders(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	f.overdue(t, ctx, "a2", "cust_1", 50, 3)
	f.accept(ctx, t, "a1", promiseOn(dayFromNow(-10)))
	f.accept(ctx, t, "a2", promiseOn(dayFromNow(3)))

	(&reminderService{ServiceParams: f.params(f.reminders)}).sweepBrokenPromises(ctx)

	require.Equal(t, []string{"broken"}, f.promiseStates(ctx, t, "a1"))
	require.Equal(t, types.ReminderStatusPending, f.reminderStatus(ctx, t, "a1"))
	require.Equal(t, []string{"active"}, f.promiseStates(ctx, t, "a2"))
	require.Equal(t, types.ReminderStatusHeld, f.reminderStatus(ctx, t, "a2"))
}
