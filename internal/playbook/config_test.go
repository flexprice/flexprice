package playbook

import (
	"encoding/json"
	"testing"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const minimalSteps = `"steps":[{"name":"Friendly","wait_days":3,"action":"send_email","tone":"friendly"}]`

func fieldPaths(t *testing.T, err error) []string {
	t.Helper()
	var fe ierr.FieldErrors
	require.True(t, ierr.As(err, &fe), "want field errors, got %v", err)
	return lo.Map(fe, func(f ierr.FieldError, _ int) string { return f.Path })
}

func TestParseConfigDefaults(t *testing.T) {
	cfg, err := ParseConfig(json.RawMessage(`{` + minimalSteps + `}`))
	require.NoError(t, err)

	assert.Equal(t, DefaultMaxPromises, cfg.PromiseConfig.MaxPromises)
	assert.Equal(t, types.PlaybookApprovalModeAsk, cfg.PromiseConfig.AdditionalPromiseApproval)
	assert.Equal(t, types.PlaybookApprovalModeAsk, cfg.PromiseConfig.FollowUpApproval)
	assert.Equal(t, "s1", cfg.Steps[0].StepID)
	assert.Equal(t, types.PlaybookThreadModeSameThread, cfg.Steps[0].ThreadMode)
	assert.Equal(t, types.PlaybookApprovalModeAsk, cfg.Steps[0].ApprovalMode)
	assert.Equal(t, "customer", cfg.Sending.Window.Timezone)
	assert.NotNil(t, cfg.Conditions)
	assert.Equal(t, types.PlaybookApprovalModeAsk, cfg.ReplyConfig.Intents.PromiseToPay)
	assert.True(t, cfg.ReplyConfig.PauseOnBankMatch)
}

func TestParseConfigKeepsUnsetNestedDefaults(t *testing.T) {
	cfg, err := ParseConfig(json.RawMessage(`{` + minimalSteps + `,"promise_config":{"max_promises":3,"additional_promise_approval":"auto"}}`))
	require.NoError(t, err)

	assert.Equal(t, 3, cfg.PromiseConfig.MaxPromises)
	assert.Equal(t, types.PlaybookApprovalModeAuto, cfg.PromiseConfig.AdditionalPromiseApproval)
	assert.Equal(t, 1, cfg.PromiseConfig.GraceDays)
	assert.Equal(t, 30, cfg.PromiseConfig.MaxPromiseHorizonDays)
}

func TestParseConfigERDExample(t *testing.T) {
	raw := `{
	 "conditions": [{"field": "invoice.amount_due", "op": "gt", "value": "10000", "currency": "USD"}],
	 "steps": [
	  {"step_id": "s1", "name": "Friendly reminder", "wait_days": 3, "action": "send_email", "tone": "friendly", "template_id": "tpl_friendly", "sender_id": null, "thread_mode": "same_thread", "approval_mode": "ask"},
	  {"step_id": "s2", "name": "Firm reminder", "wait_days": 7, "action": "send_email", "tone": "firm", "template_id": "tpl_firm", "approval_mode": "auto"},
	  {"step_id": "s3", "name": "Final notice", "wait_days": 10, "action": "send_email", "tone": "final", "template_id": "tpl_final", "sender_id": "esnd_head_of_finance", "approval_mode": "ask"},
	  {"step_id": "s4", "name": "Pause services", "wait_days": 20, "action": "pause_services", "approval_mode": "ask"}
	 ],
	 "promise_config": {"grace_days": 1, "follow_up_approval": "ask", "max_promises": 2, "additional_promise_approval": "ask", "max_promise_horizon_days": 30},
	 "reply_config": {"pause_on_reply": true, "out_of_office": "delay"},
	 "sending": {"business_days_only": true, "window": {"start": "09:00", "end": "17:00", "timezone": "customer"}, "one_touch_per_day": true},
	 "stop": {"after_days_overdue": 45, "then": "hand_off_to_owner"}
	}`
	cfg, err := ParseConfig(json.RawMessage(raw))
	require.NoError(t, err)

	assert.Len(t, cfg.Steps, 4)
	assert.Equal(t, "usd", cfg.Conditions[0].Currency)
	assert.Equal(t, "esnd_head_of_finance", lo.FromPtr(cfg.Steps[2].SenderID))
	assert.Nil(t, cfg.Steps[0].SenderID)
	assert.Equal(t, types.PlaybookStepActionPauseServices, cfg.Steps[3].Action)
}

func TestParseConfigRejects(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"max promises zero", `{` + minimalSteps + `,"promise_config":{"max_promises":0}}`, "config.promise_config.max_promises"},
		{"bad additional approval", `{` + minimalSteps + `,"promise_config":{"additional_promise_approval":"maybe"}}`, "config.promise_config.additional_promise_approval"},
		{"no steps", `{"steps":[]}`, "config.steps"},
		{"unknown field", `{` + minimalSteps + `,"colour":"red"}`, "config.colour"},
		{"wrong type", `{` + minimalSteps + `,"promise_config":{"max_promises":"two"}}`, "config.promise_config.max_promises"},
		{"email without tone", `{"steps":[{"name":"x","wait_days":1,"action":"send_email"}]}`, "config.steps[0].tone"},
		{"duplicate step id", `{"steps":[{"step_id":"a","name":"x","action":"send_email","tone":"firm"},{"step_id":"a","name":"y","action":"send_email","tone":"firm"}]}`, "config.steps[1].step_id"},
		{"email with unknown tone", `{"steps":[{"name":"x","wait_days":1,"action":"send_email","tone":"loud"}]}`, "config.steps[0].tone"},
		{"email with unknown thread mode", `{"steps":[{"name":"x","action":"send_email","tone":"firm","thread_mode":"reply_all"}]}`, "config.steps[0].thread_mode"},
		{"pause with unknown approval", `{"steps":[{"name":"x","action":"pause_services","approval_mode":"later"}]}`, "config.steps[0].approval_mode"},
		{"negative wait", `{"steps":[{"name":"x","wait_days":-1,"action":"send_email","tone":"firm"}]}`, "config.steps[0].wait_days"},
		{"amount without currency", `{` + minimalSteps + `,"conditions":[{"field":"invoice.amount_due","op":"gt","value":"5"}]}`, "config.conditions[0].currency"},
		{"amount not a number", `{` + minimalSteps + `,"conditions":[{"field":"invoice.amount_due","op":"gt","value":"lots","currency":"usd"}]}`, "config.conditions[0].value"},
		{"unknown field name", `{` + minimalSteps + `,"conditions":[{"field":"invoice.colour","op":"eq","value":"red"}]}`, "config.conditions[0].field"},
		{"op not allowed for tags", `{` + minimalSteps + `,"conditions":[{"field":"customer.tags","op":"gt","value":"vip"}]}`, "config.conditions[0].op"},
		{"window end before start", `{` + minimalSteps + `,"sending":{"window":{"start":"17:00","end":"09:00","timezone":"UTC"}}}`, "config.sending.window.end"},
		{"unknown intent", `{` + minimalSteps + `,"reply_config":{"intents":{"refund":"auto"}}}`, "config.reply_config.intents.refund"},
		{"bad intent approval", `{` + minimalSteps + `,"reply_config":{"intents":{"dispute":"never"}}}`, "config.reply_config.intents.dispute"},
		{"bad timezone", `{` + minimalSteps + `,"sending":{"window":{"start":"09:00","end":"17:00","timezone":"Mars/Base"}}}`, "config.sending.window.timezone"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseConfig(json.RawMessage(tt.raw))
			require.Error(t, err)
			assert.True(t, ierr.IsValidation(err))
			assert.Contains(t, fieldPaths(t, err), tt.want)
		})
	}
}

func TestParseConfigAcceptsNumericConditionValueAndMetadata(t *testing.T) {
	cfg, err := ParseConfig(json.RawMessage(`{` + minimalSteps + `,"conditions":[
		{"field":"invoice.amount_due","op":"gte","value":10000,"currency":"usd"},
		{"field":"customer.metadata.segment","op":"eq","value":"enterprise"},
		{"field":"customer.tags","op":"contains","value":"vip"}]}`))
	require.NoError(t, err)
	assert.Equal(t, ConditionValue("10000"), cfg.Conditions[0].Value)
}

func TestParseConfigDropsUnsureIntent(t *testing.T) {
	cfg, err := ParseConfig(json.RawMessage(`{` + minimalSteps + `,"reply_config":{"intents":{"unsure":"auto","dispute":"auto"}}}`))
	require.NoError(t, err)
	assert.Equal(t, types.PlaybookApprovalModeAuto, cfg.ReplyConfig.Intents.Dispute)
	assert.Equal(t, types.PlaybookApprovalModeAsk, cfg.ReplyConfig.Intents.Question)
	out, err := json.Marshal(cfg.ReplyConfig.Intents)
	require.NoError(t, err)
	assert.NotContains(t, string(out), "unsure")
}

func TestCatchAllConfigIsValid(t *testing.T) {
	cfg := CatchAllConfig()
	require.NoError(t, cfg.Validate())
	assert.Empty(t, cfg.Conditions)
	assert.Len(t, cfg.Steps, 3)
}

func TestStep_CatalogAction(t *testing.T) {
	assert.Equal(t, "send_dunning_email", Step{Action: types.PlaybookStepActionSendEmail}.CatalogAction())
	assert.Equal(t, "pause_services", Step{Action: types.PlaybookStepActionPauseServices}.CatalogAction())
	assert.Empty(t, Step{Action: "call"}.CatalogAction())
}
