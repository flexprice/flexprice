package actions

import (
	"github.com/flexprice/flexprice/internal/types"
)

// Dunning actions are the steps of a Dunning Playbook. They are in the catalog so the Playbook builder can read their
// input schemas, but only Playbooks run them: DunningWorkflow executes them, and a general workflow can't use them.
const (
	ActionSendDunningEmail = "send_dunning_email"
	ActionPauseServices    = "pause_services"
)

// DunningActionByStepAction maps a Playbook step's stored action to its catalog action.
var DunningActionByStepAction = map[types.PlaybookStepAction]string{
	types.PlaybookStepActionSendEmail:     ActionSendDunningEmail,
	types.PlaybookStepActionPauseServices: ActionPauseServices,
}

// StepActionByDunningAction maps a dunning catalog action back to the step action a Playbook config stores.
var StepActionByDunningAction = map[string]types.PlaybookStepAction{
	ActionSendDunningEmail: types.PlaybookStepActionSendEmail,
	ActionPauseServices:    types.PlaybookStepActionPauseServices,
}

func dunningActions() []*Action {
	return []*Action{
		{
			Name:         ActionSendDunningEmail,
			Kind:         types.WorkflowActionKindAction,
			Category:     types.WorkflowActionCategoryDunning,
			Title:        "Send email",
			Description:  "Emails the customer a reminder about the overdue invoice.",
			ActivityName: "DunningQueueSendActivity",
			StartToClose: defaultStartToClose,
			Retry:        defaultRetry,
			Entities:     []types.Entity{types.EntityInvoice},
			input:        func() any { return &SendDunningEmailInput{} },
			output:       func() any { return &SendDunningEmailOutput{} },
		},
		{
			Name:         ActionPauseServices,
			Kind:         types.WorkflowActionKindAction,
			Category:     types.WorkflowActionCategoryDunning,
			Title:        "Pause services",
			Description:  "Pauses the customer's subscriptions until the invoice is paid.",
			ActivityName: "DunningPauseServicesActivity",
			StartToClose: defaultStartToClose,
			Retry:        defaultRetry,
			Entities:     []types.Entity{types.EntitySubscription},
			input:        func() any { return &PauseServicesInput{} },
			output:       func() any { return &PauseServicesOutput{} },
		},
	}
}

type SendDunningEmailInput struct {
	Tone         types.ReminderTone         `json:"tone" validate:"required" jsonschema:"title=Tone,enum=friendly,enum=firm,enum=final,description=How firm the wording is"`
	TemplateID   string                     `json:"template_id,omitempty" jsonschema:"title=Template,description=Email template; defaults to the tone's template"`
	SenderID     string                     `json:"sender_id,omitempty" jsonschema:"title=Sender,description=Email sender; defaults to the Playbook's sender"`
	ThreadMode   types.PlaybookThreadMode   `json:"thread_mode" validate:"required" jsonschema:"title=Thread,enum=same_thread,enum=new_thread,default=same_thread,description=Reply in the invoice's email thread or start a new one"`
	ApprovalMode types.PlaybookApprovalMode `json:"approval_mode" validate:"required" jsonschema:"title=Approval,enum=ask,enum=auto,default=ask,description=Ask a person to approve the email first or send it on its own"`
}

func (in *SendDunningEmailInput) Validate() error {
	fieldErrors := validateStruct(in)
	fieldErrors = checkEnum(fieldErrors, "tone", in.Tone, []types.ReminderTone{types.ReminderToneFriendly, types.ReminderToneFirm, types.ReminderToneFinal})
	fieldErrors = checkEnum(fieldErrors, "thread_mode", in.ThreadMode, types.PlaybookThreadModeValues)
	fieldErrors = checkEnum(fieldErrors, "approval_mode", in.ApprovalMode, types.PlaybookApprovalModeValues)
	return fieldErrors.Err()
}

type SendDunningEmailOutput struct {
	EmailID string `json:"email_id" jsonschema:"title=Email id"`
}

type PauseServicesInput struct {
	ApprovalMode types.PlaybookApprovalMode `json:"approval_mode" validate:"required" jsonschema:"title=Approval,enum=ask,enum=auto,default=ask,description=Ask a person to approve the pause first or pause on its own"`
}

func (in *PauseServicesInput) Validate() error {
	fieldErrors := validateStruct(in)
	fieldErrors = checkEnum(fieldErrors, "approval_mode", in.ApprovalMode, types.PlaybookApprovalModeValues)
	return fieldErrors.Err()
}

type PauseServicesOutput struct {
	Paused bool `json:"paused" jsonschema:"title=Paused"`
}
