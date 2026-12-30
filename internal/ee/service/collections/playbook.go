package collections

import (
	"context"
	"encoding/json"
	"sort"

	"github.com/samber/lo"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/workflow"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/playbook"
	"github.com/flexprice/flexprice/internal/types"
)

// maxPlaybooks bounds how many Playbooks an environment may have, the catch-all included.
const maxPlaybooks = 50

// PlaybookService manages Dunning Playbooks, stored as dunning_playbook workflow definitions.
type PlaybookService interface {
	ListPlaybooks(ctx context.Context, filter *types.QueryFilter) (*dto.ListPlaybooksResponse, error)
	GetPlaybook(ctx context.Context, id string) (*dto.PlaybookResponse, error)
	CreatePlaybook(ctx context.Context, req dto.CreatePlaybookRequest) (*dto.PlaybookResponse, error)
	UpdatePlaybook(ctx context.Context, id string, req dto.UpdatePlaybookRequest) (*dto.PlaybookResponse, error)
	DeletePlaybook(ctx context.Context, id string) error
	ReorderPlaybooks(ctx context.Context, req dto.ReorderPlaybooksRequest) (*dto.ListPlaybooksResponse, error)
	// PreviewPlaybook matches and simulates a draft config; it writes nothing.
	PreviewPlaybook(ctx context.Context, req dto.PreviewPlaybookRequest) (*dto.PreviewPlaybookResponse, error)
	// ActivePlaybooks is the enabled Playbooks in match order with their current versions, seeding the catch-all.
	ActivePlaybooks(ctx context.Context) ([]playbook.Candidate, error)
}

type playbookService struct {
	service.ServiceParams
}

func NewPlaybookService(params service.ServiceParams) PlaybookService {
	return &playbookService{ServiceParams: params}
}

// storedPlaybook is a Playbook definition with its current version and parsed config.
type storedPlaybook struct {
	def     *workflow.WorkflowDefinition
	version *workflow.WorkflowDefinitionVersion
	config  playbook.Config
}

func (p storedPlaybook) response() *dto.PlaybookResponse {
	return dto.NewPlaybookResponse(p.def, p.version, p.config)
}

// responses is the Playbooks' API views with their stats.
func (s *playbookService) responses(ctx context.Context, ps []storedPlaybook) ([]*dto.PlaybookResponse, error) {
	items := lo.Map(ps, func(p storedPlaybook, _ int) *dto.PlaybookResponse { return p.response() })
	if err := s.withStats(ctx, items); err != nil {
		return nil, err
	}
	return items, nil
}

func (s *playbookService) response(ctx context.Context, p storedPlaybook) (*dto.PlaybookResponse, error) {
	items, err := s.responses(ctx, []storedPlaybook{p})
	if err != nil {
		return nil, err
	}
	return items[0], nil
}

func (s *playbookService) ListPlaybooks(ctx context.Context, filter *types.QueryFilter) (*dto.ListPlaybooksResponse, error) {
	if err := requireCollectionsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}
	if filter == nil {
		filter = types.NewDefaultQueryFilter()
	}
	if err := filter.Validate(); err != nil {
		return nil, err
	}

	all, err := s.loadPlaybooks(ctx)
	if err != nil {
		return nil, err
	}

	items, err := s.responses(ctx, lo.Slice(all, filter.GetOffset(), filter.GetOffset()+filter.GetLimit()))
	if err != nil {
		return nil, err
	}
	return &dto.ListPlaybooksResponse{
		Items:      items,
		Pagination: types.NewPaginationResponse(len(all), filter.GetLimit(), filter.GetOffset()),
	}, nil
}

func (s *playbookService) GetPlaybook(ctx context.Context, id string) (*dto.PlaybookResponse, error) {
	if err := requireCollectionsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}
	p, err := s.getPlaybook(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.response(ctx, p)
}

func (s *playbookService) CreatePlaybook(ctx context.Context, req dto.CreatePlaybookRequest) (*dto.PlaybookResponse, error) {
	if err := requireCollectionsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	cfg, raw, err := parsePlaybookConfig(req.Config)
	if err != nil {
		return nil, err
	}

	all, err := s.loadPlaybooks(ctx)
	if err != nil {
		return nil, err
	}
	if len(all) >= maxPlaybooks {
		return nil, ierr.NewErrorf("environment has %d playbooks", len(all)).
			WithHintf("An environment can have at most %d Playbooks.", maxPlaybooks).
			Mark(ierr.ErrInvalidOperation)
	}

	def := dto.NewPlaybookDefinition(ctx, req.Name, lo.FromPtrOr(req.Enabled, true), false, 0)
	var version *workflow.WorkflowDefinitionVersion
	err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
		version = dto.NewPlaybookVersion(txCtx, def.ID, 1, raw)
		if err := s.WorkflowVersionRepo.Create(txCtx, version); err != nil {
			return err
		}
		def.CurrentVersionID = version.ID
		if err := s.WorkflowDefinitionRepo.Create(txCtx, def); err != nil {
			return err
		}

		// The new Playbook goes just above the catch-all.
		ordered := lo.Filter(all, func(p storedPlaybook, _ int) bool { return !p.def.IsDefault })
		ordered = append(ordered, storedPlaybook{def: def})
		ordered = append(ordered, lo.Filter(all, func(p storedPlaybook, _ int) bool { return p.def.IsDefault })...)
		return s.renumber(txCtx, ordered)
	})
	if err != nil {
		return nil, err
	}

	return storedPlaybook{
		def:     def,
		version: version,
		config:  cfg,
	}.response(), nil
}

func (s *playbookService) UpdatePlaybook(ctx context.Context, id string, req dto.UpdatePlaybookRequest) (*dto.PlaybookResponse, error) {
	if err := requireCollectionsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}

	p, err := s.getPlaybook(ctx, id)
	if err != nil {
		return nil, err
	}

	cfg, raw := p.config, json.RawMessage(nil)
	if len(req.Config) > 0 {
		if cfg, raw, err = parsePlaybookConfig(req.Config); err != nil {
			return nil, err
		}
	}
	if err := checkCatchAllEdit(p.def, cfg, req.Enabled); err != nil {
		return nil, err
	}

	def := *p.def
	def.Name = lo.FromPtrOr(req.Name, def.Name)
	def.Enabled = lo.FromPtrOr(req.Enabled, def.Enabled)

	// Only a config change saves a new version; renaming or switching a Playbook on or off does not.
	version := p.version
	save := func() error {
		return s.DB.WithTx(ctx, func(txCtx context.Context) error {
			if raw != nil {
				latest, err := s.WorkflowVersionRepo.GetLatestNumber(txCtx, def.ID)
				if err != nil {
					return err
				}
				version = dto.NewPlaybookVersion(txCtx, def.ID, latest+1, raw)
				if err := s.WorkflowVersionRepo.Create(txCtx, version); err != nil {
					return err
				}
				def.CurrentVersionID = version.ID
			}
			updated, err := s.WorkflowDefinitionRepo.Update(txCtx, &def)
			if err != nil {
				return err
			}
			def = *updated
			return nil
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

	return s.response(ctx, storedPlaybook{
		def:     &def,
		version: version,
		config:  cfg,
	})
}

func (s *playbookService) DeletePlaybook(ctx context.Context, id string) error {
	if err := requireCollectionsEnabled(ctx, s.ServiceParams); err != nil {
		return err
	}

	all, err := s.loadPlaybooks(ctx)
	if err != nil {
		return err
	}
	target, ok := lo.Find(all, func(p storedPlaybook) bool { return p.def.ID == id })
	if !ok {
		return playbookNotFound(id)
	}
	if target.def.IsDefault {
		return ierr.NewErrorf("playbook %s is the catch-all", id).
			WithHint("The catch-all Playbook can't be deleted. Edit its steps instead.").
			Mark(ierr.ErrInvalidOperation)
	}

	// Running invoices keep the version they started with; archiving stops new matches only.
	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := s.WorkflowDefinitionRepo.Archive(txCtx, id); err != nil {
			return err
		}
		return s.renumber(txCtx, lo.Filter(all, func(p storedPlaybook, _ int) bool { return p.def.ID != id }))
	})
}

func (s *playbookService) ReorderPlaybooks(ctx context.Context, req dto.ReorderPlaybooksRequest) (*dto.ListPlaybooksResponse, error) {
	if err := requireCollectionsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}

	all, err := s.loadPlaybooks(ctx)
	if err != nil {
		return nil, err
	}
	movable := lo.Filter(all, func(p storedPlaybook, _ int) bool { return !p.def.IsDefault })
	byID := lo.KeyBy(movable, func(p storedPlaybook) string { return p.def.ID })
	if len(lo.Uniq(req.IDs)) != len(req.IDs) || len(req.IDs) != len(movable) || len(lo.PickByKeys(byID, req.IDs)) != len(movable) {
		return nil, ierr.NewError("reorder must list every playbook except the catch-all once").
			WithHint("List every Playbook except the catch-all exactly once, in the new order.").
			Mark(ierr.ErrValidation)
	}

	ordered := lo.Map(req.IDs, func(id string, _ int) storedPlaybook { return byID[id] })
	ordered = append(ordered, lo.Filter(all, func(p storedPlaybook, _ int) bool { return p.def.IsDefault })...)
	if err := s.DB.WithTx(ctx, func(txCtx context.Context) error { return s.renumber(txCtx, ordered) }); err != nil {
		return nil, err
	}

	items, err := s.responses(ctx, ordered)
	if err != nil {
		return nil, err
	}
	return &dto.ListPlaybooksResponse{
		Items:      items,
		Pagination: types.NewPaginationResponse(len(ordered), len(ordered), 0),
	}, nil
}

func (s *playbookService) ActivePlaybooks(ctx context.Context) ([]playbook.Candidate, error) {
	all, err := s.loadPlaybooks(ctx)
	if err != nil {
		return nil, err
	}
	enabled := lo.Filter(all, func(p storedPlaybook, _ int) bool { return p.def.Enabled })
	return lo.Map(enabled, func(p storedPlaybook, _ int) playbook.Candidate {
		return playbook.Candidate{
			PlaybookID: p.def.ID,
			VersionID:  p.version.ID,
			Name:       p.def.Name,
			IsDefault:  p.def.IsDefault,
			Config:     p.config,
		}
	}), nil
}

// renumber stores positions 1..n in the given order, writing only the Playbooks whose position changed.
func (s *playbookService) renumber(ctx context.Context, ordered []storedPlaybook) error {
	for i, p := range ordered {
		if p.def.Position == i+1 {
			continue
		}
		p.def.Position = i + 1
		updated, err := s.WorkflowDefinitionRepo.Update(ctx, p.def)
		if err != nil {
			return err
		}
		*p.def = *updated
	}
	return nil
}

// loadPlaybooks reads the environment's Playbooks in match order (position, catch-all last), seeding the catch-all.
func (s *playbookService) loadPlaybooks(ctx context.Context) ([]storedPlaybook, error) {
	defs, err := s.listPlaybookDefinitions(ctx)
	if err != nil {
		return nil, err
	}
	if !lo.ContainsBy(defs, func(f *workflow.WorkflowDefinition) bool { return f.IsDefault }) {
		if err := s.seedCatchAll(ctx, len(defs)+1); err != nil {
			return nil, err
		}
		if defs, err = s.listPlaybookDefinitions(ctx); err != nil {
			return nil, err
		}
	}
	return s.readPlaybooks(ctx, defs)
}

// readPlaybooks reads the definitions' current versions and configs, keeping their order.
func (s *playbookService) readPlaybooks(ctx context.Context, defs []*workflow.WorkflowDefinition) ([]storedPlaybook, error) {
	versions, err := s.WorkflowVersionRepo.ListByIDs(ctx, lo.Map(defs, func(f *workflow.WorkflowDefinition, _ int) string { return f.CurrentVersionID }))
	if err != nil {
		return nil, err
	}
	byID := lo.KeyBy(versions, func(v *workflow.WorkflowDefinitionVersion) string { return v.ID })

	out := make([]storedPlaybook, 0, len(defs))
	for _, f := range defs {
		p, err := toStoredPlaybook(f, byID[f.CurrentVersionID])
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

func (s *playbookService) listPlaybookDefinitions(ctx context.Context) ([]*workflow.WorkflowDefinition, error) {
	filter := types.NewWorkflowDefinitionFilter()
	filter.QueryFilter = types.NewNoLimitPublishedQueryFilter()
	filter.WorkflowUseCase = types.WorkflowUseCaseDunningPlaybook

	defs, err := s.WorkflowDefinitionRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(defs, func(i, j int) bool {
		if defs[i].IsDefault != defs[j].IsDefault {
			return !defs[i].IsDefault
		}
		if defs[i].Position != defs[j].Position {
			return defs[i].Position < defs[j].Position
		}
		return defs[i].CreatedAt.Before(defs[j].CreatedAt)
	})
	return defs, nil
}

// seedCatchAll creates the locked catch-all once per environment; a concurrent seed loses on the default-once index.
func (s *playbookService) seedCatchAll(ctx context.Context, position int) error {
	raw, err := json.Marshal(playbook.CatchAllConfig())
	if err != nil {
		return ierr.WithError(err).WithHint("Failed to build the catch-all Playbook").Mark(ierr.ErrSystem)
	}

	def := dto.NewPlaybookDefinition(ctx, playbook.CatchAllName, true, true, position)
	err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
		version := dto.NewPlaybookVersion(txCtx, def.ID, 1, raw)
		if err := s.WorkflowVersionRepo.Create(txCtx, version); err != nil {
			return err
		}
		def.CurrentVersionID = version.ID
		return s.WorkflowDefinitionRepo.Create(txCtx, def)
	})
	if ierr.IsAlreadyExists(err) {
		return nil
	}
	return err
}

func (s *playbookService) getPlaybook(ctx context.Context, id string) (storedPlaybook, error) {
	f, err := s.WorkflowDefinitionRepo.Get(ctx, id)
	if err != nil {
		return storedPlaybook{}, err
	}
	if f.WorkflowUseCase != types.WorkflowUseCaseDunningPlaybook || f.Status != types.StatusPublished {
		return storedPlaybook{}, playbookNotFound(id)
	}
	v, err := s.WorkflowVersionRepo.Get(ctx, f.CurrentVersionID)
	if err != nil {
		return storedPlaybook{}, err
	}
	return toStoredPlaybook(f, v)
}

func toStoredPlaybook(f *workflow.WorkflowDefinition, v *workflow.WorkflowDefinitionVersion) (storedPlaybook, error) {
	if v == nil {
		return storedPlaybook{}, ierr.NewErrorf("playbook %s has no current version", f.ID).
			WithHint("Failed to read the Playbook").
			Mark(ierr.ErrSystem)
	}
	cfg, err := playbook.ParseConfig(v.Definition)
	if err != nil {
		return storedPlaybook{}, ierr.WithError(err).
			WithHintf("Playbook %s has a stored config that no longer validates.", f.ID).
			Mark(ierr.ErrSystem)
	}
	return storedPlaybook{
		def:     f,
		version: v,
		config:  cfg,
	}, nil
}

// parsePlaybookConfig validates a config and returns it with its normalized JSON for storage.
func parsePlaybookConfig(raw json.RawMessage) (playbook.Config, json.RawMessage, error) {
	cfg, err := playbook.ParseConfig(raw)
	if err != nil {
		return playbook.Config{}, nil, err
	}
	if _, err := playbook.CompileConditions(cfg.Conditions); err != nil {
		return playbook.Config{}, nil, err
	}
	normalized, err := json.Marshal(cfg)
	if err != nil {
		return playbook.Config{}, nil, ierr.WithError(err).WithHint("Failed to save the Playbook").Mark(ierr.ErrSystem)
	}
	return cfg, normalized, nil
}

// checkCatchAllEdit keeps the catch-all matching every invoice and ending its runs: no conditions, a stop age and
// always on.
func checkCatchAllEdit(f *workflow.WorkflowDefinition, cfg playbook.Config, enabled *bool) error {
	if !f.IsDefault {
		return nil
	}
	if len(cfg.Conditions) > 0 {
		return ierr.NewError("catch-all playbook can't have conditions").
			WithHint("The catch-all Playbook takes every invoice no other Playbook matches, so it can't have conditions.").
			Mark(ierr.ErrValidation)
	}
	if cfg.Stop.AfterDaysOverdue < 1 {
		return ierr.NewError("catch-all playbook needs a stop age").
			WithHint("The catch-all Playbook must stop or hand off after a number of days overdue.").
			Mark(ierr.ErrValidation)
	}
	if enabled != nil && !*enabled {
		return ierr.NewError("catch-all playbook can't be disabled").
			WithHint("The catch-all Playbook can't be switched off.").
			Mark(ierr.ErrInvalidOperation)
	}
	return nil
}

func playbookNotFound(id string) error {
	return ierr.NewErrorf("playbook %s not found", id).
		WithHintf("Playbook %s was not found.", id).
		Mark(ierr.ErrNotFound)
}
