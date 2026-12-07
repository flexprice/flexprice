// Package playbook holds the activities of the Playbook workflows. Each one scopes the context to the
// Playbook's tenant and environment and hands the work to the service-layer engine.
package playbook

import (
	"context"

	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
)

// Activities are registered by method name; the names match the models.ActivityPlaybook* constants.
type Activities struct {
	engine service.AutomationEngine
}

// NewActivities builds the Playbook activities.
func NewActivities(params service.ServiceParams) *Activities {
	return &Activities{engine: service.NewAutomationEngine(params)}
}

func scoped(ctx context.Context, s models.PlaybookScope) context.Context {
	ctx = types.SetTenantID(ctx, s.TenantID)
	ctx = types.SetEnvironmentID(ctx, s.EnvironmentID)
	ctx = types.SetUserID(ctx, s.UserID)
	return types.WithForceWriter(ctx)
}

func (a *Activities) PlaybookBindRun(ctx context.Context, in models.PlaybookBindRunInput) (*models.PlaybookBindRunResult, error) {
	return a.engine.BindRun(scoped(ctx, in.PlaybookScope), in)
}

func (a *Activities) PlaybookSelectPage(ctx context.Context, in models.PlaybookSelectPageInput) (*models.PlaybookSelectPageResult, error) {
	return a.engine.SelectPage(scoped(ctx, in.PlaybookScope), in)
}

func (a *Activities) PlaybookFinishRun(ctx context.Context, in models.PlaybookFinishRunInput) error {
	return a.engine.FinishRun(scoped(ctx, in.PlaybookScope), in)
}

func (a *Activities) PlaybookReportProgress(ctx context.Context, in models.PlaybookFinishRunInput) error {
	return a.engine.ReportProgress(scoped(ctx, in.PlaybookScope), in)
}

func (a *Activities) PlaybookCheckStep(ctx context.Context, in models.PlaybookStepInput) (*models.PlaybookStepOutcome, error) {
	return a.engine.CheckStep(scoped(ctx, in.PlaybookScope), in)
}

func (a *Activities) PlaybookRecordStep(ctx context.Context, in models.PlaybookStepInput) (*models.PlaybookStepOutcome, error) {
	return a.engine.RecordStep(scoped(ctx, in.PlaybookScope), in)
}

func (a *Activities) PlaybookExecuteAction(ctx context.Context, in models.PlaybookStepInput) (*models.PlaybookStepOutcome, error) {
	return a.engine.ExecuteAction(scoped(ctx, in.PlaybookScope), in)
}

func (a *Activities) PlaybookCompleteReview(ctx context.Context, in models.PlaybookDecisionInput) (*models.PlaybookStepOutcome, error) {
	return a.engine.CompleteReview(scoped(ctx, in.PlaybookScope), in)
}

func (a *Activities) PlaybookOpenApproval(ctx context.Context, in models.PlaybookStepInput) (*models.PlaybookStepOutcome, error) {
	return a.engine.OpenApproval(scoped(ctx, in.PlaybookScope), in)
}

func (a *Activities) PlaybookCloseApproval(ctx context.Context, in models.PlaybookDecisionInput) (*models.PlaybookStepOutcome, error) {
	return a.engine.CloseApproval(scoped(ctx, in.PlaybookScope), in)
}

func (a *Activities) PlaybookResolveWait(ctx context.Context, in models.PlaybookStepInput) (*models.PlaybookStepOutcome, error) {
	return a.engine.ResolveWait(scoped(ctx, in.PlaybookScope), in)
}

func (a *Activities) PlaybookChooseBranch(ctx context.Context, in models.PlaybookStepInput) (*models.PlaybookStepOutcome, error) {
	return a.engine.ChooseBranch(scoped(ctx, in.PlaybookScope), in)
}
