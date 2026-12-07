package customerdeletion

import (
	"testing"
	"time"

	"github.com/flexprice/flexprice/ent"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenStatesReturnsCopy(t *testing.T) {
	first := OpenStates()
	first[0] = "mutated"
	assert.Equal(t, StatePendingSuppression, OpenStates()[0])
}

func TestIsOpenState(t *testing.T) {
	for _, state := range []string{StatePendingSuppression, StateSuppressed, StateRedacting} {
		assert.True(t, IsOpenState(state), state)
		assert.False(t, IsTerminalState(state), state)
	}
	for _, state := range []string{StateCompleted, StateFailed, StateCancelled} {
		assert.False(t, IsOpenState(state), state)
		assert.True(t, IsTerminalState(state), state)
	}
	assert.False(t, IsOpenState(""))
	assert.False(t, IsTerminalState("nonsense"))
}

func TestCanTransition(t *testing.T) {
	legal := map[string][]string{
		StatePendingSuppression: {StateSuppressed, StateFailed, StateCancelled},
		StateSuppressed:         {StateRedacting, StateCompleted, StateFailed, StateCancelled},
		StateRedacting:          {StateCompleted, StateFailed},
	}
	for from, tos := range legal {
		for _, to := range tos {
			assert.True(t, CanTransition(from, to), "%s -> %s", from, to)
		}
	}

	for _, from := range []string{StateCompleted, StateFailed, StateCancelled} {
		for _, to := range append(OpenStates(), StateCompleted) {
			assert.False(t, CanTransition(from, to), "terminal %s -> %s", from, to)
		}
	}

	assert.False(t, CanTransition(StatePendingSuppression, StateRedacting))
	assert.False(t, CanTransition(StatePendingSuppression, StateCompleted))
	assert.False(t, CanTransition("", StateSuppressed))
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
		State:                 StateSuppressed,
		RequestedAt:           now,
		SuppressedAt:          &later,
		RedactedAt:            &later,
		CooldownUntil:         &later,
		IrreversibleStartedAt: &later,
		RequestedVia:          RequestedViaAPI,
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
	assert.Equal(t, StateSuppressed, got.State)
	assert.Equal(t, now, got.RequestedAt)
	assert.Equal(t, &later, got.SuppressedAt)
	assert.Equal(t, &later, got.RedactedAt)
	assert.Equal(t, &later, got.CooldownUntil)
	assert.Equal(t, &later, got.IrreversibleStartedAt)
	assert.Equal(t, RequestedViaAPI, got.RequestedVia)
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
		Category:           CategoryCustomerPG,
		Disposition:        DispositionRetained,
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
	assert.Equal(t, CategoryCustomerPG, got.Category)
	assert.Equal(t, DispositionRetained, got.Disposition)
	assert.Equal(t, "tax", got.LegalBasis)
	assert.Equal(t, &now, got.VerifiedAt)
	assert.Equal(t, map[string]interface{}{"ok": true}, got.VerificationResult)
	assert.Equal(t, "env_1", got.EnvironmentID)
	assert.Equal(t, "tenant_1", got.TenantID)
}

func TestCategoryListFromEnt(t *testing.T) {
	got := CategoryListFromEnt([]*ent.CustomerDeletionCategory{
		{ID: "cat_1", Category: CategoryCustomerPG},
		{ID: "cat_2", Category: "other"},
	})

	require.Len(t, got, 2)
	assert.Equal(t, "cat_1", got[0].ID)
	assert.Equal(t, "cat_2", got[1].ID)

	assert.Empty(t, CategoryListFromEnt([]*ent.CustomerDeletionCategory{}))
}
