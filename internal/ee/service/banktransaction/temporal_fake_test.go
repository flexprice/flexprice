package banktransaction

import (
	"context"
	"sync"

	"github.com/flexprice/flexprice/internal/temporal/models"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/types"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/converter"
)

// fakeTemporal stands in for Temporal: a start while a run with the same ID is open joins it, Describe reports the open
// runs with their memo, and finish runs each open statement classification as its workflow does, through the same
// service steps its activities call.
type fakeTemporal struct {
	temporalservice.TemporalService
	mu      sync.Mutex
	starts  []models.StartWorkflowOptions
	running map[string]models.StartWorkflowOptions
	inputs  map[string]models.BankStatementClassificationWorkflowInput
	// describeErr, when set, is what every Describe answers.
	describeErr error
}

func newFakeTemporal() *fakeTemporal {
	return &fakeTemporal{running: map[string]models.StartWorkflowOptions{}, inputs: map[string]models.BankStatementClassificationWorkflowInput{}}
}

// use makes the suite's bank-transaction services start their workflows on t.
func (t *fakeTemporal) use(s *PaymentMatchingSuite) *fakeTemporal {
	return t.on(s.matching, s.imports)
}

// on makes the given bank-transaction services start their workflows on t.
func (t *fakeTemporal) on(services ...interface{}) *fakeTemporal {
	for _, svc := range services {
		switch svc := svc.(type) {
		case *paymentMatchingService:
			svc.workflows = t
		case *paymentImportService:
			svc.workflows = t
		}
	}
	return t
}

type fakeRun struct{ id string }

func (r fakeRun) GetID() string                          { return r.id }
func (r fakeRun) GetRunID() string                       { return "run_" + r.id }
func (r fakeRun) Get(context.Context, interface{}) error { return nil }

func (t *fakeTemporal) StartWorkflow(_ context.Context, options models.StartWorkflowOptions, workflow types.TemporalWorkflowType, args ...interface{}) (models.WorkflowRun, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.starts = append(t.starts, options)
	if _, open := t.running[options.ID]; open {
		return fakeRun{id: options.ID}, nil
	}
	t.running[options.ID] = options
	if input, ok := args[0].(models.BankStatementClassificationWorkflowInput); ok && workflow == types.TemporalBankStatementClassificationWorkflow {
		t.inputs[options.ID] = input
	}
	return fakeRun{id: options.ID}, nil
}

func (t *fakeTemporal) DescribeWorkflowExecution(_ context.Context, workflowID, _ string) (interface{}, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.describeErr != nil {
		return nil, t.describeErr
	}
	options, open := t.running[workflowID]
	if !open {
		return nil, serviceerror.NewNotFound("workflow not found")
	}
	memo := &commonpb.Memo{Fields: map[string]*commonpb.Payload{}}
	for key, value := range options.Memo {
		payload, err := converter.GetDefaultDataConverter().ToPayload(value)
		if err != nil {
			return nil, err
		}
		memo.Fields[key] = payload
	}
	return &workflowservice.DescribeWorkflowExecutionResponse{WorkflowExecutionInfo: &workflowpb.WorkflowExecutionInfo{
		Status: enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING,
		Memo:   memo,
	}}, nil
}

// input is the statement classification started for the file.
func (t *fakeTemporal) input(ctx context.Context, fileSHA256 string) models.BankStatementClassificationWorkflowInput {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.inputs[models.BankStatementClassificationWorkflowID(types.GetTenantID(ctx), types.GetEnvironmentID(ctx), fileSHA256)]
}

// finish runs every open statement classification to the end, as BankStatementClassificationWorkflow does.
func (t *fakeTemporal) finish(ctx context.Context, matching PaymentMatchingService) error {
	t.mu.Lock()
	inputs := make(map[string]models.BankStatementClassificationWorkflowInput, len(t.inputs))
	for id, input := range t.inputs {
		if _, open := t.running[id]; open {
			inputs[id] = input
		}
	}
	t.mu.Unlock()

	for id, input := range inputs {
		for {
			identified, err := matching.IdentifyStatementLines(ctx, input.FileSHA256)
			if err != nil {
				return err
			}
			if identified == 0 {
				break
			}
		}
		if err := matching.ClassifyStatement(ctx, input.FileSHA256, input.StartedAt); err != nil {
			return err
		}
		t.mu.Lock()
		delete(t.running, id)
		t.mu.Unlock()
	}
	return nil
}
