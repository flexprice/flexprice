package dto

import (
	"context"
	"encoding/json"
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/playbook"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
	"github.com/flexprice/flexprice/internal/domain/workflow"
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
