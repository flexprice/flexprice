package service

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/config"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	temporalclient "github.com/flexprice/flexprice/internal/temporal/client"
	temporalInterceptor "github.com/flexprice/flexprice/internal/temporal/interceptor"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/temporal/worker"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/serviceerror"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type startClient struct {
	temporalclient.TemporalClient
	errors []error
	starts int
	stops  int
	order  *[]string
}

func (c *startClient) Start(context.Context) error {
	c.starts++
	if len(c.errors) == 0 {
		return nil
	}
	err := c.errors[0]
	c.errors = c.errors[1:]
	return err
}

func (c *startClient) Stop(context.Context) error {
	c.stops++
	if c.order != nil {
		*c.order = append(*c.order, "client")
	}
	return nil
}

type stopWorkers struct {
	worker.TemporalWorkerManager
	order *[]string
}

func (m *stopWorkers) StopAllWorkers() error {
	*m.order = append(*m.order, "workers")
	return nil
}

func newTestService(tc temporalclient.TemporalClient, wm worker.TemporalWorkerManager) TemporalService {
	return NewTemporalService(tc, wm, logger.NewNoopLogger(), nil, &config.TemporalConfig{})
}

func TestTemporalServiceStartRetriesOnlyTransientErrors(t *testing.T) {
	tests := []struct {
		name       string
		errors     []error
		wantStarts int
		wantErr    bool
	}{
		{
			name:       "temporal unavailable retries",
			errors:     []error{serviceerror.NewUnavailable("not ready"), nil},
			wantStarts: 2,
		},
		{
			name:       "temporal deadline exceeded retries",
			errors:     []error{serviceerror.NewDeadlineExceeded("not ready"), nil},
			wantStarts: 2,
		},
		{
			name:       "grpc unavailable retries",
			errors:     []error{status.Error(codes.Unavailable, "not ready"), nil},
			wantStarts: 2,
		},
		{
			name:       "grpc deadline exceeded retries",
			errors:     []error{status.Error(codes.DeadlineExceeded, "not ready"), nil},
			wantStarts: 2,
		},
		{
			name:       "permanent error fails immediately",
			errors:     []error{errors.New("invalid namespace"), nil},
			wantStarts: 1,
			wantErr:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &startClient{errors: tt.errors}
			service := newTestService(client, nil)
			err := service.Start(context.Background())
			if (err != nil) != tt.wantErr {
				t.Fatalf("Start() error = %v, wantErr %v", err, tt.wantErr)
			}
			if client.starts != tt.wantStarts {
				t.Fatalf("Start() calls = %d, want %d", client.starts, tt.wantStarts)
			}
		})
	}
}

func TestTemporalServiceStartStopsRetryWhenContextExpires(t *testing.T) {
	client := &startClient{errors: []error{status.Error(codes.Unavailable, "not ready")}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	err := newTestService(client, nil).Start(ctx)
	if err == nil {
		t.Fatal("Start() error = nil, want context timeout")
	}
	if client.starts != 1 {
		t.Fatalf("Start() calls = %d, want 1 before retry delay is canceled", client.starts)
	}
}

func TestTemporalServiceStopStopsWorkersBeforeClient(t *testing.T) {
	var order []string
	client := &startClient{order: &order}
	service := newTestService(client, &stopWorkers{order: &order})

	if err := service.Stop(context.Background()); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if want := []string{"workers", "client"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("Stop() order = %v, want %v", order, want)
	}
	if client.stops != 1 {
		t.Fatalf("Stop() client calls = %d, want 1", client.stops)
	}
}

func TestBuildWorkerOptionsQueueOverrides(t *testing.T) {
	s := &temporalService{workerConfig: config.TemporalWorkerConfig{
		MaxConcurrentActivityExecutionSize: 10,
		WorkerActivitiesPerSecond:          5,
		TaskQueueActivitiesPerSecond:       0,
		Queues: map[string]config.TemporalQueueWorkerConfig{
			"invoice": {TaskQueueActivitiesPerSecond: 20},
		},
	}}

	invoice := s.buildWorkerOptions(types.TemporalTaskQueueInvoice)
	if invoice.TaskQueueActivitiesPerSecond != 20 {
		t.Fatalf("invoice queue rate = %v, want 20", invoice.TaskQueueActivitiesPerSecond)
	}
	if invoice.MaxConcurrentActivityExecutionSize != 10 {
		t.Fatalf("invoice queue must inherit global concurrency, got %d", invoice.MaxConcurrentActivityExecutionSize)
	}

	other := s.buildWorkerOptions(types.TemporalTaskQueueCron)
	if other.TaskQueueActivitiesPerSecond != 0 {
		t.Fatalf("unlisted queue rate = %v, want 0", other.TaskQueueActivitiesPerSecond)
	}
}

func TestBuildWorkerOptionsRegistersTimePrecisionInterceptor(t *testing.T) {
	s := &temporalService{}

	options := s.buildWorkerOptions(types.TemporalTaskQueueInvoice)
	for _, i := range options.Interceptors {
		if _, ok := i.(*temporalInterceptor.TimePrecisionInterceptor); ok {
			return
		}
	}
	t.Fatalf("worker interceptors %T do not include the time-precision interceptor", options.Interceptors)
}

func TestBuildBankStatementClassificationInput(t *testing.T) {
	s := &temporalService{}
	tests := []struct {
		name    string
		params  interface{}
		want    interface{}
		wantErr bool
	}{
		{"fills the scope", models.BankStatementClassificationWorkflowInput{FileSHA256: "sha"},
			models.BankStatementClassificationWorkflowInput{FileSHA256: "sha", TenantID: "tenant_1", EnvironmentID: "env_1", UserID: "user_1"}, false},
		{"refuses another input type", "sha", nil, true},
		{"refuses an input without a file", models.BankStatementClassificationWorkflowInput{}, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := types.SetUserID(types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_1"), "env_1"), "user_1")
			got, err := s.buildWorkflowInput(ctx, types.TemporalBankStatementClassificationWorkflow, tt.params)
			if tt.wantErr {
				require.True(t, ierr.IsValidation(err), "%v", err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

// A statement file has one classification run at a time per environment: the import and a retry share its id, so a
// second start while it runs is refused instead of matching the same lines twice.
func TestBankStatementClassificationWorkflowIDIsOnePerFile(t *testing.T) {
	s := &temporalService{}
	in := models.BankStatementClassificationWorkflowInput{FileSHA256: "sha", TenantID: "tenant_1", EnvironmentID: "env_1"}
	id := s.generateWorkflowID(types.TemporalBankStatementClassificationWorkflow, in)
	require.Equal(t, "wf_bank_statement_classification_env_1_sha", id)
	require.Equal(t, id, s.generateWorkflowID(types.TemporalBankStatementClassificationWorkflow, in))
	in.EnvironmentID = "env_2"
	require.NotEqual(t, id, s.generateWorkflowID(types.TemporalBankStatementClassificationWorkflow, in), "the same file in another environment runs apart")
}
