package interceptor

import (
	"context"
	"errors"
	"testing"

	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/temporal/tracking"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

func TestToSnakeCase(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		// Regular camelCase
		{"userName", "user_name"},
		{"firstName", "first_name"},

		// With ID suffix (acronym)
		{"UserID", "user_id"},
		{"TenantID", "tenant_id"},
		{"ScheduledTaskID", "scheduled_task_id"},
		{"EnvironmentID", "environment_id"},

		// With ID in middle
		{"UserIDName", "user_id_name"},

		// Multiple acronyms
		{"HTMLURL", "htmlurl"},
		{"HTMLParser", "html_parser"},
		{"ARRCalcVersion", "arr_calc_version"},

		// Already snake_case
		{"user_name", "user_name"},

		// Single word
		{"User", "user"},
		{"ID", "id"},

		// Empty
		{"", ""},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			result := toSnakeCase(tt.input)
			if result != tt.expected {
				t.Errorf("toSnakeCase(%q) = %q, want %q", tt.input, result, tt.expected)
			}
		})
	}
}

func TestExtractWorkflowContext_CreditNote(t *testing.T) {
	input := models.ZohoBooksCreditNoteSyncWorkflowInput{
		CreditNoteID:  "cn_123",
		TenantID:      "tenant_1",
		EnvironmentID: "env_1",
	}

	for _, arg := range []interface{}{input, &input} {
		tenantID, environmentID, _, entity, entityID, metadata := extractWorkflowContext([]interface{}{arg})
		assert.Equal(t, "tenant_1", tenantID)
		assert.Equal(t, "env_1", environmentID)
		assert.Equal(t, "credit_note", entity)
		assert.Equal(t, "cn_123", entityID)
		assert.NotContains(t, metadata, "credit_note_id")
	}
}

func TestExtractWorkflowContext_EnvironmentFallback(t *testing.T) {
	input := models.ARRComputeInput{
		TenantID:       "tenant_1",
		EnvironmentID:  "env_1",
		Scope:          types.ARRComputeScopeEnvironment,
		ARRCalcVersion: 2,
	}

	tenantID, environmentID, _, entity, entityID, metadata := extractWorkflowContext([]interface{}{input})
	assert.Equal(t, "tenant_1", tenantID)
	assert.Equal(t, "env_1", environmentID)
	assert.Equal(t, "environment", entity)
	assert.Equal(t, "env_1", entityID)
	assert.Equal(t, 2, metadata["arr_calc_version"])
	assert.Equal(t, types.ARRComputeScopeEnvironment, metadata["scope"])

	_, _, _, emptyEntity, emptyEntityID, _ := extractWorkflowContext([]interface{}{models.ARRComputeInput{TenantID: "tenant_1"}})
	assert.Empty(t, emptyEntity)
	assert.Empty(t, emptyEntityID)
}

func trackStartStub(_ context.Context, _ tracking.TrackWorkflowStartActivityInput) error { return nil }
func trackEndStub(_ context.Context, _ tracking.TrackWorkflowEndActivityInput) error     { return nil }

func TestWorkflowTrackingInterceptor_ContinueAsNewAndFailure(t *testing.T) {
	tests := []struct {
		name       string
		wf         func(ctx workflow.Context, in models.ARRComputeInput) error
		wantStatus types.WorkflowExecutionStatus
		wantErrMsg bool
	}{
		{
			name: "ContinueAsNew records ContinuedAsNew with empty error",
			wf: func(ctx workflow.Context, in models.ARRComputeInput) error {
				return workflow.NewContinueAsNewError(ctx, "ARRCompute", in)
			},
			wantStatus: types.WorkflowExecutionStatusContinuedAsNew,
			wantErrMsg: false,
		},
		{
			name: "ordinary error records Failed with message",
			wf: func(_ workflow.Context, _ models.ARRComputeInput) error {
				return errors.New("boom")
			},
			wantStatus: types.WorkflowExecutionStatusFailed,
			wantErrMsg: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			env.SetWorkerOptions(worker.Options{
				Interceptors: []interceptor.WorkerInterceptor{NewWorkflowTrackingInterceptor()},
			})
			env.RegisterActivityWithOptions(trackStartStub, activity.RegisterOptions{Name: "TrackWorkflowStart"})
			env.RegisterActivityWithOptions(trackEndStub, activity.RegisterOptions{Name: "TrackWorkflowEnd"})

			var gotStart tracking.TrackWorkflowStartActivityInput
			var gotEnd tracking.TrackWorkflowEndActivityInput
			env.OnActivity("TrackWorkflowStart", mock.Anything, mock.Anything).Return(
				func(_ context.Context, in tracking.TrackWorkflowStartActivityInput) error {
					gotStart = in
					return nil
				},
			).Once()
			env.OnActivity("TrackWorkflowEnd", mock.Anything, mock.Anything).Return(
				func(_ context.Context, in tracking.TrackWorkflowEndActivityInput) error {
					gotEnd = in
					return nil
				},
			).Once()

			env.ExecuteWorkflow(tc.wf, models.ARRComputeInput{
				TenantID:       "tenant_1",
				EnvironmentID:  "env_1",
				Scope:          types.ARRComputeScopeEnvironment,
				ARRCalcVersion: 3,
			})

			require.True(t, env.IsWorkflowCompleted())
			require.Error(t, env.GetWorkflowError())
			require.Equal(t, "environment", gotStart.Entity)
			require.Equal(t, "env_1", gotStart.EntityID)
			require.Equal(t, float64(3), toFloatOrVal(gotStart.Metadata["arr_calc_version"]))
			require.Equal(t, tc.wantStatus, gotEnd.WorkflowStatus)
			if tc.wantErrMsg {
				require.NotEmpty(t, gotEnd.ErrorMessage)
			} else {
				require.Empty(t, gotEnd.ErrorMessage)
			}
			env.AssertExpectations(t)
		})
	}
}

func toFloatOrVal(v interface{}) interface{} {
	if i, ok := v.(int); ok {
		return float64(i)
	}
	return v
}
