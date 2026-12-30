package collections

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/samber/lo"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/config"
	collectionsdomain "github.com/flexprice/flexprice/internal/domain/collections"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/playbook"
	pubsubRouter "github.com/flexprice/flexprice/internal/pubsub/router"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
)

// Reminder metadata keys a Playbook step writes, next to the original text.
const (
	reminderMetaIdempotencyKey    = "idempotency_key"
	reminderMetaPlaybookVersionID = "playbook_version_id"
	reminderMetaPlaybookStepID    = "playbook_step_id"
)

// dunningRunOutputKey is the workflow_runs output entry holding the run summary, next to one entry per step.
const dunningRunOutputKey = playbook.ReservedStepID

// DunningService is what DunningWorkflow's activities do: read the invoice, stage or send a Playbook step through
// the collections reminders, and project the run onto its workflow_runs row.
type DunningService interface {
	LoadInvoice(ctx context.Context, invoiceID string) (*models.DunningInvoice, error)
	// StageStep writes the step's reminder as pending, for a person to approve on the Reminders page.
	StageStep(ctx context.Context, in models.DunningStepInput) (*models.DunningStepResult, error)
	// QueueStep writes the step's reminder as approved and queues its email; it stages instead when the email can't be sent.
	QueueStep(ctx context.Context, in models.DunningStepInput) (*models.DunningStepResult, error)
	MarkPromiseMissed(ctx context.Context, in models.DunningPromiseInput) error
	PauseServices(ctx context.Context, in models.DunningStepInput) error
	ProjectRun(ctx context.Context, in models.DunningProjectionInput) error

	// StartRun starts an overdue invoice's run with the first Playbook it matches.
	StartRun(ctx context.Context, invoiceID string) error
	SignalPaymentReceived(ctx context.Context, invoiceID string) error
	SignalInvoiceVoided(ctx context.Context, invoiceID string) error
	DecideStep(ctx context.Context, invoiceID string, u models.StepDecisionUpdate) (*models.DunningStateView, error)
	// RecordPromise records an operator-entered promise to pay on the invoice's run.
	RecordPromise(ctx context.Context, invoiceID string, req *dto.RecordPromiseRequest) (*dto.RecordPromiseResponse, error)
	// GetInvoiceDunning reads the invoice's running run.
	GetInvoiceDunning(ctx context.Context, invoiceID string) (*dto.InvoiceDunningResponse, error)
	// RegisterHandler consumes invoice.overdue, invoice.update.payment and invoice.update.voided for the runs.
	RegisterHandler(router *pubsubRouter.Router, cfg *config.Configuration)
}

type dunningService struct {
	service.ServiceParams
	reminders *reminderService
}

func NewDunningService(params service.ServiceParams) DunningService {
	return &dunningService{
		ServiceParams: params,
		reminders:     &reminderService{ServiceParams: params},
	}
}

func (s *dunningService) LoadInvoice(ctx context.Context, invoiceID string) (*models.DunningInvoice, error) {
	inv, err := s.InvoiceRepo.Get(ctx, invoiceID)
	if err != nil {
		return nil, err
	}
	return &models.DunningInvoice{
		Owed:            inv.StillOwed(),
		Voided:          inv.InvoiceStatus == types.InvoiceStatusVoided,
		AmountPaid:      inv.AmountPaid,
		AmountRemaining: inv.AmountRemaining,
		Currency:        inv.Currency,
	}, nil
}

func (s *dunningService) StageStep(ctx context.Context, in models.DunningStepInput) (*models.DunningStepResult, error) {
	return s.writeStep(ctx, in, false)
}

func (s *dunningService) QueueStep(ctx context.Context, in models.DunningStepInput) (*models.DunningStepResult, error) {
	return s.writeStep(ctx, in, true)
}

// writeStep puts the step's text on the invoice's one reminder. A retried activity finds its own key and returns.
func (s *dunningService) writeStep(ctx context.Context, in models.DunningStepInput, send bool) (*models.DunningStepResult, error) {
	rows, customers, rc, err := s.reminders.load(ctx, []string{in.InvoiceID})
	if err != nil {
		return nil, err
	}
	row, c := rows[0], customers[rows[0].CustomerID]
	key := in.IdempotencyKey()
	if cur := row.Reminder; cur != nil && cur.Metadata[reminderMetaIdempotencyKey] == key {
		return &models.DunningStepResult{
			ReminderID: cur.ID,
			Staged:     cur.ReminderStatus != types.ReminderStatusApproved,
		}, nil
	}

	missed := lo.Ternary(in.PromiseMissed, in.PromisedDate, nil)
	mail, err := s.reminders.renderStep(row, c, rc, in.Step.Tone, missed)
	if err != nil {
		return nil, err
	}

	reason := ""
	if send {
		if err := s.reminders.requireApprovable(c); err != nil {
			send, reason = false, "The Playbook could not send this step on its own: "+ierr.DisplayMessage(err)
		}
	}
	// A person's hold outlasts the Playbook: the step is staged on the held reminder and waits for its release.
	if cur := row.Reminder; cur != nil && cur.ReminderStatus == types.ReminderStatusHeld {
		send, reason = false, cur.StatusReason
	}

	next := s.stepReminder(ctx, row, in, mail, key, send, reason, rc.now)
	err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if send {
			if err := s.reminders.queueEmail(txCtx, row, c, next); err != nil {
				return err
			}
		}
		return s.reminders.store(txCtx, row, next)
	})
	if err != nil {
		return nil, err
	}
	return &models.DunningStepResult{
		ReminderID: next.ID,
		Staged:     !send,
	}, nil
}

func (s *dunningService) stepReminder(ctx context.Context, row collectionsdomain.InvoiceWithReminder, in models.DunningStepInput, mail reminderMail, key string, send bool, reason string, now time.Time) *collectionsdomain.InvoiceReminder {
	seed := row.Reminder
	if seed == nil {
		seed = &collectionsdomain.InvoiceReminder{
			ID:        types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE_REMINDER),
			InvoiceID: row.InvoiceID,
			BaseModel: types.GetDefaultBaseModel(ctx),
		}
	}
	metadata := map[string]interface{}{
		reminderMetaIdempotencyKey:    key,
		reminderMetaPlaybookVersionID: in.PlaybookVersionID,
		reminderMetaPlaybookStepID:    in.Step.StepID,
	}
	status, approvedAt := types.ReminderStatusPending, (*time.Time)(nil)
	switch {
	case send:
		status, approvedAt = types.ReminderStatusApproved, lo.ToPtr(now)
	case seed.ReminderStatus == types.ReminderStatusHeld:
		status = types.ReminderStatusHeld
	}
	return collectionsdomain.NewInvoiceReminderBuilder(seed).
		WithMetadata(metadata).
		WithOriginal(mail.tone, mail.subject, mail.body).
		WithText(mail.tone, mail.subject, mail.body).
		WithStatus(status, reason, approvedAt).
		Build()
}

// renderStep writes a Playbook step's email: the reminder in the step's tone, citing the missed promise when the step
// follows one. Live steps and the Playbook preview both write their text here.
func (s *reminderService) renderStep(row collectionsdomain.InvoiceWithReminder, c *customer.Customer, rc reminderCtx, tone types.ReminderTone, missedPromise *time.Time) (reminderMail, error) {
	mail, err := s.render(row, c, rc, tone)
	if err != nil || missedPromise == nil {
		return mail, err
	}
	mail.body = withPromiseMissedLine(mail.body, *missedPromise)
	return mail, nil
}

// withPromiseMissedLine adds the promise-missed sentence after the greeting.
func withPromiseMissedLine(body string, promised time.Time) string {
	line := fmt.Sprintf("You let us know payment would arrive by %s, and we have not received it yet.", promised.UTC().Format("Jan 2"))
	greeting, rest, ok := strings.Cut(body, "\n\n")
	if !ok {
		return line + "\n\n" + body
	}
	return greeting + "\n\n" + line + "\n\n" + rest
}

// MarkPromiseMissed records nothing outside the run: promises live in the run state and its workflow_runs output
// until the promises table lands with the Dunning replies work.
func (s *dunningService) MarkPromiseMissed(ctx context.Context, in models.DunningPromiseInput) error {
	s.Logger.Info(ctx, "dunning promise missed", "invoice_id", in.InvoiceID, "promised_date", in.Promise.PromisedDate, "source", in.Promise.Source)
	return nil
}

// PauseServices runs once a person approves a Playbook's pause services step. It only records the approval on the
// run: the existing subscription pause stops billing and cancels the subscription after its grace period, which is
// not what non-payment should do.
func (s *dunningService) PauseServices(ctx context.Context, in models.DunningStepInput) error {
	s.Logger.Info(ctx, "dunning pause services approved but not executed: no service-pause primitive", "invoice_id", in.InvoiceID, "step_id", in.Step.StepID)
	return nil
}

// ProjectRun writes the run's steps and summary to its workflow_runs row; the final projection completes the row.
func (s *dunningService) ProjectRun(ctx context.Context, in models.DunningProjectionInput) error {
	output := dunningRunOutput(in)
	if in.Final {
		_, err := s.WorkflowRunRepo.MarkCompleted(ctx, in.WorkflowRunID, output, clock.Now())
		return err
	}
	_, err := s.WorkflowRunRepo.UpdateOutput(ctx, in.WorkflowRunID, output)
	return err
}

func dunningRunOutput(in models.DunningProjectionInput) types.WorkflowRunOutput {
	output := types.WorkflowRunOutput{}
	for _, step := range in.Steps {
		output[step.StepID] = types.WorkflowStepResult{
			Status: types.WorkflowStepStatusSucceeded,
			Output: map[string]interface{}{
				"status":      step.Status,
				"at":          step.At,
				"reminder_id": step.ReminderID,
			},
		}
	}

	summary := map[string]interface{}{
		"playbook_id":         in.PlaybookID,
		"playbook_version_id": in.PlaybookVersionID,
		"outcome":             string(in.State.Outcome),
		"promises":            in.State.Promises,
		"promises_used":       in.State.PromisesUsed(),
		"pauses":              in.State.Pauses,
		"next":                in.Next,
	}
	if in.Invoice != nil {
		summary["amount_paid"] = in.Invoice.AmountPaid.String()
		summary["currency"] = in.Invoice.Currency
	}
	if p := in.State.ActivePromise(); p != nil {
		summary["active_hold_until"] = p.HoldEnd
	}
	output[dunningRunOutputKey] = types.WorkflowStepResult{
		Status: types.WorkflowStepStatusSucceeded,
		Output: summary,
	}
	return output
}
