package service

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/flexprice/flexprice/internal/api/dto"
	domainFlow "github.com/flexprice/flexprice/internal/domain/flow"
	ierr "github.com/flexprice/flexprice/internal/errors"
	flowdef "github.com/flexprice/flexprice/internal/flow"
	"github.com/flexprice/flexprice/internal/types"
)

// FlowService saves flows and serves the action catalog.
type FlowService interface {
	CreateFlow(ctx context.Context, req dto.CreateFlowRequest) (*dto.FlowResponse, error)
	GetFlow(ctx context.Context, id string) (*dto.FlowResponse, error)
	GetFlowByLookupKey(ctx context.Context, lookupKey string) (*dto.FlowResponse, error)
	ListFlows(ctx context.Context, filter *types.FlowFilter) (*dto.ListFlowsResponse, error)
	UpdateFlow(ctx context.Context, id string, req dto.UpdateFlowRequest) (*dto.FlowResponse, error)
	GetFlowVersion(ctx context.Context, id string, version int) (*dto.FlowVersionResponse, error)
	ArchiveFlow(ctx context.Context, id string) error
	ListActions(ctx context.Context) (*dto.ListFlowActionsResponse, error)
	GetAction(ctx context.Context, name string, version int) (*dto.FlowActionSchemaResponse, error)
}

type flowService struct {
	ServiceParams
	catalog *flowdef.Catalog
}

func NewFlowService(params ServiceParams) FlowService {
	return &flowService{
		ServiceParams: params,
		catalog:       flowdef.NewCatalog(),
	}
}

// requireFlowsEnabled refuses flows requests unless the region and the environment both have flows on.
func requireFlowsEnabled(ctx context.Context, params ServiceParams) error {
	if !params.Config.Flows.Enabled {
		return ierr.NewError("flows are disabled in this region").
			WithHint("Flows are disabled in this region.").
			Mark(ierr.ErrPermissionDenied)
	}

	cfg, err := GetSetting[types.FlowsConfig](NewSettingsService(params).(*settingsService), ctx, types.SettingKeyFlowsConfig)
	if err != nil {
		return err
	}

	if !cfg.Enabled {
		return ierr.NewError("flows are not enabled for this environment").
			WithHint("Flows are not enabled for this environment. Contact Flexprice support to enable them.").
			Mark(ierr.ErrPermissionDenied)
	}

	return nil
}

func (s *flowService) CreateFlow(ctx context.Context, req dto.CreateFlowRequest) (*dto.FlowResponse, error) {
	if err := requireFlowsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}

	if err := req.Validate(); err != nil {
		return nil, err
	}

	def, err := s.checkDefinition(ctx, req.Definition)
	if err != nil {
		return nil, err
	}

	f := req.ToFlow(ctx)
	err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
		version := dto.ToFlowVersion(txCtx, f.ID, 1, req.Definition)
		if err := s.FlowVersionRepo.Create(txCtx, version); err != nil {
			return err
		}

		f.CurrentVersionID = version.ID
		return s.FlowRepo.Create(txCtx, f)
	})
	if err != nil {
		return nil, err
	}

	return &dto.FlowResponse{Flow: f, CurrentVersion: 1, Definition: def}, nil
}

func (s *flowService) GetFlow(ctx context.Context, id string) (*dto.FlowResponse, error) {
	if err := requireFlowsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}

	f, err := s.FlowRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	return s.withCurrentDefinition(ctx, f)
}

func (s *flowService) GetFlowByLookupKey(ctx context.Context, lookupKey string) (*dto.FlowResponse, error) {
	if err := requireFlowsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}

	f, err := s.FlowRepo.GetByLookupKey(ctx, lookupKey)
	if err != nil {
		return nil, err
	}

	return s.withCurrentDefinition(ctx, f)
}

func (s *flowService) ListFlows(ctx context.Context, filter *types.FlowFilter) (*dto.ListFlowsResponse, error) {
	if err := requireFlowsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}

	if filter == nil {
		filter = types.NewFlowFilter()
	}

	if err := filter.Validate(); err != nil {
		return nil, err
	}

	flows, err := s.FlowRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	total, err := s.FlowRepo.Count(ctx, filter)
	if err != nil {
		return nil, err
	}

	versionIDs := make([]string, 0, len(flows))
	for _, f := range flows {
		versionIDs = append(versionIDs, f.CurrentVersionID)
	}

	versions, err := s.FlowVersionRepo.ListByIDs(ctx, versionIDs)
	if err != nil {
		return nil, err
	}

	numbers := make(map[string]int, len(versions))
	for _, v := range versions {
		numbers[v.ID] = v.Version
	}

	items := make([]*dto.FlowResponse, 0, len(flows))
	for _, f := range flows {
		items = append(items, &dto.FlowResponse{Flow: f, CurrentVersion: numbers[f.CurrentVersionID]})
	}

	return &dto.ListFlowsResponse{
		Items:      items,
		Pagination: types.NewPaginationResponse(total, filter.GetLimit(), filter.GetOffset()),
	}, nil
}

func (s *flowService) UpdateFlow(ctx context.Context, id string, req dto.UpdateFlowRequest) (*dto.FlowResponse, error) {
	if err := requireFlowsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}

	if err := req.Validate(); err != nil {
		return nil, err
	}

	f, err := s.FlowRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	if f.Status != types.StatusPublished {
		return nil, ierr.NewErrorf("flow %s is archived", f.ID).
			WithHintf("Flow %s is archived and can't be changed.", f.LookupKey).
			Mark(ierr.ErrInvalidOperation)
	}

	def, err := s.checkDefinition(ctx, req.Definition)
	if err != nil {
		return nil, err
	}

	var version *domainFlow.Version
	save := func() error {
		return s.DB.WithTx(ctx, func(txCtx context.Context) error {
			latest, err := s.FlowVersionRepo.GetLatestNumber(txCtx, f.ID)
			if err != nil {
				return err
			}

			version = dto.ToFlowVersion(txCtx, f.ID, latest+1, req.Definition)
			if err := s.FlowVersionRepo.Create(txCtx, version); err != nil {
				return err
			}

			return s.FlowRepo.SetCurrentVersion(txCtx, f.ID, req.Name, version.ID)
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

	updated, err := s.FlowRepo.Get(ctx, f.ID)
	if err != nil {
		return nil, err
	}

	return &dto.FlowResponse{Flow: updated, CurrentVersion: version.Version, Definition: def}, nil
}

func (s *flowService) GetFlowVersion(ctx context.Context, id string, version int) (*dto.FlowVersionResponse, error) {
	if err := requireFlowsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}

	if _, err := s.FlowRepo.Get(ctx, id); err != nil {
		return nil, err
	}

	v, err := s.FlowVersionRepo.GetByNumber(ctx, id, version)
	if err != nil {
		return nil, err
	}

	def, err := flowdef.ParseDefinition(v.Definition)
	if err != nil {
		return nil, err
	}

	return &dto.FlowVersionResponse{Version: v, Definition: def}, nil
}

func (s *flowService) ArchiveFlow(ctx context.Context, id string) error {
	if err := requireFlowsEnabled(ctx, s.ServiceParams); err != nil {
		return err
	}

	return s.FlowRepo.Archive(ctx, id)
}

func (s *flowService) ListActions(ctx context.Context) (*dto.ListFlowActionsResponse, error) {
	if err := requireFlowsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}

	actions := s.catalog.List()
	items := make([]dto.FlowActionResponse, 0, len(actions))
	for _, a := range actions {
		items = append(items, dto.ToFlowActionResponse(a))
	}

	return &dto.ListFlowActionsResponse{Items: items}, nil
}

func (s *flowService) GetAction(ctx context.Context, name string, version int) (*dto.FlowActionSchemaResponse, error) {
	if err := requireFlowsEnabled(ctx, s.ServiceParams); err != nil {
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

	return &dto.FlowActionSchemaResponse{
		FlowActionResponse: dto.ToFlowActionResponse(a),
		InputSchema:        input,
		OutputSchema:       output,
	}, nil
}

// checkDefinition validates a definition, the caller's right to save it and the plans it names.
func (s *flowService) checkDefinition(ctx context.Context, raw json.RawMessage) (*flowdef.Definition, error) {
	def, err := flowdef.ParseDefinition(raw)
	if err != nil {
		return nil, err
	}

	if err := flowdef.Validate(def, s.catalog); err != nil {
		return nil, err
	}

	if err := s.RBAC.RequireFlowEntities(types.GetRoles(ctx), s.catalog.Entities(def), "save", "this flow"); err != nil {
		return nil, err
	}

	var problems flowdef.Problems
	for _, ref := range flowdef.FixedEntityRefs(def, s.catalog) {
		if ref.Entity != string(types.EntityPlan) {
			continue
		}

		plan, err := s.PlanRepo.Get(ctx, ref.ID)
		if err != nil && !ierr.IsNotFound(err) {
			return nil, err
		}
		if plan == nil || plan.Status != types.StatusPublished {
			problems = append(problems, flowdef.Problem{
				Path:    ref.Path,
				Message: fmt.Sprintf("%s refers to plan %s, which doesn't exist.", ref.Path, ref.ID),
			})
		}
	}

	if err := problems.Err(); err != nil {
		return nil, err
	}

	return def, nil
}

// withCurrentDefinition adds the current version's number and definition to a flow.
func (s *flowService) withCurrentDefinition(ctx context.Context, f *domainFlow.Flow) (*dto.FlowResponse, error) {
	versions, err := s.FlowVersionRepo.ListByIDs(ctx, []string{f.CurrentVersionID})
	if err != nil {
		return nil, err
	}
	if len(versions) == 0 {
		return nil, ierr.NewErrorf("current version %s of flow %s not found", f.CurrentVersionID, f.ID).
			WithHintf("Flow %s has no saved version.", f.LookupKey).
			Mark(ierr.ErrSystem)
	}

	def, err := flowdef.ParseDefinition(versions[0].Definition)
	if err != nil {
		return nil, err
	}

	return &dto.FlowResponse{Flow: f, CurrentVersion: versions[0].Version, Definition: def}, nil
}
