package banktransaction

import (
	"context"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/logger"
	temporalclient "github.com/flexprice/flexprice/internal/temporal/client"
	"github.com/flexprice/flexprice/internal/temporal/models"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
)

// startErr is what the stub Temporal client answers a workflow start with; nil starts it.
var startErr error

type stubTemporalClient struct {
	temporalclient.TemporalClient
}

type stubWorkflowRun struct {
	models.WorkflowRun
}

func (stubTemporalClient) StartWorkflow(context.Context, models.StartWorkflowOptions, interface{}, ...interface{}) (models.WorkflowRun, error) {
	if startErr != nil {
		return nil, startErr
	}
	return stubWorkflowRun{}, nil
}

// The package's tests start classification against the stub, so a start succeeds unless a test sets startErr.
func init() {
	temporalservice.InitializeGlobalTemporalService(stubTemporalClient{}, nil, logger.NewNoopLogger(), nil, &config.TemporalConfig{})
}
