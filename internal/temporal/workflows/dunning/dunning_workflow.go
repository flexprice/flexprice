// Package dunning runs one Dunning Playbook for one overdue invoice as a Temporal workflow.
package dunning

import (
	"time"

	"github.com/flexprice/flexprice/internal/playbook"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// loopChangeID versions the run loop. Runs sleep for weeks, so a change to how the loop acts must add a new
// version here and branch on workflow.GetVersion so sleeping runs replay their old logic.
const (
	loopChangeID      = "dunning-run-loop"
	loopVersion       = 1
	activityTimeout   = 2 * time.Minute
	projectionTimeout = time.Minute
)

// DunningWorkflow chases one overdue invoice with its pinned Playbook version until it is paid, voided, stopped,
// or the sequence ends. It computes every wait with playbook.NextAction, so a promise or a pause arriving mid-wait
// changes the next due time.
func DunningWorkflow(ctx workflow.Context, in models.DunningWorkflowInput) error {
	_ = workflow.GetVersion(ctx, loopChangeID, workflow.DefaultVersion, loopVersion)

	r := newRun(ctx, in)
	if err := r.register(ctx); err != nil {
		return err
	}
	r.project(ctx)

	for !r.st.Done {
		// A payment Signal only asks for the invoice to be read again; it is read before the run waits or acts.
		if r.recheck {
			r.recheck = false
			owed, err := r.stillOwed(ctx)
			if err != nil {
				return err
			}
			if !owed {
				break
			}
		}

		now := workflow.Now(ctx)
		next := playbook.NextAction(r.in.Config, r.st, now)
		if next.Kind == playbook.ActionDone {
			r.st.Finish(playbook.OutcomeCompleted)
			break
		}
		if next.Kind == playbook.ActionWait || !next.Due(now) {
			if err := r.wait(ctx, next); err != nil {
				return err
			}
		} else if err := r.act(ctx, next); err != nil {
			return err
		}
		if r.dirty {
			r.project(ctx)
		}
		if !r.st.Done && workflow.GetInfo(ctx).GetContinueAsNewSuggested() {
			return r.continueAsNew(ctx)
		}
	}

	r.finalProjection(ctx)
	return nil
}

// run is the state of one DunningWorkflow execution.
type run struct {
	in      models.DunningWorkflowInput
	st      *playbook.State
	steps   []models.DunningStepRecord
	invoice *models.DunningInvoice
	// recheck makes the run re-read the invoice before it waits again.
	recheck bool
	// approvedPause is the pause services step a person approved; the loop acts on it.
	approvedPause bool
	dirty         bool
	wake          workflow.Channel
	signals       []signalChannel
}

type signalChannel struct {
	name string
	ch   workflow.ReceiveChannel
}

// signalNames is in a fixed order: the Selector must add channels deterministically.
var signalNames = []string{
	models.DunningSignalPaymentReceived, models.DunningSignalInvoiceVoided, models.DunningSignalMessageReceived,
	models.DunningSignalBounceDetected, models.DunningSignalCaseReleased,
}

func newRun(ctx workflow.Context, in models.DunningWorkflowInput) *run {
	st := in.State
	if st == nil {
		st = playbook.NewState(in.OverdueAt, in.CustomerTimezone)
	}
	r := &run{
		in:      in,
		st:      st,
		steps:   in.Steps,
		recheck: in.Recheck,
		wake:    workflow.NewBufferedChannel(ctx, 1),
	}
	for _, name := range signalNames {
		r.signals = append(r.signals, signalChannel{
			name: name,
			ch:   workflow.GetSignalChannel(ctx, name),
		})
	}
	return r
}

func (r *run) poke() {
	r.dirty = true
	r.wake.SendAsync(struct{}{})
}

// wait blocks until the next action is due, a Signal arrives, or an Update changes the state.
func (r *run) wait(ctx workflow.Context, next playbook.Action) error {
	sel := workflow.NewSelector(ctx)
	tctx, cancel := workflow.WithCancel(ctx)
	defer cancel()
	if next.At != nil {
		sel.AddFuture(workflow.NewTimer(tctx, next.At.Sub(workflow.Now(ctx))), func(workflow.Future) {})
	}
	sel.AddReceive(r.wake, func(c workflow.ReceiveChannel, _ bool) { c.Receive(ctx, nil) })
	for _, sc := range r.signals {
		name := sc.name
		sel.AddReceive(sc.ch, func(c workflow.ReceiveChannel, _ bool) { r.receiveSignal(ctx, name, c, false) })
	}
	sel.Select(ctx)

	if r.approvedPause {
		r.approvedPause = false
		if err := r.pauseServices(ctx); err != nil {
			return err
		}
	}
	return nil
}

// act does the due action after checking the invoice is still owed.
func (r *run) act(ctx workflow.Context, next playbook.Action) error {
	owed, err := r.stillOwed(ctx)
	if err != nil || !owed {
		return err
	}

	// A promise, pause or decision taken during the invoice read can change what is due; the loop recomputes it.
	now := workflow.Now(ctx)
	again := playbook.NextAction(r.in.Config, r.st, now)
	if again.Kind != next.Kind || again.StepIndex != next.StepIndex || !again.Due(now) {
		return nil
	}
	next = again
	r.dirty = true

	switch next.Kind {
	case playbook.ActionHoldEnd:
		missed := r.st.ActivePromise()
		if missed == nil || !playbook.EndHold(r.in.Config, r.st, now) {
			return nil
		}
		in := models.DunningPromiseInput{
			DunningScope: r.in.DunningScope,
			Promise:      *missed,
		}
		return workflow.ExecuteActivity(r.activityCtx(ctx), models.ActivityDunningMarkPromiseMissed, in).Get(ctx, nil)
	case playbook.ActionStop:
		r.st.Finish(playbook.StopOutcome(r.in.Config))
		return nil
	case playbook.ActionStep:
		return r.actOnStep(ctx, next, now)
	}
	return nil
}

func (r *run) actOnStep(ctx workflow.Context, next playbook.Action, now time.Time) error {
	step := r.in.Config.Steps[next.StepIndex]
	in := models.DunningStepInput{
		DunningScope:      r.in.DunningScope,
		PlaybookVersionID: r.in.PlaybookVersionID,
		Step:              step,
		PromiseMissed:     next.PromiseMissed,
		PromisedDate:      r.st.LastMissedPromiseDate(),
		ApprovalMode:      types.PlaybookApprovalModeAuto,
	}

	if step.Action == types.PlaybookStepActionPauseServices {
		// Pause services always waits for a person: there is no service-pause primitive to run on its own.
		r.st.StageStep(next, now, "")
		r.record(step.StepID, models.DunningStepStaged, now, "")
		return nil
	}

	activity := models.ActivityDunningQueueSend
	if next.NeedsApproval {
		activity, in.ApprovalMode = models.ActivityDunningStageDraft, types.PlaybookApprovalModeAsk
	}
	var res models.DunningStepResult
	if err := workflow.ExecuteActivity(r.activityCtx(ctx), activity, in).Get(ctx, &res); err != nil {
		return err
	}
	if next.NeedsApproval || res.Staged {
		r.st.StageStep(next, now, res.ReminderID)
		r.record(step.StepID, models.DunningStepStaged, now, res.ReminderID)
		return nil
	}
	// The touch is when the email was queued, so a queue that finishes the next day still counts for that day.
	queuedAt := workflow.Now(ctx)
	r.st.CompleteStep(queuedAt, true)
	r.record(step.StepID, models.DunningStepSent, queuedAt, res.ReminderID)
	return nil
}

func (r *run) pauseServices(ctx workflow.Context) error {
	pending := r.st.Pending
	if pending == nil {
		return nil
	}
	in := models.DunningStepInput{
		DunningScope:      r.in.DunningScope,
		PlaybookVersionID: r.in.PlaybookVersionID,
		Step:              r.in.Config.Steps[pending.StepIndex],
		ApprovalMode:      types.PlaybookApprovalModeAsk,
	}
	if err := workflow.ExecuteActivity(r.activityCtx(ctx), models.ActivityDunningPauseServices, in).Get(ctx, nil); err != nil {
		return err
	}
	now := workflow.Now(ctx)
	r.record(pending.StepID, models.DunningStepApproved, now, "")
	r.st.CompleteStep(now, false)
	r.dirty = true
	return nil
}

// stillOwed re-reads the invoice and ends the run when it is paid or voided.
func (r *run) stillOwed(ctx workflow.Context) (bool, error) {
	var inv models.DunningInvoice
	if err := workflow.ExecuteActivity(r.activityCtx(ctx), models.ActivityDunningLoadInvoice, r.in.DunningScope).Get(ctx, &inv); err != nil {
		return false, err
	}
	r.invoice = &inv
	switch {
	case inv.Voided:
		r.st.Finish(playbook.OutcomeVoided)
	case !inv.Owed:
		r.st.Finish(playbook.OutcomePaid)
	default:
		return true, nil
	}
	r.dirty = true
	return false, nil
}

func (r *run) record(stepID, status string, at time.Time, reminderID string) {
	r.steps = append(r.steps, models.DunningStepRecord{
		StepID:     stepID,
		Status:     status,
		At:         at,
		ReminderID: reminderID,
	})
}

func (r *run) activityCtx(ctx workflow.Context) workflow.Context {
	return workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: activityTimeout,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    5 * time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    5 * time.Minute,
			MaximumAttempts:    10,
		},
	})
}

// project writes the run's progress to its workflow_runs row; a failed projection never stops the run.
func (r *run) project(ctx workflow.Context) {
	r.dirty = false
	pctx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: projectionTimeout,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 5},
	})
	if err := workflow.ExecuteActivity(pctx, models.ActivityDunningProject, r.projection(ctx, false)).Get(ctx, nil); err != nil {
		workflow.GetLogger(ctx).Warn("dunning projection failed", "invoice_id", r.in.InvoiceID, "error", err)
	}
}

func (r *run) finalProjection(ctx workflow.Context) {
	dctx, cancel := workflow.NewDisconnectedContext(ctx)
	defer cancel()
	pctx := workflow.WithActivityOptions(dctx, workflow.ActivityOptions{
		StartToCloseTimeout: projectionTimeout,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 0},
	})
	if err := workflow.ExecuteActivity(pctx, models.ActivityDunningProject, r.projection(ctx, true)).Get(dctx, nil); err != nil {
		workflow.GetLogger(ctx).Error("dunning final projection failed", "invoice_id", r.in.InvoiceID, "error", err)
	}
}

func (r *run) projection(ctx workflow.Context, final bool) models.DunningProjectionInput {
	return models.DunningProjectionInput{
		DunningScope:      r.in.DunningScope,
		PlaybookID:        r.in.PlaybookID,
		PlaybookVersionID: r.in.PlaybookVersionID,
		State:             *r.st,
		Next:              playbook.NextAction(r.in.Config, r.st, workflow.Now(ctx)),
		Steps:             r.steps,
		Invoice:           r.invoice,
		Final:             final,
	}
}

// continueAsNew projects the run, lets running Updates finish and drains buffered Signals into the state, then
// restarts with the state. Nothing yields between the drain and the restart, so no Signal is dropped.
func (r *run) continueAsNew(ctx workflow.Context) error {
	r.project(ctx)
	if err := workflow.Await(ctx, func() bool { return workflow.AllHandlersFinished(ctx) }); err != nil {
		return err
	}
	for _, sc := range r.signals {
		for r.receiveSignal(ctx, sc.name, sc.ch, true) {
		}
	}

	next := r.in
	next.State = r.st
	next.Steps = r.steps
	next.Recheck = r.recheck
	return workflow.NewContinueAsNewError(ctx, DunningWorkflow, next)
}
