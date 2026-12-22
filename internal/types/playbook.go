package types

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/samber/lo"
)

// PlaybookConditionOp compares a Playbook condition field with its value.
type PlaybookConditionOp string

const (
	PlaybookConditionOpEq          PlaybookConditionOp = "eq"
	PlaybookConditionOpNeq         PlaybookConditionOp = "neq"
	PlaybookConditionOpGt          PlaybookConditionOp = "gt"
	PlaybookConditionOpGte         PlaybookConditionOp = "gte"
	PlaybookConditionOpLt          PlaybookConditionOp = "lt"
	PlaybookConditionOpLte         PlaybookConditionOp = "lte"
	PlaybookConditionOpContains    PlaybookConditionOp = "contains"
	PlaybookConditionOpNotContains PlaybookConditionOp = "not_contains"
)

// PlaybookCompareOps are the ops of an ordered field such as an amount.
var PlaybookCompareOps = []PlaybookConditionOp{
	PlaybookConditionOpEq, PlaybookConditionOpNeq,
	PlaybookConditionOpGt, PlaybookConditionOpGte,
	PlaybookConditionOpLt, PlaybookConditionOpLte,
}

// PlaybookEqualityOps are the ops of a field matched by value.
var PlaybookEqualityOps = []PlaybookConditionOp{PlaybookConditionOpEq, PlaybookConditionOpNeq}

// PlaybookContainsOps are the ops of a list field such as tags.
var PlaybookContainsOps = []PlaybookConditionOp{PlaybookConditionOpContains, PlaybookConditionOpNotContains}

var PlaybookConditionOpValues = []PlaybookConditionOp{
	PlaybookConditionOpEq,
	PlaybookConditionOpNeq,
	PlaybookConditionOpGt,
	PlaybookConditionOpGte,
	PlaybookConditionOpLt,
	PlaybookConditionOpLte,
	PlaybookConditionOpContains,
	PlaybookConditionOpNotContains,
}

func (o PlaybookConditionOp) Validate() error {
	return validatePlaybookEnum(o, PlaybookConditionOpValues, "condition op", "eq, neq, gt, gte, lt, lte, contains or not_contains")
}

// PlaybookStepAction is what a Playbook step does when it is due.
type PlaybookStepAction string

const (
	PlaybookStepActionSendEmail     PlaybookStepAction = "send_email"
	PlaybookStepActionPauseServices PlaybookStepAction = "pause_services"
)

var PlaybookStepActionValues = []PlaybookStepAction{PlaybookStepActionSendEmail, PlaybookStepActionPauseServices}

func (a PlaybookStepAction) Validate() error {
	return validatePlaybookEnum(a, PlaybookStepActionValues, "step action", "send_email or pause_services")
}

// PlaybookThreadMode is whether a step's email replies in the invoice's thread or starts a new one.
type PlaybookThreadMode string

const (
	PlaybookThreadModeSameThread PlaybookThreadMode = "same_thread"
	PlaybookThreadModeNewThread  PlaybookThreadMode = "new_thread"
)

var PlaybookThreadModeValues = []PlaybookThreadMode{PlaybookThreadModeSameThread, PlaybookThreadModeNewThread}

func (m PlaybookThreadMode) Validate() error {
	return validatePlaybookEnum(m, PlaybookThreadModeValues, "thread mode", "same_thread or new_thread")
}

// PlaybookApprovalMode is whether a person approves an action first (ask) or it happens on its own (auto).
type PlaybookApprovalMode string

const (
	PlaybookApprovalModeAsk  PlaybookApprovalMode = "ask"
	PlaybookApprovalModeAuto PlaybookApprovalMode = "auto"
)

var PlaybookApprovalModeValues = []PlaybookApprovalMode{PlaybookApprovalModeAsk, PlaybookApprovalModeAuto}

func (m PlaybookApprovalMode) Validate() error {
	return validatePlaybookEnum(m, PlaybookApprovalModeValues, "approval mode", "ask or auto")
}

// PlaybookOutOfOfficeMode is how an out-of-office reply affects the sequence.
type PlaybookOutOfOfficeMode string

const (
	// PlaybookOutOfOfficeDelay moves the next step to the stated return date.
	PlaybookOutOfOfficeDelay  PlaybookOutOfOfficeMode = "delay"
	PlaybookOutOfOfficeIgnore PlaybookOutOfOfficeMode = "ignore"
)

var PlaybookOutOfOfficeModeValues = []PlaybookOutOfOfficeMode{PlaybookOutOfOfficeDelay, PlaybookOutOfOfficeIgnore}

func (m PlaybookOutOfOfficeMode) Validate() error {
	return validatePlaybookEnum(m, PlaybookOutOfOfficeModeValues, "out of office mode", "delay or ignore")
}

// PlaybookStopAction is what happens when an invoice stays unpaid past the Playbook's stop age.
type PlaybookStopAction string

const (
	PlaybookStopActionHandOffToOwner PlaybookStopAction = "hand_off_to_owner"
	PlaybookStopActionStop           PlaybookStopAction = "stop"
)

var PlaybookStopActionValues = []PlaybookStopAction{PlaybookStopActionHandOffToOwner, PlaybookStopActionStop}

func (a PlaybookStopAction) Validate() error {
	return validatePlaybookEnum(a, PlaybookStopActionValues, "stop action", "hand_off_to_owner or stop")
}

// PlaybookSendWindowCustomerTimezone sends in each customer's own time zone.
const PlaybookSendWindowCustomerTimezone = "customer"

func validatePlaybookEnum[T ~string](v T, values []T, name, allowed string) error {
	if lo.Contains(values, v) {
		return nil
	}
	return ierr.NewErrorf("invalid %s %q", name, v).
		WithHintf("The %s must be %s.", name, allowed).
		Mark(ierr.ErrValidation)
}
