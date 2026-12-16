package service

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/flexprice/flexprice/internal/api/dto"
	domainWorkflowDefinition "github.com/flexprice/flexprice/internal/domain/workflowdefinition"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/workflowdef"
)

// WorkflowDefinitionService saves workflows and serves the action catalog.
type WorkflowDefinitionService interface {
	CreateWorkflowDefinition(ctx context.Context, req dto.CreateWorkflowDefinitionRequest) (*dto.WorkflowDefinitionResponse, error)
	GetWorkflowDefinition(ctx context.Context, id string) (*dto.WorkflowDefinitionResponse, error)
	GetWorkflowDefinitionByLookupKey(ctx context.Context, lookupKey string) (*dto.WorkflowDefinitionResponse, error)
	ListWorkflowDefinitions(ctx context.Context, filter *types.WorkflowDefinitionFilter) (*dto.ListWorkflowDefinitionsResponse, error)
	UpdateWorkflowDefinition(ctx context.Context, id string, req dto.UpdateWorkflowDefinitionRequest) (*dto.WorkflowDefinitionResponse, error)
	GetWorkflowDefinitionVersion(ctx context.Context, id string, version int) (*dto.WorkflowDefinitionVersionResponse, error)
	ArchiveWorkflowDefinition(ctx context.Context, id string) error
	ListActions(ctx context.Context) (*dto.ListWorkflowActionsResponse, error)
	GetAction(ctx context.Context, name string, version int) (*dto.WorkflowActionSchemaResponse, error)
}

type workflowDefinitionService struct {
	ServiceParams
	catalog *workflowdef.Catalog
}

func NewWorkflowDefinitionService(params ServiceParams) WorkflowDefinitionService {
	return &workflowDefinitionService{
		ServiceParams: params,
		catalog:       workflowdef.NewCatalog(),
	}
}

// requireWorkflowsEnabled refuses workflows requests unless the region and the environment both have workflows on.
func requireWorkflowsEnabled(ctx context.Context, params ServiceParams) error {
	if !params.Config.Workflows.Enabled {
		return ierr.NewError("workflows are disabled in this region").
			WithHint("Workflows are disabled in this region.").
			Mark(ierr.ErrPermissionDenied)
	}

	cfg, err := GetSetting[types.WorkflowsConfig](NewSettingsService(params).(*settingsService), ctx, types.SettingKeyWorkflowsConfig)
	if err != nil {
		return err
	}

	if !cfg.Enabled {
		return ierr.NewError("workflows are not enabled for this environment").
			WithHint("Workflows are not enabled for this environment. Contact Flexprice support to enable them.").
			Mark(ierr.ErrPermissionDenied)
	}

	return nil
}

func (s *workflowDefinitionService) CreateWorkflowDefinition(ctx context.Context, req dto.CreateWorkflowDefinitionRequest) (*dto.WorkflowDefinitionResponse, error) {
	if err := requireWorkflowsEnabled(ctx, s.ServiceParams); err != nil {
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
		version := dto.ToWorkflowDefinitionVersion(txCtx, f.ID, 1, definition)
		if err := s.WorkflowVersionRepo.Create(txCtx, version); err != nil {
			return err
		}

		f.CurrentVersionID = version.ID
		return s.WorkflowDefinitionRepo.Create(txCtx, f)
	})
	if err != nil {
		return nil, err
	}

	return &dto.WorkflowDefinitionResponse{WorkflowDefinition: f, CurrentVersion: 1, Definition: def}, nil
}

func (s *workflowDefinitionService) GetWorkflowDefinition(ctx context.Context, id string) (*dto.WorkflowDefinitionResponse, error) {
	if err := requireWorkflowsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}

	f, err := s.WorkflowDefinitionRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	return s.withCurrentDefinition(ctx, f)
}

func (s *workflowDefinitionService) GetWorkflowDefinitionByLookupKey(ctx context.Context, lookupKey string) (*dto.WorkflowDefinitionResponse, error) {
	if err := requireWorkflowsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}

	f, err := s.WorkflowDefinitionRepo.GetByLookupKey(ctx, lookupKey)
	if err != nil {
		return nil, err
	}

	return s.withCurrentDefinition(ctx, f)
}

func (s *workflowDefinitionService) ListWorkflowDefinitions(ctx context.Context, filter *types.WorkflowDefinitionFilter) (*dto.ListWorkflowDefinitionsResponse, error) {
	if err := requireWorkflowsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}

	if filter == nil {
		filter = types.NewWorkflowDefinitionFilter()
	}

	if err := filter.Validate(); err != nil {
		return nil, err
	}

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

func (s *workflowDefinitionService) UpdateWorkflowDefinition(ctx context.Context, id string, req dto.UpdateWorkflowDefinitionRequest) (*dto.WorkflowDefinitionResponse, error) {
	if err := requireWorkflowsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}

	if err := req.Validate(); err != nil {
		return nil, err
	}

	f, err := s.WorkflowDefinitionRepo.Get(ctx, id)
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

	var version *domainWorkflowDefinition.Version
	var updated *domainWorkflowDefinition.WorkflowDefinition
	save := func() error {
		return s.DB.WithTx(ctx, func(txCtx context.Context) error {
			latest, err := s.WorkflowVersionRepo.GetLatestNumber(txCtx, f.ID)
			if err != nil {
				return err
			}

			version = dto.ToWorkflowDefinitionVersion(txCtx, f.ID, latest+1, definition)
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

	return &dto.WorkflowDefinitionResponse{WorkflowDefinition: updated, CurrentVersion: version.Version, Definition: def}, nil
}

func (s *workflowDefinitionService) GetWorkflowDefinitionVersion(ctx context.Context, id string, version int) (*dto.WorkflowDefinitionVersionResponse, error) {
	if err := requireWorkflowsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}

	if _, err := s.WorkflowDefinitionRepo.Get(ctx, id); err != nil {
		return nil, err
	}

	v, err := s.WorkflowVersionRepo.GetByNumber(ctx, id, version)
	if err != nil {
		return nil, err
	}

	def, err := workflowdef.ParseDefinition(v.Definition)
	if err != nil {
		return nil, err
	}

	return &dto.WorkflowDefinitionVersionResponse{Version: v, Definition: def}, nil
}

func (s *workflowDefinitionService) ArchiveWorkflowDefinition(ctx context.Context, id string) error {
	if err := requireWorkflowsEnabled(ctx, s.ServiceParams); err != nil {
		return err
	}

	return s.WorkflowDefinitionRepo.Archive(ctx, id)
}

func (s *workflowDefinitionService) ListActions(ctx context.Context) (*dto.ListWorkflowActionsResponse, error) {
	if err := requireWorkflowsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}

	actions := s.catalog.List()
	items := make([]dto.WorkflowActionResponse, 0, len(actions))
	for _, a := range actions {
		items = append(items, dto.ToWorkflowActionResponse(a))
	}

	return &dto.ListWorkflowActionsResponse{Items: items}, nil
}

func (s *workflowDefinitionService) GetAction(ctx context.Context, name string, version int) (*dto.WorkflowActionSchemaResponse, error) {
	if err := requireWorkflowsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}

	ref := name
	if version > 0 {
		ref = fmt.Sprintf("%s@%d", name, version)
	}

	a, err := s.catalog.Lookup(ref)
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

	return &dto.WorkflowActionSchemaResponse{
		WorkflowActionResponse: dto.ToWorkflowActionResponse(a),
		InputSchema:            input,
		OutputSchema:           output,
	}, nil
}

// prepareDefinition validates a definition, the plans it names and the caller's right to save it, and returns it encoded for storage.
func (s *workflowDefinitionService) prepareDefinition(ctx context.Context, raw json.RawMessage) (*workflowdef.Definition, json.RawMessage, error) {
	if err := workflowdef.CheckDefinitionSize(raw); err != nil {
		return nil, nil, err
	}

	def, err := workflowdef.ParseDefinition(raw)
	if err != nil {
		return nil, nil, err
	}

	// Plans are looked up only in a definition that passed validation, so a rejected one costs no reads.
	if err := workflowdef.Validate(def, s.catalog); err != nil {
		return nil, nil, err
	}

	planErrors, err := s.checkPlans(ctx, def)
	if err != nil {
		return nil, nil, err
	}
	if err := planErrors.Err(); err != nil {
		return nil, nil, err
	}

	if err := s.RBAC.RequireWorkflowDefinitionEntities(types.GetRoles(ctx), s.catalog.Entities(def), "save", "this workflow"); err != nil {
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
func (s *workflowDefinitionService) checkPlans(ctx context.Context, def *workflowdef.Definition) (workflowdef.FieldErrors, error) {
	refs := workflowdef.FixedEntityRefs(def, s.catalog)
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

	var fieldErrors workflowdef.FieldErrors
	for _, ref := range refs {
		if ref.Entity == string(types.EntityPlan) && !published[ref.ID] {
			fieldErrors = append(fieldErrors, workflowdef.NewFieldError(ref.Path, fmt.Sprintf("refers to plan %s, which doesn't exist.", ref.ID)))
		}
	}

	return fieldErrors, nil
}

func (s *workflowDefinitionService) withCurrentDefinition(ctx context.Context, f *domainWorkflowDefinition.WorkflowDefinition) (*dto.WorkflowDefinitionResponse, error) {
	version, err := s.WorkflowVersionRepo.Get(ctx, f.CurrentVersionID)
	if err != nil {
		return nil, err
	}

	def, err := workflowdef.ParseDefinition(version.Definition)
	if err != nil {
		return nil, err
	}

	return &dto.WorkflowDefinitionResponse{WorkflowDefinition: f, CurrentVersion: version.Version, Definition: def}, nil
}
