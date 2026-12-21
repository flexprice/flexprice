package models

import (
	"fmt"
	"time"

	"github.com/flexprice/flexprice/internal/playbook"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

// DunningWorkflowID is the one Temporal workflow ID an invoice's Dunning run can have.
func DunningWorkflowID(environmentID, invoiceID string) string {
	return fmt.Sprintf("dunning:%s:%s", environmentID, invoiceID)
}

// DunningIdempotencyKey is the key of one Playbook step's email for one invoice.
func DunningIdempotencyKey(versionID, invoiceID, stepID string) string {
	return fmt.Sprintf("pb:%s:%s:%s", versionID, invoiceID, stepID)
}

// DunningScope is the tenant, environment and invoice every Dunning activity acts in.
type DunningScope struct {
	TenantID      string `json:"tenant_id"`
	EnvironmentID string `json:"environment_id"`
	InvoiceID     string `json:"invoice_id"`
	WorkflowRunID string `json:"workflow_run_id"`
}

// DunningWorkflowInput starts or continues an invoice's Dunning run, pinned to one Playbook version.
type DunningWorkflowInput struct {
	DunningScope
	PlaybookID        string          `json:"playbook_id"`
	PlaybookVersionID string          `json:"playbook_version_id"`
	Config            playbook.Config `json:"config"`
	// State and Steps are empty on the first start and carry the run's progress across continue-as-new.
	State *playbook.State     `json:"state,omitempty"`
	Steps []DunningStepRecord `json:"steps,omitempty"`
	// OverdueAt and CustomerTimezone seed the state on the first start.
	OverdueAt        time.Time `json:"overdue_at"`
	CustomerTimezone string    `json:"customer_timezone"`
}

// Signals, Updates and the Query of DunningWorkflow.
const (
	DunningSignalPaymentReceived = "PaymentReceived"
	DunningSignalInvoiceVoided   = "InvoiceVoided"
	DunningSignalMessageReceived = "MessageReceived"
	DunningSignalBounceDetected  = "BounceDetected"
	DunningSignalCaseReleased    = "CaseReleased"
	DunningUpdateStepDecision    = "StepDecision"
	DunningUpdateRecordPromise   = "RecordPromise"
	DunningUpdateReplyDecision   = "ReplyDecision"
	DunningQueryState            = "State"
)

// DunningInvalidUpdateErrorType is the Temporal error type of an Update the run rejected.
const DunningInvalidUpdateErrorType = "invalid_dunning_update"

// Activities of DunningWorkflow.
const (
	ActivityDunningLoadInvoice       = "DunningLoadInvoiceActivity"
	ActivityDunningStageDraft        = "DunningStageDraftActivity"
	ActivityDunningQueueSend         = "DunningQueueSendActivity"
	ActivityDunningMarkPromiseMissed = "DunningMarkPromiseMissedActivity"
	ActivityDunningPauseServices     = "DunningPauseServicesActivity"
	ActivityDunningProject           = "DunningProjectRunActivity"
)

// PaymentReceivedSignal asks the run to re-read the invoice.
type PaymentReceivedSignal struct {
	PaymentID string `json:"payment_id,omitempty"`
}

type InvoiceVoidedSignal struct{}

// MessageReceivedSignal is an inbound reply. Nothing sends it yet: inbound email lands with the Dunning replies work.
type MessageReceivedSignal struct {
	EmailMessageID string `json:"email_message_id"`
	// OutOfOfficeUntil is set for an out-of-office reply with a return date.
	OutOfOfficeUntil *time.Time `json:"out_of_office_until,omitempty"`
}

// BounceDetectedSignal pauses sends until the contact is fixed. Nothing sends it yet.
type BounceDetectedSignal struct {
	Address string `json:"address"`
}

// CaseReleasedSignal resumes a run paused for a dispute or a bounce.
type CaseReleasedSignal struct {
	Reason playbook.PauseReason `json:"reason,omitempty"`
}

// StepDecisionAction is a person's decision on a staged step.
type StepDecisionAction string

const (
	StepDecisionApprove StepDecisionAction = "approve"
	StepDecisionEdit    StepDecisionAction = "edit"
	StepDecisionSkip    StepDecisionAction = "skip"
	StepDecisionHold    StepDecisionAction = "hold"
)

// StepDecisionUpdate decides the staged step, named by its reminder or, for pause services, its step id.
type StepDecisionUpdate struct {
	ReminderID string             `json:"reminder_id,omitempty"`
	StepID     string             `json:"step_id,omitempty"`
	Action     StepDecisionAction `json:"action"`
}

// RecordPromiseUpdate records a payment promise on the run.
type RecordPromiseUpdate struct {
	playbook.PromiseInput
}

type RecordPromiseResult struct {
	Decision playbook.PromiseDecision `json:"decision"`
	State    DunningStateView         `json:"state"`
}

// ReplyIntent is what an accepted reply means for the run.
type ReplyIntent string

const (
	ReplyIntentPromiseToPay   ReplyIntent = "promise_to_pay"
	ReplyIntentPromiseToReply ReplyIntent = "promise_to_reply"
	ReplyIntentSaysPaid       ReplyIntent = "says_paid"
	ReplyIntentDispute        ReplyIntent = "dispute"
	ReplyIntentQuestion       ReplyIntent = "question"
	ReplyIntentContactChange  ReplyIntent = "contact_change"
)

// ReplyDecisionUpdate applies an accepted reply. Nothing sends it yet: suggestions land with the Dunning replies work.
type ReplyDecisionUpdate struct {
	SuggestionID string           `json:"suggestion_id"`
	Intent       ReplyIntent      `json:"intent"`
	PromisedDate *time.Time       `json:"promised_date,omitempty"`
	Amount       *decimal.Decimal `json:"amount,omitempty"`
	ReplyBy      *time.Time       `json:"reply_by,omitempty"`
}

// DunningStateView is what the State Query and the Updates return.
type DunningStateView struct {
	InvoiceID         string                 `json:"invoice_id"`
	PlaybookID        string                 `json:"playbook_id"`
	PlaybookVersionID string                 `json:"playbook_version_id"`
	Next              playbook.Action        `json:"next"`
	ActiveHoldUntil   *time.Time             `json:"active_hold_until,omitempty"`
	PromisesUsed      int                    `json:"promises_used"`
	MaxPromises       int                    `json:"max_promises"`
	Pauses            []playbook.PauseReason `json:"pauses"`
	State             playbook.State         `json:"state"`
}

// DunningInvoice is what the run reads about its invoice before acting.
type DunningInvoice struct {
	Owed            bool            `json:"owed"`
	Voided          bool            `json:"voided"`
	AmountPaid      decimal.Decimal `json:"amount_paid"`
	AmountRemaining decimal.Decimal `json:"amount_remaining"`
	Currency        string          `json:"currency"`
}

// DunningStepInput is one step the run acts on.
type DunningStepInput struct {
	DunningScope
	PlaybookVersionID string                     `json:"playbook_version_id"`
	Step              playbook.Step              `json:"step"`
	PromiseMissed     bool                       `json:"promise_missed"`
	PromisedDate      *time.Time                 `json:"promised_date,omitempty"`
	ApprovalMode      types.PlaybookApprovalMode `json:"approval_mode"`
}

// IdempotencyKey is the step's email key.
func (in DunningStepInput) IdempotencyKey() string {
	return DunningIdempotencyKey(in.PlaybookVersionID, in.InvoiceID, in.Step.StepID)
}

type DunningStepResult struct {
	ReminderID string `json:"reminder_id,omitempty"`
	// Staged is set when the step waits for approval, including an auto step whose email can't be sent.
	Staged bool `json:"staged"`
}

// DunningPromiseInput is a promise the run marked missed.
type DunningPromiseInput struct {
	DunningScope
	Promise playbook.Promise `json:"promise"`
}

// DunningProjectionInput writes the run's progress to its workflow_runs row.
type DunningProjectionInput struct {
	DunningScope
	PlaybookID        string              `json:"playbook_id"`
	PlaybookVersionID string              `json:"playbook_version_id"`
	State             playbook.State      `json:"state"`
	Next              playbook.Action     `json:"next"`
	Steps             []DunningStepRecord `json:"steps"`
	Invoice           *DunningInvoice     `json:"invoice,omitempty"`
	Final             bool                `json:"final"`
}

// DunningStepRecord is what the run did with one step.
type DunningStepRecord struct {
	StepID     string    `json:"step_id"`
	Status     string    `json:"status"`
	At         time.Time `json:"at"`
	ReminderID string    `json:"reminder_id,omitempty"`
}

// Step record statuses.
const (
	DunningStepSent     = "sent"
	DunningStepStaged   = "staged"
	DunningStepApproved = "approved"
	DunningStepSkipped  = "skipped"
	DunningStepHeld     = "held"
)
