package service

import (
	"testing"

	"github.com/flexprice/flexprice/internal/domain/settings"
	ierr "github.com/flexprice/flexprice/internal/errors"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

// Reply triage starts only where the environment turned it on: off, nothing is asked of Temporal at all.
func TestReplyTriageStartsOnlyWhenTurnedOn(t *testing.T) {
	require.Nil(t, temporalservice.GetGlobalTemporalService(), "the test needs no Temporal, so a start attempt fails")
	ctx := reminderCtxFor("tenant_a", "env_a")
	f := newReminderFixture(t, ctx)
	p := f.params(f.reminders)
	require.NoError(t, startReplyTriage(ctx, p, "elog_1"), "off by default")

	_ = f.settings.DeleteByKey(ctx, types.SettingKeyCollectionsConfig)
	require.NoError(t, f.settings.Create(ctx, &settings.Setting{
		ID: types.GenerateUUIDWithPrefix("setting"), Key: types.SettingKeyCollectionsConfig,
		Value:         map[string]interface{}{"enabled": true, "ai_reply_triage_enabled": true},
		EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
	}))
	err := startReplyTriage(ctx, p, "elog_1")
	require.True(t, ierr.IsServiceUnavailable(err), "turned on, it tries to start the workflow: %v", err)
}
