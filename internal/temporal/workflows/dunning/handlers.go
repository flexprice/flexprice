package dunning

import (
	"github.com/flexprice/flexprice/internal/playbook"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// register installs the State Query and the StepDecision, RecordPromise and ReplyDecision Updates.
func (r *run) register(ctx workflow.Context) error {
	if err := workflow.SetQueryHandler(ctx, models.DunningQueryState, func() (models.DunningStateView, error) {
		return r.view(ctx), nil
	}); err != nil {
		return err
	}

	if err := workflow.SetUpdateHandlerWithOptions(ctx, models.DunningUpdateStepDecision,
		func(ctx workflow.Context, u models.StepDecisionUpdate) (models.DunningStateView, error) {
			r.decideStep(ctx, u)
			return r.view(ctx), nil
		},
		workflow.UpdateHandlerOptions{Validator: r.validateStepDecision},
	); err != nil {
		return err
	}

	if err := workflow.SetUpdateHandlerWithOptions(ctx, models.DunningUpdateRecordPromise,
		func(ctx workflow.Context, u models.RecordPromiseUpdate) (models.RecordPromiseResult, error) {
			decision := playbook.RecordPromise(r.in.Config, r.st, u.PromiseInput, workflow.Now(ctx))
			r.poke()
			return models.RecordPromiseResult{
				Decision: decision,
				State:    r.view(ctx),
			}, nil
		},
		workflow.UpdateHandlerOptions{Validator: r.validatePromise},
	); err != nil {
		return err
	}

	return workflow.SetUpdateHandlerWithOptions(ctx, models.DunningUpdateReplyDecision,
		func(ctx workflow.Context, u models.ReplyDecisionUpdate) (models.DunningStateView, error) {
			r.applyReply(ctx, u)
			return r.view(ctx), nil
		},
		workflow.UpdateHandlerOptions{Validator: r.validateReplyDecision},
	)
}

func (r *run) view(ctx workflow.Context) models.DunningStateView {
	v := models.DunningStateView{
		InvoiceID:         r.in.InvoiceID,
		PlaybookID:        r.in.PlaybookID,
		PlaybookVersionID: r.in.PlaybookVersionID,
		Next:              playbook.NextAction(r.in.Config, r.st, workflow.Now(ctx)),
		PromisesUsed:      r.st.PromisesUsed(),
		MaxPromises:       r.in.Config.PromiseConfig.MaxPromises,
		Pauses:            append([]playbook.PauseReason{}, r.st.Pauses...),
		State:             *r.st,
	}
	if p := r.st.ActivePromise(); p != nil {
		v.ActiveHoldUntil = p.HoldEnd
	}
	return v
}

func (r *run) validateStepDecision(u models.StepDecisionUpdate) error {
	if !lo.Contains([]models.StepDecisionAction{models.StepDecisionApprove, models.StepDecisionEdit, models.StepDecisionSkip, models.StepDecisionHold}, u.Action) {
		return invalid("action must be approve, edit, skip or hold")
	}
	p := r.st.Pending
	switch {
	case r.st.Done:
		return invalid("the Dunning run has ended")
	case p == nil:
		return invalid("no step is waiting for a decision")
	case u.ReminderID != "" && u.ReminderID != p.ReminderID:
		return invalid("the reminder is not the step waiting for a decision")
	case (u.ReminderID == "" || u.StepID != "") && u.StepID != p.StepID:
		// Every step on an invoice reuses one reminder, so the step ID keeps a late decision off the next step.
		return invalid("the step is not the one waiting for a decision")
	}
	return nil
}

func (r *run) decideStep(ctx workflow.Context, u models.StepDecisionUpdate) {
	now, p := workflow.Now(ctx), r.st.Pending
	step := r.in.Config.Steps[p.StepIndex]
	switch u.Action {
	case models.StepDecisionApprove:
		r.st.Resume(playbook.PauseStepHeld)
		if step.Action == types.PlaybookStepActionPauseServices {
			r.approvedPause = true
			break
		}
		// The Reminders page queued the approved email; the run only moves on.
		r.record(p.StepID, models.DunningStepApproved, now, p.ReminderID)
		r.st.CompleteStep(now, true)
	case models.StepDecisionSkip:
		r.st.Resume(playbook.PauseStepHeld)
		r.record(p.StepID, models.DunningStepSkipped, now, p.ReminderID)
		r.st.CompleteStep(now, false)
	case models.StepDecisionHold:
		r.st.Pause(playbook.PauseStepHeld)
		r.record(p.StepID, models.DunningStepHeld, now, p.ReminderID)
	}
	r.poke()
}

func (r *run) validatePromise(u models.RecordPromiseUpdate) error {
	switch {
	case r.st.Done:
		return invalid("the Dunning run has ended")
	case u.PromisedDate.IsZero():
		return invalid("promised_date is required")
	}
	return nil
}

func (r *run) validateReplyDecision(u models.ReplyDecisionUpdate) error {
	switch {
	case r.st.Done:
		return invalid("the Dunning run has ended")
	case u.Intent == models.ReplyIntentPromiseToPay && u.PromisedDate == nil:
		return invalid("promised_date is required for a promise to pay")
	case u.Intent == models.ReplyIntentPromiseToReply && u.ReplyBy == nil:
		return invalid("reply_by is required for a promise to reply")
	case !lo.Contains([]models.ReplyIntent{
		models.ReplyIntentPromiseToPay, models.ReplyIntentPromiseToReply, models.ReplyIntentSaysPaid,
		models.ReplyIntentDispute, models.ReplyIntentQuestion, models.ReplyIntentContactChange,
	}, u.Intent):
		return invalid("intent is not a reply intent")
	}
	return nil
}

// applyReply applies the intent a person accepted for an inbound reply and ends the reply-review pause.
func (r *run) applyReply(ctx workflow.Context, u models.ReplyDecisionUpdate) {
	now := workflow.Now(ctx)
	r.st.Resume(playbook.PauseReplyReview)
	switch u.Intent {
	case models.ReplyIntentPromiseToPay:
		playbook.RecordPromise(r.in.Config, r.st, playbook.PromiseInput{
			PromisedDate: *u.PromisedDate,
			Amount:       u.Amount,
			Source:       "reply:" + u.SuggestionID,
			Approved:     true,
		}, now)
	case models.ReplyIntentPromiseToReply:
		// A promise to reply holds the steps due before the reply date; it is not a payment promise.
		until := *u.ReplyBy
		r.st.ReplyHoldUntil = &until
	case models.ReplyIntentDispute:
		r.st.Pause(playbook.PauseDispute)
	case models.ReplyIntentSaysPaid:
		r.recheck = true
	}
	r.poke()
}

// receiveSignal reads one Signal and applies it; with async it reports whether a Signal was waiting.
func (r *run) receiveSignal(ctx workflow.Context, name string, ch workflow.ReceiveChannel, async bool) bool {
	recv := func(v interface{}) bool {
		if async {
			return ch.ReceiveAsync(v)
		}
		ch.Receive(ctx, v)
		return true
	}

	switch name {
	case models.DunningSignalPaymentReceived:
		var s models.PaymentReceivedSignal
		if !recv(&s) {
			return false
		}
		r.recheck = true
	case models.DunningSignalInvoiceVoided:
		var s models.InvoiceVoidedSignal
		if !recv(&s) {
			return false
		}
		r.st.Finish(playbook.OutcomeVoided)
	case models.DunningSignalMessageReceived:
		var s models.MessageReceivedSignal
		if !recv(&s) {
			return false
		}
		r.onMessage(s)
	case models.DunningSignalBounceDetected:
		var s models.BounceDetectedSignal
		if !recv(&s) {
			return false
		}
		r.st.Pause(playbook.PauseBounce)
	case models.DunningSignalCaseReleased:
		var s models.CaseReleasedSignal
		if !recv(&s) {
			return false
		}
		r.onRelease(s)
	}
	r.dirty = true
	return true
}

// onMessage pauses automatic steps while a reply awaits review; an out-of-office reply only delays the next step.
func (r *run) onMessage(s models.MessageReceivedSignal) {
	if s.OutOfOfficeUntil != nil {
		if r.in.Config.ReplyConfig.OutOfOffice == types.PlaybookOutOfOfficeDelay {
			until := *s.OutOfOfficeUntil
			r.st.DelayUntil = &until
		}
		return
	}
	if r.in.Config.ReplyConfig.PauseOnReply {
		r.st.Pause(playbook.PauseReplyReview)
	}
}

func (r *run) onRelease(s models.CaseReleasedSignal) {
	if s.Reason != "" {
		r.st.Resume(s.Reason)
		return
	}
	r.st.Resume(playbook.PauseDispute)
	r.st.Resume(playbook.PauseBounce)
}

func invalid(msg string) error {
	return temporal.NewNonRetryableApplicationError(msg, models.DunningInvalidUpdateErrorType, nil)
}
