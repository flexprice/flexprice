package service

import (
	"context"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/promise"
	"github.com/flexprice/flexprice/internal/domain/suggestion"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// promiseHoldReason marks a reminder held by a promise to pay, so only those are released when the promise ends.
const promiseHoldReason = "promise_active"

// TriageReply settles one reading of a customer reply. Lock order: the invoice's conversation lock (as intake and
// the triage workflow take it), the suggestion row, then the invoice row (before promises and reminders, as
// settlement takes it). The review's guard is review_status = pending: a second decision gets 409. The reply is sent
// after commit through the console reply path, keyed by the suggestion id.
func (s *reminderService) TriageReply(ctx context.Context, invoiceID string, req *dto.TriageReplyRequest) (*dto.TriageReplyResponse, error) {
	if err := requireCollectionsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	var reviewed *suggestion.StoredSuggestion
	var created []*promise.Promise
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := lockInvoiceConversation(txCtx, s.ServiceParams, invoiceID); err != nil {
			return err
		}
		sug, err := s.pendingReading(txCtx, invoiceID, req.SuggestionID)
		if err != nil {
			return err
		}
		override := reviewedPayload(sug, req)
		reviewed = sug.NewReview(req.Decision.ReviewStatus(), override, types.GetUserID(txCtx), clock.Now())
		if req.SendReply && strings.TrimSpace(reviewed.EffectivePayload().DraftReply.Body) == "" {
			return ierr.NewError("empty reply").WithHint("The reply to send is empty. Write it in edited_draft_body.").Mark(ierr.ErrValidation)
		}
		if err := s.SuggestionRepo.Review(txCtx, reviewed); err != nil {
			return err
		}
		if req.Decision == types.ReplyTriageReject || reviewed.EffectivePayload().Intent != types.ReplyIntentPromiseToPay {
			return nil
		}
		created, err = s.recordPromises(txCtx, invoiceID, reviewed)
		return err
	})
	if err != nil {
		return nil, err
	}
	resp := &dto.TriageReplyResponse{Suggestion: dto.NewSuggestionResponse(reviewed), Promises: dto.NewPromiseResponses(created)}
	if req.SendReply {
		if resp.ReplyEmailLogID, err = s.sendTriageReply(ctx, invoiceID, reviewed, req); err != nil {
			return nil, err
		}
	}
	return resp, nil
}

// pendingReading loads the invoice's reply reading id, locked, and refuses one already settled.
func (s *reminderService) pendingReading(ctx context.Context, invoiceID, id string) (*suggestion.StoredSuggestion, error) {
	sug, err := s.SuggestionRepo.GetForUpdate(ctx, id)
	if err != nil {
		return nil, err
	}
	if sug.EntityType != types.SystemEntityTypeInvoice || sug.EntityID != invoiceID || sug.SuggestionType != types.SuggestionTypeReplyTriage {
		return nil, ierr.NewError("suggestion not found").WithHint("This reply reading was not found for the invoice").Mark(ierr.ErrNotFound)
	}
	if sug.ReviewStatus != types.SuggestionStatusPending {
		return nil, ierr.NewError("suggestion already reviewed").
			WithHint("This reply was already triaged. Reload to see the decision.").
			Mark(ierr.ErrVersionConflict)
	}
	return sug, nil
}

// reviewedPayload is what the decision settles on instead of the suggestion, or nil when it keeps it as suggested.
func reviewedPayload(sug *suggestion.StoredSuggestion, req *dto.TriageReplyRequest) *types.ReplyTriagePayload {
	if req.Decision == types.ReplyTriageReject {
		return nil
	}
	p := sug.Payload
	if req.EditedPayload != nil {
		p = *req.EditedPayload
	}
	if req.OverrideIntent != nil {
		p.Intent = *req.OverrideIntent
	}
	p.SuggestedAction = p.Intent.SuggestedAction()
	if req.EditedDraftBody != nil {
		p.DraftReply.Body = *req.EditedDraftBody
	}
	if p.Extracted.Tranches == nil {
		p.Extracted.Tranches = []types.PromiseTranche{}
	}
	if req.Decision == types.ReplyTriageAccept && req.EditedDraftBody == nil {
		return nil
	}
	return &p
}

// recordPromises records the promise a reading settled on, or one per tranche sharing a group, superseding the
// invoice's open promises, and holds its pending reminder. It runs under the triage's locks; the invoice row is
// locked first, as settlement locks it before marking promises kept.
func (s *reminderService) recordPromises(ctx context.Context, invoiceID string, sug *suggestion.StoredSuggestion) ([]*promise.Promise, error) {
	inv, err := s.InvoiceRepo.GetForUpdate(ctx, invoiceID)
	if err != nil {
		return nil, err
	}
	if invoiceSettled(inv) {
		return nil, ierr.NewError("invoice is settled").WithHint("This invoice is already paid, so there is no promise to record.").Mark(ierr.ErrInvalidOperation)
	}
	graceDays, loc, err := s.promiseTerms(ctx, inv.CustomerID)
	if err != nil {
		return nil, err
	}
	created := newPromises(ctx, inv, sug, graceDays, loc)
	if _, err := s.PromiseRepo.ResolveForInvoice(ctx, invoiceID, types.OpenPromiseStates(), types.PromiseStateSuperseded,
		types.PromiseResolvedSuperseded); err != nil {
		return nil, err
	}
	if err := s.PromiseRepo.CreateMany(ctx, created); err != nil {
		return nil, err
	}
	return created, s.holdReminder(ctx, invoiceID)
}

// promiseTerms are the environment's grace days and the customer's time zone (UTC when unset or unknown).
func (s *reminderService) promiseTerms(ctx context.Context, customerID string) (int, *time.Location, error) {
	cfg, err := GetSetting[types.CollectionsConfig](NewSettingsService(s.ServiceParams).(*settingsService), ctx, types.SettingKeyCollectionsConfig)
	if err != nil {
		return 0, nil, err
	}
	loc := time.UTC
	c, err := s.CustomerRepo.Get(ctx, customerID)
	if err != nil && !ierr.IsNotFound(err) {
		return 0, nil, err
	}
	if c != nil && c.Timezone != "" {
		if l, err := time.LoadLocation(c.Timezone); err == nil {
			loc = l
		}
	}
	return cfg.PromiseGraceDays, loc, nil
}

func newPromises(ctx context.Context, inv *invoice.Invoice, sug *suggestion.StoredSuggestion, graceDays int, loc *time.Location) []*promise.Promise {
	x := sug.EffectivePayload().Extracted
	base := func() *promise.Promise {
		return &promise.Promise{
			ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PROMISE), EnvironmentID: types.GetEnvironmentID(ctx),
			InvoiceID: inv.ID, CustomerID: inv.CustomerID, SourceEmailLogID: sug.SourceEmailLogID, TrancheIndex: 1,
			Currency: inv.Currency, GraceDays: graceDays, State: types.PromiseStateNeedsDate, BaseModel: types.GetDefaultBaseModel(ctx),
		}
	}
	if len(x.Tranches) >= 2 {
		group := types.GenerateUUID()
		out := make([]*promise.Promise, 0, len(x.Tranches))
		for i, t := range x.Tranches {
			p := base()
			p.TrancheGroupID, p.TrancheIndex, p.PromisedAmount = &group, i+1, t.Amount
			out = append(out, dated(p, t.Date, loc))
		}
		return out
	}
	p := base()
	p.PromisedAmount = lo.FromPtrOr(x.PromisedAmount, inv.AmountRemaining)
	if x.PromisedDate == nil {
		return []*promise.Promise{p}
	}
	return []*promise.Promise{dated(p, *x.PromisedDate, loc)}
}

// dated makes p active on day (YYYY-MM-DD, validated before), its grace ending in the customer's time zone.
func dated(p *promise.Promise, day string, loc *time.Location) *promise.Promise {
	date, err := types.ParseCalendarDate(day)
	if err != nil {
		return p
	}
	return p.Dated(date, p.GraceDays, types.PromiseGraceUntil(date, p.GraceDays, loc))
}

// holdReminder moves the invoice's pending reminder to held for the promise. An invoice not yet overdue has no
// reminder to hold; one already decided is left as the operator set it.
func (s *reminderService) holdReminder(ctx context.Context, invoiceID string) error {
	return s.moveReminder(ctx, invoiceID, types.ReminderStatusPending, types.ReminderStatusHeld, promiseHoldReason)
}

// releaseReminder returns a reminder held by a promise to pending; one held for any other reason stays held.
func (s *reminderService) releaseReminder(ctx context.Context, invoiceID string) error {
	return s.moveReminder(ctx, invoiceID, types.ReminderStatusHeld, types.ReminderStatusPending, "")
}

func (s *reminderService) moveReminder(ctx context.Context, invoiceID string, from, to types.ReminderStatus, reason string) error {
	rows, customers, rc, err := s.load(ctx, []string{invoiceID})
	if ierr.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	row := rows[0]
	if reminderStatusOf(row) != from || (from == types.ReminderStatusHeld && row.Reminder.StatusReason != promiseHoldReason) {
		return nil
	}
	next, err := s.plan(ctx, row, customers[row.CustomerID], rc, &dto.UpdateReminderRequest{Status: to, StatusReason: reason})
	if err != nil || next == nil {
		return err
	}
	return s.store(ctx, row, next)
}

// sendTriageReply sends the settled draft into the reply's thread through the console reply path, keyed by the
// suggestion so a retry sends it once. The decision is already saved when this runs.
func (s *reminderService) sendTriageReply(ctx context.Context, invoiceID string, sug *suggestion.StoredSuggestion, req *dto.TriageReplyRequest) (*string, error) {
	threadID := lo.FromPtr(req.ThreadID)
	if threadID == "" {
		msg, err := s.EmailLogRepo.Get(ctx, lo.FromPtr(sug.SourceEmailLogID))
		if err != nil {
			return nil, err
		}
		threadID = lo.FromPtr(msg.EmailThreadID)
	}
	sent, err := s.ReplyToThread(ctx, invoiceID, threadID, sug.ID, &dto.SendEmailThreadReplyRequest{BodyText: sug.EffectivePayload().DraftReply.Body})
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("The decision was saved, but the reply was not sent. Send it from the conversation.").
			Error()
	}
	return &sent.ID, nil
}

// UpdatePromise dates a promise that needs a date (activating it), moves an active promise's date (superseding it
// with a new row), or cancels it. Lock order as triage: conversation lock, invoice row, then the promise row; the
// write's guard is the promise's state (Repository.Update).
func (s *reminderService) UpdatePromise(ctx context.Context, id string, req *dto.UpdatePromiseRequest) (*dto.PromiseResponse, error) {
	if err := requireCollectionsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	found, err := s.PromiseRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	var out *promise.Promise
	err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := lockInvoiceConversation(txCtx, s.ServiceParams, found.InvoiceID); err != nil {
			return err
		}
		inv, err := s.InvoiceRepo.GetForUpdate(txCtx, found.InvoiceID)
		if err != nil {
			return err
		}
		p, err := s.PromiseRepo.GetForUpdate(txCtx, id)
		if err != nil {
			return err
		}
		if !p.State.IsOpen() {
			return ierr.NewErrorf("promise is %s", p.State).WithHintf("This promise is already %s.", p.State).Mark(ierr.ErrVersionConflict)
		}
		if req.Cancel {
			out = p.Resolved(types.PromiseStateCancelled, types.PromiseResolvedManual, clock.Now())
			if err := s.PromiseRepo.Update(txCtx, out, p.State); err != nil {
				return err
			}
			return s.releaseIfUnheld(txCtx, inv.ID)
		}
		out, err = s.redate(txCtx, inv, p, *req.PromisedDate)
		return err
	})
	if err != nil {
		return nil, err
	}
	resp := dto.NewPromiseResponse(out)
	return &resp, nil
}

// redate activates a promise needing a date in place, or supersedes an active one with a copy on the new date.
func (s *reminderService) redate(ctx context.Context, inv *invoice.Invoice, p *promise.Promise, day string) (*promise.Promise, error) {
	_, loc, err := s.promiseTerms(ctx, inv.CustomerID)
	if err != nil {
		return nil, err
	}
	if p.State == types.PromiseStateNeedsDate {
		next := dated(p, day, loc)
		return next, s.PromiseRepo.Update(ctx, next, p.State)
	}
	if err := s.PromiseRepo.Update(ctx, p.Resolved(types.PromiseStateSuperseded, types.PromiseResolvedSuperseded, clock.Now()), p.State); err != nil {
		return nil, err
	}
	moved := *p
	moved.ID, moved.State, moved.ResolvedAt, moved.ResolvedReason = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PROMISE), types.PromiseStateNeedsDate, nil, nil
	moved.BaseModel = types.GetDefaultBaseModel(ctx)
	next := dated(&moved, day, loc)
	return next, s.PromiseRepo.CreateMany(ctx, []*promise.Promise{next})
}

// releaseIfUnheld returns a promise-held reminder to pending once no promise holds the invoice any more.
func (s *reminderService) releaseIfUnheld(ctx context.Context, invoiceID string) error {
	held, err := s.PromiseRepo.HoldsReminders(ctx, invoiceID, clock.Now())
	if err != nil || held {
		return err
	}
	return s.releaseReminder(ctx, invoiceID)
}

// brokenPromiseBatch bounds one sweep; the next dispatch run takes the rest.
const brokenPromiseBatch = 200

// sweepBrokenPromises marks active promises whose grace ended broken (grace_expired) and releases the reminders
// they held. Documented cross-tenant job: the id listing spans tenants, every write is scoped to the promise's
// tenant and environment. No job is needed for correctness (the dispatch guard reads grace_until); this keeps states
// and the queue current. Each promise is settled in its own transaction under the conversation lock and invoice row.
func sweepBrokenPromises(ctx context.Context, p ServiceParams) error {
	now := clock.Now()
	expired, err := p.PromiseRepo.ListExpiredActive(ctx, now, brokenPromiseBatch)
	if err != nil {
		return err
	}
	svc := &reminderService{ServiceParams: p}
	var firstErr error
	for _, e := range expired {
		scoped := types.SetEnvironmentID(types.SetTenantID(ctx, e.TenantID), e.EnvironmentID)
		if err := svc.breakPromise(scoped, e.InvoiceID, e.ID, now); err != nil {
			p.Logger.Error(scoped, "could not mark an expired promise broken", "error", err, "promise_id", e.ID)
			firstErr = lo.Ternary(firstErr == nil, err, firstErr)
		}
	}
	return firstErr
}

func (s *reminderService) breakPromise(ctx context.Context, invoiceID, id string, now time.Time) error {
	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := lockInvoiceConversation(txCtx, s.ServiceParams, invoiceID); err != nil {
			return err
		}
		if _, err := s.InvoiceRepo.GetForUpdate(txCtx, invoiceID); err != nil {
			return err
		}
		p, err := s.PromiseRepo.GetForUpdate(txCtx, id)
		if err != nil {
			return err
		}
		// Re-read under lock: settled, cancelled or moved meanwhile, it is left alone.
		if p.State != types.PromiseStateActive || p.HoldsReminders(now) {
			return nil
		}
		if err := s.PromiseRepo.Update(txCtx, p.Resolved(types.PromiseStateBroken, types.PromiseResolvedGraceExpired, now), p.State); err != nil {
			return err
		}
		return s.releaseIfUnheld(txCtx, invoiceID)
	})
}
