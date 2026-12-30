package collections

import (
	"context"
	"time"

	collectionsdomain "github.com/flexprice/flexprice/internal/domain/collections"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
)

// dunningDecisionTimeout bounds how long a Reminders change waits for the invoice's Dunning run to take it.
const dunningDecisionTimeout = 5 * time.Second

// reminderDecision is a saved reminder change whose decision may belong to a Dunning run.
type reminderDecision struct {
	invoiceID  string
	prev, next *collectionsdomain.InvoiceReminder
}

// stepDecisions maps the status a person gave a Playbook-staged reminder to the decision its run takes.
var stepDecisions = map[types.ReminderStatus]models.StepDecisionAction{
	types.ReminderStatusApproved: models.StepDecisionApprove,
	types.ReminderStatusSkipped:  models.StepDecisionSkip,
	types.ReminderStatusHeld:     models.StepDecisionHold,
}

// tellDunningRun passes an approve, skip or hold of a Playbook-staged reminder to the invoice's run. The reminder is
// already saved and its email queued, so a run that is gone or no longer waits on this step is only logged.
func (s *reminderService) tellDunningRun(ctx context.Context, invoiceID string, prev, next *collectionsdomain.InvoiceReminder) {
	if prev == nil || !fromPlaybook(prev) || prev.ReminderStatus == next.ReminderStatus {
		return
	}
	action, ok := stepDecisions[next.ReminderStatus]
	if !ok {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, dunningDecisionTimeout)
	defer cancel()
	_, err := NewDunningService(s.ServiceParams).DecideStep(ctx, invoiceID, models.StepDecisionUpdate{ReminderID: next.ID, Action: action})
	switch {
	case err == nil:
	case ierr.IsNotFound(err) || ierr.IsValidation(err):
		s.Logger.Info(ctx, "Dunning run did not take the reminder decision", "invoice_id", invoiceID, "reminder_id", next.ID, "action", action, "reason", err.Error())
	default:
		s.Logger.Error(ctx, "failed to pass the reminder decision to the Dunning run", "invoice_id", invoiceID, "reminder_id", next.ID, "action", action, "error", err)
	}
}
