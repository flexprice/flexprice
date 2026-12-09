package dto

import (
	"context"
	"time"

	domainFlow "github.com/flexprice/flexprice/internal/domain/flow"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
	"github.com/samber/lo"
)

// CreateFlowRunRequest triggers a run of a flow's current version.
type CreateFlowRunRequest struct {
	FlowID         string         `json:"flow_id"`
	FlowLookupKey  string         `json:"flow_lookup_key"`
	IdempotencyKey string         `json:"idempotency_key" validate:"required,max=255"`
	Input          map[string]any `json:"input"`
}

func (r *CreateFlowRunRequest) Validate() error {
	if err := validator.ValidateRequest(r); err != nil {
		return err
	}

	if r.FlowID != "" && r.FlowLookupKey != "" {
		return ierr.NewError("both flow_id and flow_lookup_key set").
			WithHint("Send flow_id or flow_lookup_key, not both.").
			Mark(ierr.ErrValidation)
	}

	if r.FlowID == "" && r.FlowLookupKey == "" {
		return ierr.NewError("flow_id or flow_lookup_key missing").
			WithHint("flow_id or flow_lookup_key is required.").
			Mark(ierr.ErrValidation)
	}

	return nil
}

// ToRun builds the queued run row for a flow version.
func (r *CreateFlowRunRequest) ToRun(ctx context.Context, flowID, versionID, requestHash string, concurrencyValue *string) *domainFlow.Run {
	return &domainFlow.Run{
		ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_FLOW_RUN),
		FlowID:           flowID,
		FlowVersionID:    versionID,
		IdempotencyKey:   r.IdempotencyKey,
		RequestHash:      requestHash,
		Input:            r.Input,
		ConcurrencyValue: concurrencyValue,
		RunStatus:        types.FlowRunStatusQueued,
		EnvironmentID:    types.GetEnvironmentID(ctx),
		BaseModel:        types.GetDefaultBaseModel(ctx),
	}
}

// FlowRunResponse is a run with its step results and, when it failed, its error.
type FlowRunResponse struct {
	ID               string              `json:"id"`
	FlowID           string              `json:"flow_id"`
	FlowLookupKey    string              `json:"flow_lookup_key"`
	FlowVersionID    string              `json:"flow_version_id"`
	IdempotencyKey   string              `json:"idempotency_key"`
	Input            map[string]any      `json:"input"`
	ConcurrencyValue string              `json:"concurrency_value,omitempty"`
	Status           types.FlowRunStatus `json:"status"`
	Output           types.FlowRunOutput `json:"output"`
	Error            *types.FlowRunError `json:"error"`
	StartedAt        *time.Time          `json:"started_at"`
	CompletedAt      *time.Time          `json:"completed_at"`
	CreatedAt        time.Time           `json:"created_at"`
}

func ToFlowRunResponse(run *domainFlow.Run, flowLookupKey string) *FlowRunResponse {
	return &FlowRunResponse{
		ID:               run.ID,
		FlowID:           run.FlowID,
		FlowLookupKey:    flowLookupKey,
		FlowVersionID:    run.FlowVersionID,
		IdempotencyKey:   run.IdempotencyKey,
		Input:            run.Input,
		ConcurrencyValue: lo.FromPtr(run.ConcurrencyValue),
		Status:           run.RunStatus,
		Output:           run.Output,
		Error:            run.Failure(),
		StartedAt:        run.StartedAt,
		CompletedAt:      run.CompletedAt,
		CreatedAt:        run.CreatedAt,
	}
}

// ListFlowRunsResponse is a page of runs, newest first.
type ListFlowRunsResponse = types.ListResponse[*FlowRunResponse] // @name ListFlowRunsResponse
