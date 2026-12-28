package customerdeletion

import (
	"testing"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/assert"
)

func TestCanTransition(t *testing.T) {
	legal := map[types.CustomerDeletionState][]types.CustomerDeletionState{
		types.CustomerDeletionStatePendingSuppression: {types.CustomerDeletionStateSuppressed, types.CustomerDeletionStateFailed, types.CustomerDeletionStateCancelled},
		types.CustomerDeletionStateSuppressed:         {types.CustomerDeletionStateRedacting, types.CustomerDeletionStateCompleted, types.CustomerDeletionStateFailed, types.CustomerDeletionStateCancelled},
		types.CustomerDeletionStateRedacting:          {types.CustomerDeletionStateCompleted, types.CustomerDeletionStateFailed},
	}
	for from, tos := range legal {
		for _, to := range tos {
			assert.True(t, CanTransition(from, to), "%s -> %s", from, to)
		}
	}

	for _, from := range []types.CustomerDeletionState{types.CustomerDeletionStateCompleted, types.CustomerDeletionStateFailed, types.CustomerDeletionStateCancelled} {
		for _, to := range append(OpenStates(), types.CustomerDeletionStateCompleted) {
			assert.False(t, CanTransition(from, to), "terminal %s -> %s", from, to)
		}
	}

	assert.False(t, CanTransition(types.CustomerDeletionStatePendingSuppression, types.CustomerDeletionStateRedacting))
	assert.False(t, CanTransition(types.CustomerDeletionStatePendingSuppression, types.CustomerDeletionStateCompleted))
	assert.False(t, CanTransition("", types.CustomerDeletionStateSuppressed))
}
