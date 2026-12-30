// Package dunning holds the activities of DunningWorkflow.
package dunning

import (
	"context"

	"go.temporal.io/sdk/temporal"

	"github.com/flexprice/flexprice/internal/ee/service/collections"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
)

// finalErrorType marks activity errors that retrying cannot fix.
const finalErrorType = "dunning_activity_failed"

// DunningActivities runs DunningWorkflow's side effects through the Dunning service.
type DunningActivities struct {
	dunning collections.DunningService
}

func NewDunningActivities(dunning collections.DunningService) *DunningActivities {
	return &DunningActivities{dunning: dunning}
}

func scoped(ctx context.Context, s models.DunningScope) context.Context {
	ctx = types.SetTenantID(ctx, s.TenantID)
	ctx = types.SetEnvironmentID(ctx, s.EnvironmentID)
	return types.WithForceWriter(ctx)
}

// final makes validation and not-found errors non-retryable; others stay retryable.
func final(err error) error {
	if err != nil && (ierr.IsValidation(err) || ierr.IsNotFound(err)) {
		return temporal.NewNonRetryableApplicationError(ierr.DisplayMessage(err), finalErrorType, err)
	}
	return err
}

func (a *DunningActivities) DunningLoadInvoiceActivity(ctx context.Context, in models.DunningScope) (*models.DunningInvoice, error) {
	out, err := a.dunning.LoadInvoice(scoped(ctx, in), in.InvoiceID)
	return out, final(err)
}

func (a *DunningActivities) DunningStageDraftActivity(ctx context.Context, in models.DunningStepInput) (*models.DunningStepResult, error) {
	out, err := a.dunning.StageStep(scoped(ctx, in.DunningScope), in)
	return out, final(err)
}

func (a *DunningActivities) DunningQueueSendActivity(ctx context.Context, in models.DunningStepInput) (*models.DunningStepResult, error) {
	out, err := a.dunning.QueueStep(scoped(ctx, in.DunningScope), in)
	return out, final(err)
}

func (a *DunningActivities) DunningMarkPromiseMissedActivity(ctx context.Context, in models.DunningPromiseInput) error {
	return final(a.dunning.MarkPromiseMissed(scoped(ctx, in.DunningScope), in))
}

func (a *DunningActivities) DunningPauseServicesActivity(ctx context.Context, in models.DunningStepInput) error {
	return final(a.dunning.PauseServices(scoped(ctx, in.DunningScope), in))
}

func (a *DunningActivities) DunningProjectRunActivity(ctx context.Context, in models.DunningProjectionInput) error {
	return final(a.dunning.ProjectRun(scoped(ctx, in.DunningScope), in))
}
