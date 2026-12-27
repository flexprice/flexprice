package service

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/suggestion"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

// reading records a customer reply to the invoice and a pending reading of it as payload, and returns the reading.
func (f *reminderFixture) reading(t *testing.T, ctx context.Context, invoiceID string, payload types.ReplyTriagePayload) *suggestion.StoredSuggestion {
	t.Helper()
	f.customerReplied(t, ctx, invoiceID, clock.Now().Add(-time.Hour))
	filter := types.NewEmailLogFilter()
	filter.EntityIDs, filter.Direction = []string{invoiceID}, types.EmailDirectionInbound
	replies, err := f.logs.List(ctx, filter)
	require.NoError(t, err)
	msgID := replies[0].ID
	if payload.Extracted.Tranches == nil {
		payload.Extracted.Tranches = []types.PromiseTranche{}
	}
	x := &suggestion.StoredSuggestion{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUGGESTION), EntityType: types.SystemEntityTypeInvoice, EntityID: invoiceID,
		SourceEmailLogID: &msgID, SuggestionType: types.SuggestionTypeReplyTriage, Source: types.SuggestionSourceAI, Confidence: 90,
		Payload: payload, ReviewStatus: types.SuggestionStatusPending, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	require.NoError(t, f.readings.Create(ctx, x))
	return x
}

func promiseOn(day string) types.ReplyTriagePayload {
	return types.ReplyTriagePayload{Intent: types.ReplyIntentPromiseToPay, Extracted: types.ReplyTriageExtracted{PromisedDate: lo.ToPtr(day)},
		DraftReply: types.ReplyDraft{Subject: "Re: Invoice", Body: "Thanks, noted."}}
}

func dayFromNow(days int) string {
	return types.UTCDay(clock.Now()).AddDate(0, 0, days).Format(time.DateOnly)
}

// A reading is settled once: whichever decision lands first wins and every later one gets 409, while requests that
// could not apply are refused before anything is written.
func TestTriageReply_SettlesAReadingOnce(t *testing.T) {
	tests := []struct {
		name       string
		req        dto.TriageReplyRequest
		wantStatus types.SuggestionStatus
		wantErr    error
	}{
		{name: "accept keeps the reading", req: dto.TriageReplyRequest{Decision: types.ReplyTriageAccept}, wantStatus: types.SuggestionStatusAccepted},
		{name: "reject keeps nothing", req: dto.TriageReplyRequest{Decision: types.ReplyTriageReject}, wantStatus: types.SuggestionStatusRejected},
		{name: "change intent overrides it", req: dto.TriageReplyRequest{Decision: types.ReplyTriageChangeIntent,
			OverrideIntent: lo.ToPtr(types.ReplyIntentDispute)}, wantStatus: types.SuggestionStatusOverridden},
		{name: "edit needs an edit", req: dto.TriageReplyRequest{Decision: types.ReplyTriageEdit}, wantErr: ierr.ErrValidation},
		{name: "a rejected reading sends nothing", req: dto.TriageReplyRequest{Decision: types.ReplyTriageReject, SendReply: true},
			wantErr: ierr.ErrValidation},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, ctx := emailFixture(t, emailsOn)
			x := f.reading(t, ctx, "a1", types.ReplyTriagePayload{Intent: types.ReplyIntentQuestion})
			req := tt.req
			req.SuggestionID = x.ID

			got, err := f.svc.TriageReply(ctx, "a1", &req)
			if tt.wantErr != nil {
				requireKind(t, err, tt.wantErr)
				stored, err := f.readings.Get(ctx, x.ID)
				require.NoError(t, err)
				require.Equal(t, types.SuggestionStatusPending, stored.ReviewStatus, "a refused request writes nothing")
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantStatus, got.Suggestion.Status)

			_, err = f.svc.TriageReply(ctx, "a1", &dto.TriageReplyRequest{SuggestionID: x.ID, Decision: types.ReplyTriageAccept})
			requireKind(t, err, ierr.ErrVersionConflict)
		})
	}
}

// A reading belongs to its invoice: settling it through another invoice finds nothing.
func TestTriageReply_ReadingOfAnotherInvoiceIsNotFound(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	f.overdue(t, ctx, "a2", "cust_1", 50, 3)
	x := f.reading(t, ctx, "a1", types.ReplyTriagePayload{Intent: types.ReplyIntentQuestion})

	_, err := f.svc.TriageReply(ctx, "a2", &dto.TriageReplyRequest{SuggestionID: x.ID, Decision: types.ReplyTriageAccept})
	requireKind(t, err, ierr.ErrNotFound)
}

// The thread shows each read message's reading, and the list and detail rows show the newest awaiting reply's intent,
// whether a reading awaits review, and the current promise.
func TestTriageReply_ReadingsShowOnThreadsRowsAndDetail(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	x := f.reading(t, ctx, "a1", promiseOn(dayFromNow(3)))

	threads, err := f.svc.ListThreads(ctx, "a1")
	require.NoError(t, err)
	require.Equal(t, x.ID, threads.Threads[0].Messages[0].Suggestion.ID)
	list, err := f.svc.List(ctx, &dto.ListRemindersRequest{})
	require.NoError(t, err)
	require.Equal(t, dto.ReplyTriageFields{ReplyIntent: lo.ToPtr(types.ReplyIntentPromiseToPay), TriagePending: true},
		list.Drafts[0].ReplyTriageFields)

	_, err = f.svc.TriageReply(ctx, "a1", &dto.TriageReplyRequest{SuggestionID: x.ID, Decision: types.ReplyTriageAccept})
	require.NoError(t, err)
	got, err := f.svc.Get(ctx, "a1")
	require.NoError(t, err)
	require.False(t, got.TriagePending)
	require.Equal(t, types.PromiseStateActive, got.Promise.State)
	require.Equal(t, dayFromNow(3), lo.FromPtr(got.Promise.PromisedDate))
	require.Len(t, lo.FromPtr(got.Promises), 1)
}
