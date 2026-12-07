package customerdeletion

import (
	"testing"
	"time"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenStatesReturnsCopy(t *testing.T) {
	first := OpenStates()
	first[0] = "mutated"
	assert.Equal(t, types.CustomerDeletionStatePendingSuppression, OpenStates()[0])
}

func TestIsOpenState(t *testing.T) {
	for _, state := range []types.CustomerDeletionState{types.CustomerDeletionStatePendingSuppression, types.CustomerDeletionStateSuppressed, types.CustomerDeletionStateRedacting} {
		assert.True(t, IsOpenState(state), state.String())
		assert.False(t, IsTerminalState(state), state.String())
	}
	for _, state := range []types.CustomerDeletionState{types.CustomerDeletionStateCompleted, types.CustomerDeletionStateFailed, types.CustomerDeletionStateCancelled} {
		assert.False(t, IsOpenState(state), state.String())
		assert.True(t, IsTerminalState(state), state.String())
	}
	assert.False(t, IsOpenState(""))
	assert.False(t, IsTerminalState("nonsense"))
}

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

func TestFromEntNil(t *testing.T) {
	assert.Nil(t, FromEnt(nil))
	assert.Nil(t, CategoryFromEnt(nil))
	assert.Nil(t, CategoryListFromEnt(nil))
}

func TestFromEntMapsEveryField(t *testing.T) {
	now := time.Now().UTC()
	later := now.Add(time.Hour)

	got := FromEnt(&ent.CustomerDeletionRequest{
		ID:                    "cdr_1",
		CustomerID:            "cust_1",
		ExternalID:            "acme-1",
		SubjectRef:            "deadbeef",
		State:                 types.CustomerDeletionStateSuppressed.String(),
		RequestedAt:           now,
		SuppressedAt:          &later,
		RedactedAt:            &later,
		CooldownUntil:         &later,
		IrreversibleStartedAt: &later,
		RequestedVia:          types.CustomerDeletionRequestedViaAPI.String(),
		RetentionPolicy:       map[string]interface{}{"k": "v"},
		FailureReason:         "boom",
		EnvironmentID:         "env_1",
		TenantID:              "tenant_1",
		Status:                "published",
		CreatedAt:             now,
		UpdatedAt:             now,
		CreatedBy:             "u1",
		UpdatedBy:             "u2",
	})

	require.NotNil(t, got)
	assert.Equal(t, "cdr_1", got.ID)
	assert.Equal(t, "cust_1", got.CustomerID)
	assert.Equal(t, "acme-1", got.ExternalID)
	assert.Equal(t, "deadbeef", got.SubjectRef)
	assert.Equal(t, types.CustomerDeletionStateSuppressed, got.State)
	assert.Equal(t, now, got.RequestedAt)
	assert.Equal(t, &later, got.SuppressedAt)
	assert.Equal(t, &later, got.RedactedAt)
	assert.Equal(t, &later, got.CooldownUntil)
	assert.Equal(t, &later, got.IrreversibleStartedAt)
	assert.Equal(t, types.CustomerDeletionRequestedViaAPI, got.RequestedVia)
	assert.Equal(t, map[string]interface{}{"k": "v"}, got.RetentionPolicy)
	assert.Equal(t, "boom", got.FailureReason)
	assert.Equal(t, "env_1", got.EnvironmentID)
	assert.Equal(t, "tenant_1", got.TenantID)
	assert.Equal(t, "u1", got.CreatedBy)
	assert.Equal(t, "u2", got.UpdatedBy)
}

func TestCategoryFromEntMapsEveryField(t *testing.T) {
	now := time.Now().UTC()

	got := CategoryFromEnt(&ent.CustomerDeletionCategory{
		ID:                 "cat_1",
		RequestID:          "cdr_1",
		Category:           types.CustomerDeletionCategoryCustomerPG.String(),
		Disposition:        types.CustomerDeletionDispositionRetained.String(),
		LegalBasis:         "tax",
		VerifiedAt:         &now,
		VerificationResult: map[string]interface{}{"ok": true},
		EnvironmentID:      "env_1",
		TenantID:           "tenant_1",
		Status:             "published",
	})

	require.NotNil(t, got)
	assert.Equal(t, "cat_1", got.ID)
	assert.Equal(t, "cdr_1", got.RequestID)
	assert.Equal(t, types.CustomerDeletionCategoryCustomerPG, got.Category)
	assert.Equal(t, types.CustomerDeletionDispositionRetained, got.Disposition)
	assert.Equal(t, "tax", got.LegalBasis)
	assert.Equal(t, &now, got.VerifiedAt)
	assert.Equal(t, map[string]interface{}{"ok": true}, got.VerificationResult)
	assert.Equal(t, "env_1", got.EnvironmentID)
	assert.Equal(t, "tenant_1", got.TenantID)
}

func TestCategoryListFromEnt(t *testing.T) {
	got := CategoryListFromEnt([]*ent.CustomerDeletionCategory{
		{ID: "cat_1", Category: types.CustomerDeletionCategoryCustomerPG.String()},
		{ID: "cat_2", Category: "other"},
	})

	require.Len(t, got, 2)
	assert.Equal(t, "cat_1", got[0].ID)
	assert.Equal(t, "cat_2", got[1].ID)

	assert.Empty(t, CategoryListFromEnt([]*ent.CustomerDeletionCategory{}))
}
