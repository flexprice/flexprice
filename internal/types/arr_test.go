package types

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestARRComputeScope(t *testing.T) {
	tests := []struct {
		name            string
		scope           ARRComputeScope
		wantErr         bool
		requiresScopeID bool
	}{
		{name: "customer", scope: ARRComputeScopeCustomer, requiresScopeID: true},
		{name: "plan", scope: ARRComputeScopePlan, requiresScopeID: true},
		{name: "addon", scope: ARRComputeScopeAddon, requiresScopeID: true},
		{name: "environment", scope: ARRComputeScopeEnvironment, requiresScopeID: false},
		{name: "replay", scope: ARRComputeScopeReplay, requiresScopeID: false},
		{name: "empty invalid", scope: "", wantErr: true},
		{name: "unknown invalid", scope: ARRComputeScope("unknown"), wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.scope.Validate()
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.requiresScopeID, tc.scope.RequiresScopeID())
		})
	}
}

func TestTemporalARRComputeWorkflow(t *testing.T) {
	require.NoError(t, TemporalARRComputeWorkflow.Validate())
	require.Equal(t, TemporalTaskQueueSubscription, TemporalARRComputeWorkflow.TaskQueue())
	require.Contains(t, GetWorkflowsForTaskQueue(TemporalTaskQueueSubscription), TemporalARRComputeWorkflow)
	require.NotContains(t, GetWorkflowsForTaskQueue(TemporalTaskQueueCron), TemporalARRComputeWorkflow)
	require.True(t, ShouldTrackWorkflowType(TemporalARRComputeWorkflow))
}
