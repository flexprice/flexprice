package dto

import (
	"context"
	"encoding/json"
	"time"

	"github.com/flexprice/flexprice/internal/domain/workflow"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/playbook"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
	"github.com/shopspring/decimal"
)

// CreatePlaybookRequest adds a Playbook just above the locked catch-all.
type CreatePlaybookRequest struct {
	Name    string          `json:"name" validate:"required,max=255"`
	Enabled *bool           `json:"enabled,omitempty"`
	Config  json.RawMessage `json:"config" swaggertype:"object" validate:"required"`
}

func (r *CreatePlaybookRequest) Validate() error {
	return validator.ValidateRequest(r)
}

// UpdatePlaybookRequest changes a Playbook. A config saves a new immutable version; running invoices keep theirs.
type UpdatePlaybookRequest struct {
	Name    *string         `json:"name,omitempty" validate:"omitempty,min=1,max=255"`
	Enabled *bool           `json:"enabled,omitempty"`
	Config  json.RawMessage `json:"config,omitempty" swaggertype:"object"`
}

func (r *UpdatePlaybookRequest) Validate() error {
	if err := validator.ValidateRequest(r); err != nil {
		return err
	}
	if r.Name == nil && r.Enabled == nil && len(r.Config) == 0 {
		return ierr.NewError("nothing to update").
			WithHint("Send at least one of name, enabled or config.").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// ReorderPlaybooksRequest lists every Playbook except the catch-all, first match first.
type ReorderPlaybooksRequest struct {
	IDs []string `json:"ids" validate:"required,max=100,dive,required"`
}

func (r *ReorderPlaybooksRequest) Validate() error {
	return validator.ValidateRequest(r)
}

// PlaybookStats is how a Playbook is doing.
type PlaybookStats struct {
	// InProgress is how many invoices this Playbook is chasing now.
	InProgress int `json:"in_progress"`
	// Recovered30d is what invoices this Playbook chased were paid in the last 30 days, per currency.
	Recovered30d []PlaybookRecoveredAmount `json:"recovered_30d"`
}

type PlaybookRecoveredAmount struct {
	Currency string          `json:"currency"`
	Amount   decimal.Decimal `json:"amount" swaggertype:"string"`
}

// PlaybookResponse is a Playbook with its current version's config.
type PlaybookResponse struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Enabled   bool            `json:"enabled"`
	Position  int             `json:"position"`
	IsDefault bool            `json:"is_default"`
	Version   int             `json:"version"`
	VersionID string          `json:"version_id"`
	Config    playbook.Config `json:"config"`
	Stats     PlaybookStats   `json:"stats"`
	CreatedAt time.Time       `json:"created_at"`
	UpdatedAt time.Time       `json:"updated_at"`
}

// ListPlaybooksResponse is the environment's Playbooks in match order, catch-all last.
type ListPlaybooksResponse = types.ListResponse[*PlaybookResponse] // @name ListPlaybooksResponse

func NewPlaybookResponse(f *workflow.WorkflowDefinition, v *workflow.WorkflowDefinitionVersion, cfg playbook.Config) *PlaybookResponse {
	return &PlaybookResponse{
		ID:        f.ID,
		Name:      f.Name,
		Enabled:   f.Enabled,
		Position:  f.Position,
		IsDefault: f.IsDefault,
		Version:   v.Version,
		VersionID: v.ID,
		Config:    cfg,
		Stats:     PlaybookStats{Recovered30d: []PlaybookRecoveredAmount{}},
		CreatedAt: f.CreatedAt,
		UpdatedAt: f.UpdatedAt,
	}
}

// NewPlaybookDefinition builds a dunning_playbook workflow definition; its lookup key is derived from its ID.
func NewPlaybookDefinition(ctx context.Context, name string, enabled, isDefault bool, position int) *workflow.WorkflowDefinition {
	id := types.GenerateUUIDWithPrefix(types.UUID_PREFIX_WORKFLOW_DEFINITION)
	return &workflow.WorkflowDefinition{
		ID:              id,
		LookupKey:       "playbook_" + id,
		Name:            name,
		WorkflowUseCase: types.WorkflowUseCaseDunningPlaybook,
		Position:        position,
		IsDefault:       isDefault,
		Enabled:         enabled,
		EnvironmentID:   types.GetEnvironmentID(ctx),
		BaseModel:       types.GetDefaultBaseModel(ctx),
	}
}

// NewPlaybookVersion builds an immutable Playbook version holding a validated config.
func NewPlaybookVersion(ctx context.Context, definitionID string, number int, config json.RawMessage) *workflow.WorkflowDefinitionVersion {
	return &workflow.WorkflowDefinitionVersion{
		ID:                   types.GenerateUUIDWithPrefix(types.UUID_PREFIX_WORKFLOW_DEFINITION_VERSION),
		WorkflowDefinitionID: definitionID,
		Version:              number,
		SchemaVersion:        playbook.SchemaVersion,
		TriggerType:          types.WorkflowTriggerTypeInvoiceOverdue,
		Definition:           config,
		EnvironmentID:        types.GetEnvironmentID(ctx),
		BaseModel:            types.GetDefaultBaseModel(ctx),
	}
}

// PreviewPlaybookRequest previews a draft Playbook config without saving it.
type PreviewPlaybookRequest struct {
	Config json.RawMessage `json:"config" swaggertype:"object" validate:"required"`
	// Scenario limits the timelines to one sample scenario; omit it for every scenario.
	Scenario string `json:"scenario,omitempty" validate:"omitempty,oneof=none promise_kept promise_missed keeps_promising dispute"`
	// PlaybookID is the Playbook being edited, so the draft takes its place in the match order. Omit it for a new
	// Playbook, which goes just above the catch-all.
	PlaybookID string `json:"playbook_id,omitempty"`
}

func (r *PreviewPlaybookRequest) Validate() error {
	return validator.ValidateRequest(r)
}

// Scenarios is the sample scenarios the preview simulates.
func (r *PreviewPlaybookRequest) Scenarios() []playbook.Scenario {
	if r.Scenario != "" {
		return []playbook.Scenario{playbook.Scenario(r.Scenario)}
	}
	return playbook.Scenarios
}

// PreviewPlaybookResponse is what the draft would do: the open overdue invoices it would take, the sample invoice its
// emails are written for, and a simulated timeline per scenario.
type PreviewPlaybookResponse struct {
	MatchedInvoices []PreviewMatchedInvoice `json:"matched_invoices"`
	SampleInvoice   PreviewSampleInvoice    `json:"sample_invoice"`
	Timelines       []PreviewTimeline       `json:"timelines"`
}

// PreviewSampleInvoice is the invoice the preview's emails are written for: the first matched invoice, or a built-in
// sample when none matches.
type PreviewSampleInvoice struct {
	// InvoiceID is empty for the built-in sample.
	InvoiceID     string `json:"invoice_id,omitempty"`
	InvoiceNumber string `json:"invoice_number"`
	CustomerName  string `json:"customer_name"`
	CustomerEmail string `json:"customer_email"`
	// AmountDue is what the emails ask for: the invoice's remaining balance.
	AmountDue decimal.Decimal `json:"amount_due" swaggertype:"string"`
	Currency  string          `json:"currency"`
	// DueDate is the day the simulated run treats as the due date: today, so the emails count days overdue as the
	// timeline does.
	DueDate time.Time `json:"due_date"`
}

// PreviewMatchedInvoice is an open overdue invoice the draft would take if it were saved now.
type PreviewMatchedInvoice struct {
	InvoiceID     string          `json:"invoice_id"`
	InvoiceNumber string          `json:"invoice_number"`
	CustomerName  string          `json:"customer_name"`
	AmountDue     decimal.Decimal `json:"amount_due" swaggertype:"string"`
	Currency      string          `json:"currency"`
}

// PreviewTimeline is the draft run simulated for one sample scenario, from an invoice going overdue today.
type PreviewTimeline struct {
	Scenario playbook.Scenario `json:"scenario"`
	Entries  []PreviewEntry    `json:"entries"`
}

// PreviewEntry is one line of a simulated run; an email entry carries the email the step would send.
type PreviewEntry struct {
	playbook.TimelineEntry
	Email *PreviewEmail `json:"email,omitempty"`
}

// PreviewEmail is the email a step would send for the sample invoice, written by the live send path's renderer.
type PreviewEmail struct {
	ToName  string `json:"to_name"`
	ToEmail string `json:"to_email"`
	// CcAccountOwner is whether the account owner is copied. Playbook emails copy no one yet, so it is false.
	CcAccountOwner bool   `json:"cc_account_owner"`
	Subject        string `json:"subject"`
	Body           string `json:"body"`
	// Attachments is the file names attached, the invoice PDF when the email settings attach it.
	Attachments []string `json:"attachments"`
	// Delivery is ask when the email waits in Reminders for a person to approve it, auto when it goes out on its own.
	Delivery types.PlaybookApprovalMode `json:"delivery"`
}

// InvoiceDunningResponse is an invoice's running Dunning run: what it does next and the promises it holds.
type InvoiceDunningResponse struct {
	InvoiceID         string `json:"invoice_id"`
	PlaybookID        string `json:"playbook_id"`
	PlaybookVersionID string `json:"playbook_version_id"`
	// Next is the run's next action: wait, step, hold_end, stop or done, with when it happens.
	Next            playbook.Action        `json:"next"`
	ActiveHoldUntil *time.Time             `json:"active_hold_until,omitempty"`
	PromisesUsed    int                    `json:"promises_used"`
	MaxPromises     int                    `json:"max_promises"`
	Promises        []playbook.Promise     `json:"promises"`
	Pauses          []playbook.PauseReason `json:"pauses"`
	// PendingStep is the step waiting for a person's decision, if any.
	PendingStep *playbook.PendingStep `json:"pending_step,omitempty"`
	OverdueAt   time.Time             `json:"overdue_at"`
	LastSendAt  *time.Time            `json:"last_send_at,omitempty"`
	Done        bool                  `json:"done"`
	Outcome     playbook.Outcome      `json:"outcome,omitempty"`
}

// RecordPromiseRequest records a customer's promise to pay on the invoice's Dunning run.
type RecordPromiseRequest struct {
	PromisedDate time.Time        `json:"promised_date" validate:"required"`
	Amount       *decimal.Decimal `json:"amount,omitempty" swaggertype:"string"`
	// Source is where the promise came from, e.g. phone or email.
	Source string `json:"source,omitempty" validate:"omitempty,max=50"`
	// Approved accepts a promise the Playbook would otherwise ask about (past the furthest date, or after the first).
	Approved bool `json:"approved,omitempty"`
}

func (r *RecordPromiseRequest) Validate() error {
	return validator.ValidateRequest(r)
}

func (r *RecordPromiseRequest) ToPromiseInput() playbook.PromiseInput {
	source := r.Source
	if source == "" {
		source = "operator"
	}
	return playbook.PromiseInput{
		PromisedDate: r.PromisedDate,
		Amount:       r.Amount,
		Source:       source,
		Approved:     r.Approved,
	}
}

// RecordPromiseResponse is what the run did with the promise and the run after it.
type RecordPromiseResponse struct {
	// Decision is accepted (the promise holds reminders), needs_approval (send it again with approved) or review
	// (past the promise limit; it holds nothing).
	Decision playbook.PromiseDecision `json:"decision"`
	Dunning  InvoiceDunningResponse   `json:"dunning"`
}
