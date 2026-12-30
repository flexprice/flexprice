// Package playbook holds the pure rules of Dunning Playbooks: the saved config, which Playbook an overdue
// invoice matches, and what a run does next. The live DunningWorkflow and the Preview API share these functions.
package playbook

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

// SchemaVersion is stored on each Playbook version as workflow_definition_versions.schema_version.
const SchemaVersion = 1

// DefaultMaxPromises is how many payment promises pause reminders when a Playbook does not say.
const DefaultMaxPromises = 2

// MaxConfigBytes is the size limit of a Playbook config sent to be saved.
const MaxConfigBytes = 64 << 10

// Config is one Playbook version: which invoices it takes and the sequence it runs for them.
type Config struct {
	Conditions    []Condition   `json:"conditions"`
	Steps         []Step        `json:"steps"`
	PromiseConfig PromiseConfig `json:"promise_config"`
	ReplyConfig   ReplyConfig   `json:"reply_config"`
	Sending       Sending       `json:"sending"`
	Stop          Stop          `json:"stop"`
}

// Condition is one test an overdue invoice must pass for the Playbook to match; all conditions must pass.
type Condition struct {
	Field    string                    `json:"field"`
	Op       types.PlaybookConditionOp `json:"op"`
	Value    ConditionValue            `json:"value"`
	Currency string                    `json:"currency,omitempty"`
}

// ConditionValue is a condition's value; a JSON number is kept as its decimal text.
type ConditionValue string

func (v *ConditionValue) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		*v = ConditionValue(s)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(b, &n); err != nil {
		return &json.UnmarshalTypeError{
			Value: string(b),
			Type:  stringType,
		}
	}
	*v = ConditionValue(n.String())
	return nil
}

// UnmarshalJSON reads the intents the request names over the current ones. "unsure" is accepted and dropped:
// an unsure reply always asks.
func (r *ReplyIntents) UnmarshalJSON(b []byte) error {
	var m map[string]types.PlaybookApprovalMode
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	targets := map[string]*types.PlaybookApprovalMode{
		"promise_to_pay": &r.PromiseToPay,
		"says_paid":      &r.SaysPaid,
		"dispute":        &r.Dispute,
		"question":       &r.Question,
		"contact_change": &r.ContactChange,
	}
	for k, v := range m {
		if k == "unsure" {
			continue
		}
		target, ok := targets[k]
		if !ok {
			return ierr.FieldErrors{ierr.NewFieldError("config.reply_config.intents."+k, "is not a field of a Playbook config.")}
		}
		*target = v
	}
	return nil
}

// Step is one action of the sequence. Step 1 waits from overdue_at, later steps from the last send.
type Step struct {
	StepID       string                     `json:"step_id"`
	Name         string                     `json:"name"`
	WaitDays     int                        `json:"wait_days"`
	Action       types.PlaybookStepAction   `json:"action"`
	Tone         types.ReminderTone         `json:"tone,omitempty"`
	TemplateID   *string                    `json:"template_id,omitempty"`
	SenderID     *string                    `json:"sender_id,omitempty"`
	ThreadMode   types.PlaybookThreadMode   `json:"thread_mode"`
	ApprovalMode types.PlaybookApprovalMode `json:"approval_mode"`
}

// PromiseConfig is how payment promises hold the sequence.
type PromiseConfig struct {
	GraceDays                 int                        `json:"grace_days"`
	FollowUpApproval          types.PlaybookApprovalMode `json:"follow_up_approval"`
	MaxPromises               int                        `json:"max_promises"`
	AdditionalPromiseApproval types.PlaybookApprovalMode `json:"additional_promise_approval"`
	MaxPromiseHorizonDays     int                        `json:"max_promise_horizon_days"`
}

// ReplyConfig is how inbound replies affect the sequence.
type ReplyConfig struct {
	PauseOnReply     bool                          `json:"pause_on_reply"`
	OutOfOffice      types.PlaybookOutOfOfficeMode `json:"out_of_office"`
	Intents          ReplyIntents                  `json:"intents"`
	PauseOnBankMatch bool                          `json:"pause_on_bank_match"`
}

// ReplyIntents is, per understood reply intent, whether a person approves acting on it. Unsure replies always ask.
type ReplyIntents struct {
	PromiseToPay  types.PlaybookApprovalMode `json:"promise_to_pay"`
	SaysPaid      types.PlaybookApprovalMode `json:"says_paid"`
	Dispute       types.PlaybookApprovalMode `json:"dispute"`
	Question      types.PlaybookApprovalMode `json:"question"`
	ContactChange types.PlaybookApprovalMode `json:"contact_change"`
}

// Sending is when steps may go out.
type Sending struct {
	BusinessDaysOnly bool       `json:"business_days_only"`
	Window           SendWindow `json:"window"`
	OneTouchPerDay   bool       `json:"one_touch_per_day"`
}

// SendWindow is the local time of day steps go out, as HH:MM; Timezone is an IANA name or "customer".
type SendWindow struct {
	Start    string `json:"start"`
	End      string `json:"end"`
	Timezone string `json:"timezone"`
}

// Stop ends the sequence once an invoice is AfterDaysOverdue days overdue; 0 never stops.
type Stop struct {
	AfterDaysOverdue int                      `json:"after_days_overdue"`
	Then             types.PlaybookStopAction `json:"then"`
}

// DefaultConfig is the settings a Playbook gets for every field it leaves out.
func DefaultConfig() Config {
	return Config{
		Conditions: []Condition{},
		Steps:      []Step{},
		PromiseConfig: PromiseConfig{
			GraceDays:                 1,
			FollowUpApproval:          types.PlaybookApprovalModeAsk,
			MaxPromises:               DefaultMaxPromises,
			AdditionalPromiseApproval: types.PlaybookApprovalModeAsk,
			MaxPromiseHorizonDays:     30,
		},
		ReplyConfig: ReplyConfig{
			PauseOnReply: true,
			OutOfOffice:  types.PlaybookOutOfOfficeDelay,
			Intents: ReplyIntents{
				PromiseToPay:  types.PlaybookApprovalModeAsk,
				SaysPaid:      types.PlaybookApprovalModeAsk,
				Dispute:       types.PlaybookApprovalModeAsk,
				Question:      types.PlaybookApprovalModeAsk,
				ContactChange: types.PlaybookApprovalModeAsk,
			},
			PauseOnBankMatch: true,
		},
		Sending: Sending{
			BusinessDaysOnly: true,
			Window: SendWindow{
				Start:    "09:00",
				End:      "17:00",
				Timezone: types.PlaybookSendWindowCustomerTimezone,
			},
			OneTouchPerDay: true,
		},
		Stop: Stop{Then: types.PlaybookStopActionHandOffToOwner},
	}
}

// CatchAllName is the name of the locked catch-all every environment gets.
const CatchAllName = "Standard reminders"

// CatchAllConfig is the locked catch-all: no conditions, three reminders, each approved by a person,
// handed to the account owner after 45 days overdue.
func CatchAllConfig() Config {
	cfg := DefaultConfig()
	cfg.Steps = []Step{
		catchAllStep("s1", "Friendly reminder", 3, types.ReminderToneFriendly),
		catchAllStep("s2", "Firm reminder", 7, types.ReminderToneFirm),
		catchAllStep("s3", "Final notice", 10, types.ReminderToneFinal),
	}
	cfg.Stop.AfterDaysOverdue = 45
	return cfg
}

func catchAllStep(id, name string, wait int, tone types.ReminderTone) Step {
	return Step{
		StepID:       id,
		Name:         name,
		WaitDays:     wait,
		Action:       types.PlaybookStepActionSendEmail,
		Tone:         tone,
		ThreadMode:   types.PlaybookThreadModeSameThread,
		ApprovalMode: types.PlaybookApprovalModeAsk,
	}
}

// ParseConfig strictly decodes a Playbook config over the defaults, fills step defaults and validates it.
// Errors are ierr.FieldErrors under "config".
func ParseConfig(raw json.RawMessage) (Config, error) {
	if len(raw) > MaxConfigBytes {
		return Config{}, ierr.FieldErrors{ierr.NewFieldError("config", fmt.Sprintf("must be at most %d bytes.", MaxConfigBytes))}.Err()
	}

	cfg := DefaultConfig()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, ierr.FieldErrors{decodeFieldError(err)}.Err()
	}
	if dec.More() {
		return Config{}, ierr.FieldErrors{ierr.NewFieldError("config", "must be a single JSON object.")}.Err()
	}

	cfg.fillDefaults()
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// fillDefaults lowercases condition currencies, names unnamed steps s1, s2, ... and defaults thread and approval modes.
func (c *Config) fillDefaults() {
	if c.Conditions == nil {
		c.Conditions = []Condition{}
	}
	for i := range c.Conditions {
		cond := &c.Conditions[i]
		cond.Currency = strings.ToLower(cond.Currency)
		if cond.Field == FieldInvoiceCurrency {
			cond.Value = ConditionValue(strings.ToLower(string(cond.Value)))
		}
	}
	if c.Steps == nil {
		c.Steps = []Step{}
	}
	for i := range c.Steps {
		s := &c.Steps[i]
		if s.StepID == "" {
			s.StepID = fmt.Sprintf("s%d", i+1)
		}
		if s.ThreadMode == "" {
			s.ThreadMode = types.PlaybookThreadModeSameThread
		}
		if s.ApprovalMode == "" {
			s.ApprovalMode = types.PlaybookApprovalModeAsk
		}
	}
}

func decodeFieldError(err error) ierr.FieldError {
	var fieldErrs ierr.FieldErrors
	if ierr.As(err, &fieldErrs) && len(fieldErrs) > 0 {
		return fieldErrs[0]
	}

	var typeErr *json.UnmarshalTypeError
	if ierr.As(err, &typeErr) && typeErr.Field != "" {
		return ierr.NewFieldError("config."+typeErr.Field, fmt.Sprintf("must be %s.", jsonKind(typeErr.Type.Kind().String())))
	}
	if name, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
		return ierr.NewFieldError("config."+strings.Trim(name, `"`), "is not a field of a Playbook config.")
	}
	return ierr.NewFieldError("config", "must be a JSON object.")
}

func jsonKind(kind string) string {
	switch {
	case kind == "string":
		return "a string"
	case kind == "bool":
		return "true or false"
	case strings.HasPrefix(kind, "int"), strings.HasPrefix(kind, "float"):
		return "a number"
	case kind == "slice":
		return "an array"
	}
	return "an object"
}
