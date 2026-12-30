package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/workflow"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/ee/service/workflows/actions"
	"github.com/flexprice/flexprice/internal/ee/service/workflows/engine"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

// DefinitionService saves workflows and serves the action catalog.
type DefinitionService interface {
	CreateWorkflowDefinition(ctx context.Context, req dto.CreateWorkflowDefinitionRequest) (*dto.WorkflowDefinitionResponse, error)
	GetWorkflowDefinition(ctx context.Context, id string) (*dto.WorkflowDefinitionResponse, error)
	GetWorkflowDefinitionByLookupKey(ctx context.Context, lookupKey string) (*dto.WorkflowDefinitionResponse, error)
	ListWorkflowDefinitions(ctx context.Context, filter *types.WorkflowDefinitionFilter) (*dto.ListWorkflowDefinitionsResponse, error)
	UpdateWorkflowDefinition(ctx context.Context, id string, req dto.UpdateWorkflowDefinitionRequest) (*dto.WorkflowDefinitionResponse, error)
	GetWorkflowDefinitionVersion(ctx context.Context, id string, version int) (*dto.WorkflowDefinitionVersionResponse, error)
	ArchiveWorkflowDefinition(ctx context.Context, id string) error
	ListActions(ctx context.Context, filter *types.WorkflowActionFilter) (*dto.ListWorkflowActionsResponse, error)
	GetAction(ctx context.Context, name string) (*dto.WorkflowActionSchemaResponse, error)
}

type definitionService struct {
	service.ServiceParams
	catalog *actions.Catalog
}

func NewDefinitionService(params service.ServiceParams) DefinitionService {
	return &definitionService{
		ServiceParams: params,
		catalog:       actions.NewCatalog(),
	}
}

// requireWorkflowsEnabled refuses workflows requests unless the region has workflows on.
func requireWorkflowsEnabled(params service.ServiceParams) error {
	if !params.Config.Workflows.Enabled {
		return ierr.NewError("workflows are disabled in this region").
			WithHint("Workflows are disabled in this region.").
			Mark(ierr.ErrPermissionDenied)
	}

	return nil
}

func (s *definitionService) CreateWorkflowDefinition(ctx context.Context, req dto.CreateWorkflowDefinitionRequest) (*dto.WorkflowDefinitionResponse, error) {
	if err := requireWorkflowsEnabled(s.ServiceParams); err != nil {
		return nil, err
	}

	if err := req.Validate(); err != nil {
		return nil, err
	}

	def, definition, err := s.prepareDefinition(ctx, req.Definition)
	if err != nil {
		return nil, err
	}

	f := req.ToWorkflowDefinition(ctx)
	err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
		version := dto.ToWorkflowDefinitionVersion(txCtx, f.ID, 1, def, definition)
		if err := s.WorkflowVersionRepo.Create(txCtx, version); err != nil {
			return err
		}

		f.CurrentVersionID = version.ID
		return s.WorkflowDefinitionRepo.Create(txCtx, f)
	})
	if err != nil {
		return nil, err
	}

	object, err := decodeObject(definition)
	if err != nil {
		return nil, err
	}

	return &dto.WorkflowDefinitionResponse{WorkflowDefinition: f, CurrentVersion: 1, Definition: object}, nil
}

func (s *definitionService) GetWorkflowDefinition(ctx context.Context, id string) (*dto.WorkflowDefinitionResponse, error) {
	if err := requireWorkflowsEnabled(s.ServiceParams); err != nil {
		return nil, err
	}

	f, err := getAutomationDefinition(ctx, s.ServiceParams, id)
	if err != nil {
		return nil, err
	}

	return s.withCurrentDefinition(ctx, f)
}

func (s *definitionService) GetWorkflowDefinitionByLookupKey(ctx context.Context, lookupKey string) (*dto.WorkflowDefinitionResponse, error) {
	if err := requireWorkflowsEnabled(s.ServiceParams); err != nil {
		return nil, err
	}

	f, err := s.WorkflowDefinitionRepo.GetByLookupKey(ctx, lookupKey)
	if err != nil {
		return nil, err
	}
	if err := requireAutomation(f, lookupKey); err != nil {
		return nil, err
	}

	return s.withCurrentDefinition(ctx, f)
}

func (s *definitionService) ListWorkflowDefinitions(ctx context.Context, filter *types.WorkflowDefinitionFilter) (*dto.ListWorkflowDefinitionsResponse, error) {
	if err := requireWorkflowsEnabled(s.ServiceParams); err != nil {
		return nil, err
	}

	if filter == nil {
		filter = types.NewWorkflowDefinitionFilter()
	}

	if err := filter.Validate(); err != nil {
		return nil, err
	}
	filter.WorkflowUseCase = types.WorkflowUseCaseAutomation

	definitions, err := s.WorkflowDefinitionRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	total, err := s.WorkflowDefinitionRepo.Count(ctx, filter)
	if err != nil {
		return nil, err
	}

	versionIDs := make([]string, 0, len(definitions))
	for _, f := range definitions {
		versionIDs = append(versionIDs, f.CurrentVersionID)
	}

	numbers, err := s.WorkflowVersionRepo.ListNumbersByIDs(ctx, versionIDs)
	if err != nil {
		return nil, err
	}

	items := make([]*dto.WorkflowDefinitionResponse, 0, len(definitions))
	for _, f := range definitions {
		items = append(items, &dto.WorkflowDefinitionResponse{WorkflowDefinition: f, CurrentVersion: numbers[f.CurrentVersionID]})
	}

	return &dto.ListWorkflowDefinitionsResponse{
		Items:      items,
		Pagination: types.NewPaginationResponse(total, filter.GetLimit(), filter.GetOffset()),
	}, nil
}

func (s *definitionService) UpdateWorkflowDefinition(ctx context.Context, id string, req dto.UpdateWorkflowDefinitionRequest) (*dto.WorkflowDefinitionResponse, error) {
	if err := requireWorkflowsEnabled(s.ServiceParams); err != nil {
		return nil, err
	}

	if err := req.Validate(); err != nil {
		return nil, err
	}

	f, err := getAutomationDefinition(ctx, s.ServiceParams, id)
	if err != nil {
		return nil, err
	}

	if f.Status != types.StatusPublished {
		return nil, ierr.NewErrorf("workflow %s is archived", f.ID).
			WithHintf("Workflow definition %s is archived and can't be changed.", f.LookupKey).
			Mark(ierr.ErrInvalidOperation)
	}

	def, definition, err := s.prepareDefinition(ctx, req.Definition)
	if err != nil {
		return nil, err
	}

	var version *workflow.WorkflowDefinitionVersion
	var updated *workflow.WorkflowDefinition
	save := func() error {
		return s.DB.WithTx(ctx, func(txCtx context.Context) error {
			latest, err := s.WorkflowVersionRepo.GetLatestNumber(txCtx, f.ID)
			if err != nil {
				return err
			}

			version = dto.ToWorkflowDefinitionVersion(txCtx, f.ID, latest+1, def, definition)
			if err := s.WorkflowVersionRepo.Create(txCtx, version); err != nil {
				return err
			}

			updated, err = s.WorkflowDefinitionRepo.SetCurrentVersion(txCtx, f.ID, req.Name, version.ID)
			return err
		})
	}

	// A save that loses the version-number race to another save retries once.
	err = save()
	if ierr.IsAlreadyExists(err) {
		err = save()
	}
	if err != nil {
		return nil, err
	}

	object, err := decodeObject(definition)
	if err != nil {
		return nil, err
	}

	return &dto.WorkflowDefinitionResponse{WorkflowDefinition: updated, CurrentVersion: version.Version, Definition: object}, nil
}

func (s *definitionService) GetWorkflowDefinitionVersion(ctx context.Context, id string, version int) (*dto.WorkflowDefinitionVersionResponse, error) {
	if err := requireWorkflowsEnabled(s.ServiceParams); err != nil {
		return nil, err
	}

	if _, err := getAutomationDefinition(ctx, s.ServiceParams, id); err != nil {
		return nil, err
	}

	v, err := s.WorkflowVersionRepo.GetByNumber(ctx, id, version)
	if err != nil {
		return nil, err
	}

	object, err := decodeObject(v.Definition)
	if err != nil {
		return nil, err
	}

	return &dto.WorkflowDefinitionVersionResponse{WorkflowDefinitionVersion: v, Definition: object}, nil
}

func (s *definitionService) ArchiveWorkflowDefinition(ctx context.Context, id string) error {
	if err := requireWorkflowsEnabled(s.ServiceParams); err != nil {
		return err
	}

	if _, err := getAutomationDefinition(ctx, s.ServiceParams, id); err != nil {
		return err
	}

	return s.WorkflowDefinitionRepo.Archive(ctx, id)
}

// getAutomationDefinition reads a general workflow; Playbooks share the table but are served only by /v1/playbooks.
func getAutomationDefinition(ctx context.Context, params service.ServiceParams, id string) (*workflow.WorkflowDefinition, error) {
	f, err := params.WorkflowDefinitionRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := requireAutomation(f, id); err != nil {
		return nil, err
	}
	return f, nil
}

func requireAutomation(f *workflow.WorkflowDefinition, ref string) error {
	if f.WorkflowUseCase == types.WorkflowUseCaseAutomation {
		return nil
	}
	return ierr.NewErrorf("workflow definition %s is not a general workflow", f.ID).
		WithHintf("Workflow definition %s was not found.", ref).
		Mark(ierr.ErrNotFound)
}

func (s *definitionService) ListActions(ctx context.Context, filter *types.WorkflowActionFilter) (*dto.ListWorkflowActionsResponse, error) {
	if err := requireWorkflowsEnabled(s.ServiceParams); err != nil {
		return nil, err
	}

	if filter == nil {
		filter = types.NewWorkflowActionFilter()
	}

	if err := filter.Validate(); err != nil {
		return nil, err
	}

	matched := make([]dto.WorkflowActionResponse, 0)
	for _, a := range s.catalog.List() {
		if len(filter.Names) > 0 && !slices.Contains(filter.Names, a.Name) {
			continue
		}
		if len(filter.Categories) > 0 && !slices.Contains(filter.Categories, a.Category) {
			continue
		}
		matched = append(matched, dto.ToWorkflowActionResponse(a))
	}

	total := len(matched)
	start := min(filter.GetOffset(), total)
	end := total
	if limit := filter.GetLimit(); limit > 0 {
		end = min(start+limit, total)
	}

	return &dto.ListWorkflowActionsResponse{
		Items:      matched[start:end],
		Pagination: types.NewPaginationResponse(total, filter.GetLimit(), filter.GetOffset()),
	}, nil
}

func (s *definitionService) GetAction(ctx context.Context, name string) (*dto.WorkflowActionSchemaResponse, error) {
	if err := requireWorkflowsEnabled(s.ServiceParams); err != nil {
		return nil, err
	}

	a, err := s.catalog.Lookup(name)
	if err != nil {
		return nil, err
	}

	input, err := json.Marshal(a.InputSchema())
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to build the action schema").
			Mark(ierr.ErrSystem)
	}

	output, err := json.Marshal(a.OutputSchema())
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to build the action schema").
			Mark(ierr.ErrSystem)
	}

	inputSchema, err := decodeObject(input)
	if err != nil {
		return nil, err
	}

	outputSchema, err := decodeObject(output)
	if err != nil {
		return nil, err
	}

	return &dto.WorkflowActionSchemaResponse{
		WorkflowActionResponse: dto.ToWorkflowActionResponse(a),
		InputSchema:            inputSchema,
		OutputSchema:           outputSchema,
	}, nil
}

// prepareDefinition validates a definition, the plans it names and the caller's right to save it, and returns it encoded for storage.
func (s *definitionService) prepareDefinition(ctx context.Context, requested map[string]interface{}) (*engine.Definition, json.RawMessage, error) {
	raw, err := json.Marshal(requested)
	if err != nil {
		return nil, nil, ierr.WithError(err).
			WithHint("Failed to read the workflow definition").
			Mark(ierr.ErrSystem)
	}

	if len(raw) > engine.MaxDefinitionBytes {
		return nil, nil, ierr.FieldErrors{ierr.NewFieldError("definition", fmt.Sprintf("must be at most %d KB.", engine.MaxDefinitionBytes>>10))}.Err()
	}

	def, err := engine.ParseDefinition(raw)
	if err != nil {
		return nil, nil, err
	}

	// Plans are looked up only in a definition that passed validation, so a rejected one costs no reads.
	if err := def.Validate(s.catalog); err != nil {
		return nil, nil, err
	}

	planErrors, err := s.checkPlans(ctx, def)
	if err != nil {
		return nil, nil, err
	}
	if err := planErrors.Err(); err != nil {
		return nil, nil, err
	}

	if err := s.RBAC.RequireWorkflowDefinitionEntities(types.GetRoles(ctx), def.Entities(s.catalog), "save", "this workflow"); err != nil {
		return nil, nil, err
	}

	// The validated definition is stored, not the request bytes, so what runs is what was checked.
	definition, err := json.Marshal(def)
	if err != nil {
		return nil, nil, ierr.WithError(err).
			WithHint("Failed to save the workflow definition").
			Mark(ierr.ErrSystem)
	}

	return def, definition, nil
}

// checkPlans reports every fixed plan id in the definition that isn't a published plan.
func (s *definitionService) checkPlans(ctx context.Context, def *engine.Definition) (ierr.FieldErrors, error) {
	refs := engine.FixedEntityRefs(def, s.catalog)
	var planIDs []string
	for _, ref := range refs {
		if ref.Entity == string(types.EntityPlan) {
			planIDs = append(planIDs, ref.ID)
		}
	}
	if len(planIDs) == 0 {
		return nil, nil
	}

	plans, err := s.PlanRepo.ListByIDs(ctx, planIDs)
	if err != nil {
		return nil, err
	}
	published := make(map[string]bool, len(plans))
	for _, plan := range plans {
		published[plan.ID] = plan.Status == types.StatusPublished
	}

	var fieldErrors ierr.FieldErrors
	for _, ref := range refs {
		if ref.Entity == string(types.EntityPlan) && !published[ref.ID] {
			fieldErrors = append(fieldErrors, ierr.NewFieldError(ref.Path, fmt.Sprintf("refers to plan %s, which doesn't exist.", ref.ID)))
		}
	}

	return fieldErrors, nil
}

func (s *definitionService) withCurrentDefinition(ctx context.Context, f *workflow.WorkflowDefinition) (*dto.WorkflowDefinitionResponse, error) {
	version, err := s.WorkflowVersionRepo.Get(ctx, f.CurrentVersionID)
	if err != nil {
		return nil, err
	}

	object, err := decodeObject(version.Definition)
	if err != nil {
		return nil, err
	}

	return &dto.WorkflowDefinitionResponse{WorkflowDefinition: f, CurrentVersion: version.Version, Definition: object}, nil
}

// decodeObject decodes stored JSON for a response field the API documents as an open object; numbers keep their exact text.
func decodeObject(raw json.RawMessage) (map[string]interface{}, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	var object map[string]interface{}
	if err := dec.Decode(&object); err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to read stored workflow data").
			Mark(ierr.ErrSystem)
	}

	return object, nil
}
