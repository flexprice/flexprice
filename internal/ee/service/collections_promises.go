package service

import (
	"context"
	"sort"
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

// Promises to pay are composed here from the promise repository's CRUD. Every write runs after the invoice row is
// locked (InvoiceRepo.GetForUpdate), as settlement locks it before marking promises kept, so lock order is
// conversation lock (when taken), invoice row, then promise rows.

// promiseHoldReason marks a reminder held by a promise to pay, so only those are released when the promise ends.
const promiseHoldReason = "promise_active"

// listInvoicePromises returns the invoices' promises in one of states (any state when empty), newest first.
func listInvoicePromises(ctx context.Context, p ServiceParams, invoiceIDs []string, states ...types.PromiseState) ([]*promise.Promise, error) {
	if len(invoiceIDs) == 0 {
		return []*promise.Promise{}, nil
	}
	filter := types.NewPromiseFilter()
	filter.InvoiceIDs, filter.States = invoiceIDs, states
	return p.PromiseRepo.List(ctx, filter)
}

// resolveInvoicePromises moves the invoice's promises in one of from to state for reason and returns them. Each row
// is locked and re-read before it is written: the guard is its state, so a promise resolved meanwhile is left alone.
func resolveInvoicePromises(ctx context.Context, p ServiceParams, invoiceID string, from []types.PromiseState,
	state types.PromiseState, reason types.PromiseResolvedReason) ([]*promise.Promise, error) {
	listed, err := listInvoicePromises(ctx, p, []string{invoiceID}, from...)
	if err != nil {
		return nil, err
	}
	// Locked in id order, so two writers on one invoice cannot lock its promises in opposite orders.
	sort.Slice(listed, func(i, j int) bool { return listed[i].ID < listed[j].ID })
	resolved := make([]*promise.Promise, 0, len(listed))
	now := clock.Now()
	for _, l := range listed {
		cur, err := p.PromiseRepo.GetForUpdate(ctx, l.ID)
		if err != nil {
			return nil, err
		}
		if !lo.Contains(from, cur.State) {
			continue
		}
		next := cur.Resolved(state, reason, now)
		if err := p.PromiseRepo.Update(ctx, next); err != nil {
			return nil, err
		}
		resolved = append(resolved, next)
	}
	return resolved, nil
}

// invoiceHeldByPromise reports whether a promise holds the invoice's reminders at now (Promise.HoldsReminders).
func invoiceHeldByPromise(ctx context.Context, p ServiceParams, invoiceID string, now time.Time) (bool, error) {
	open, err := listInvoicePromises(ctx, p, []string{invoiceID}, types.OpenPromiseStates()...)
	if err != nil {
		return false, err
	}
	return lo.ContainsBy(open, func(x *promise.Promise) bool { return x.HoldsReminders(now) }), nil
}

// recordPromises records the promise a reading settled on, or one per tranche sharing a group, superseding the
// invoice's open promises, and holds its pending reminder. It runs under the triage's locks, then locks the invoice
// row before any promise.
func (s *reminderService) recordPromises(ctx context.Context, invoiceID string, sug *suggestion.StoredSuggestion) ([]*promise.Promise, error) {
	inv, err := s.InvoiceRepo.GetForUpdate(ctx, invoiceID)
	if err != nil {
		return nil, err
	}
	if invoiceSettled(inv) {
		return nil, ierr.NewError("invoice is settled").
			WithHint("This invoice is already paid, so there is no promise to record.").
			Mark(ierr.ErrInvalidOperation)
	}
	graceDays, loc, err := s.promiseTerms(ctx, inv.CustomerID)
	if err != nil {
		return nil, err
	}
	created := newPromises(ctx, inv, sug, graceDays, loc)
	if _, err := resolveInvoicePromises(ctx, s.ServiceParams, invoiceID, types.OpenPromiseStates(),
		types.PromiseStateSuperseded, types.PromiseResolvedSuperseded); err != nil {
		return nil, err
	}
	for _, p := range created {
		if err := s.PromiseRepo.Create(ctx, p); err != nil {
			return nil, err
		}
	}
	return created, s.holdReminder(ctx, invoiceID)
}

// promiseTerms are the environment's grace days (collections_config.promise_grace_days) and the customer's time
// zone, UTC when unset or unknown.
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

// newPromises builds the promises a reading settled on: one per tranche when it names two or more, else one for the
// promised amount (the amount remaining when none), needing a date when it names none.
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

// releaseIfUnheld returns a reminder held by a promise to pending once no promise holds the invoice any more; one
// held for any other reason stays held.
func (s *reminderService) releaseIfUnheld(ctx context.Context, invoiceID string) error {
	held, err := invoiceHeldByPromise(ctx, s.ServiceParams, invoiceID, clock.Now())
	if err != nil || held {
		return err
	}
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

// UpdatePromise dates a promise that needs a date (activating it), moves an active promise's date (superseding it
// with a new row), or cancels it. Lock order as triage: conversation lock, invoice row, then the promise row, whose
// state read under the lock is the write's guard.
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
			if err := s.PromiseRepo.Update(txCtx, out); err != nil {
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
		return next, s.PromiseRepo.Update(ctx, next)
	}
	if err := s.PromiseRepo.Update(ctx, p.Resolved(types.PromiseStateSuperseded, types.PromiseResolvedSuperseded, clock.Now())); err != nil {
		return nil, err
	}
	moved := *p
	moved.ID, moved.State, moved.ResolvedAt, moved.ResolvedReason = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PROMISE), types.PromiseStateNeedsDate, nil, nil
	moved.BaseModel = types.GetDefaultBaseModel(ctx)
	next := dated(&moved, day, loc)
	return next, s.PromiseRepo.Create(ctx, next)
}

// brokenPromiseBatch bounds one sweep; the next dispatch run takes the rest.
const brokenPromiseBatch = 200

// sweepBrokenPromises marks active promises whose grace ended broken (grace_expired) and releases the reminders they
// held. Documented cross-tenant job: the listing spans tenants (PromiseFilter.AcrossTenants), every follow-up runs
// scoped to the promise's tenant and environment. The dispatch guard reads grace_until, so this only keeps states
// and the queue current. Each promise is settled in its own transaction under the conversation lock and invoice row.
func sweepBrokenPromises(ctx context.Context, p ServiceParams) error {
	now := clock.Now()
	filter := &types.PromiseFilter{
		QueryFilter: types.NewDefaultQueryFilter(), States: []types.PromiseState{types.PromiseStateActive},
		GraceEndedBefore: &now, AcrossTenants: true,
	}
	filter.Limit = lo.ToPtr(brokenPromiseBatch)
	expired, err := p.PromiseRepo.List(ctx, filter)
	if err != nil {
		return err
	}
	svc := &reminderService{ServiceParams: p}
	var firstErr error
	for _, e := range expired {
		scoped := types.SetEnvironmentID(types.SetTenantID(ctx, e.TenantID), e.EnvironmentID)
		if err := svc.breakPromise(scoped, e.InvoiceID, e.ID, now); err != nil {
			p.Logger.Error(scoped, "could not mark an expired promise broken", "error", err, "promise_id", e.ID)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// breakPromise marks the promise id broken once its grace ended at now, and releases the reminder it held.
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
		if err := s.PromiseRepo.Update(txCtx, p.Resolved(types.PromiseStateBroken, types.PromiseResolvedGraceExpired, now)); err != nil {
			return err
		}
		return s.releaseIfUnheld(txCtx, invoiceID)
	})
}
