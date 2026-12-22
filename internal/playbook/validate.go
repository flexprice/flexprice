package playbook

import (
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

var stringType = reflect.TypeOf("")

// Condition fields an invoice can be matched on.
const (
	FieldInvoiceAmountDue         = "invoice.amount_due"
	FieldInvoiceCurrency          = "invoice.currency"
	FieldInvoicePaymentMethodType = "invoice.payment_method_type"
	FieldCustomerTags             = "customer.tags"
	FieldCustomerBillingEntityID  = "customer.billing_entity_id"
	FieldCustomerMetadataPrefix   = "customer.metadata."
)

const (
	maxSteps      = 20
	maxConditions = 20
	maxWaitDays   = 365
)

var (
	stepIDPattern      = regexp.MustCompile(`^[a-z0-9_]{1,32}$`)
	metadataKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)
	compareOps         = []types.PlaybookConditionOp{
		types.PlaybookConditionOpEq, types.PlaybookConditionOpNeq,
		types.PlaybookConditionOpGt, types.PlaybookConditionOpGte,
		types.PlaybookConditionOpLt, types.PlaybookConditionOpLte,
	}
	equalityOps = []types.PlaybookConditionOp{types.PlaybookConditionOpEq, types.PlaybookConditionOpNeq}
	containsOps = []types.PlaybookConditionOp{types.PlaybookConditionOpContains, types.PlaybookConditionOpNotContains}
)

// fieldOps is the ops each condition field accepts; customer.metadata.<key> uses equalityOps.
var fieldOps = map[string][]types.PlaybookConditionOp{
	FieldInvoiceAmountDue:         compareOps,
	FieldInvoiceCurrency:          equalityOps,
	FieldInvoicePaymentMethodType: equalityOps,
	FieldCustomerTags:             containsOps,
	FieldCustomerBillingEntityID:  equalityOps,
}

// Validate checks every setting and returns all invalid fields as ierr.FieldErrors under "config".
func (c Config) Validate() error {
	var errs ierr.FieldErrors
	add := func(path, reason string) { errs = append(errs, ierr.NewFieldError("config."+path, reason)) }

	if len(c.Conditions) > maxConditions {
		add("conditions", fmt.Sprintf("must have at most %d conditions.", maxConditions))
	}
	for i, cond := range c.Conditions {
		validateCondition(cond, fmt.Sprintf("conditions[%d]", i), add)
	}

	switch {
	case len(c.Steps) == 0:
		add("steps", "must have at least one step.")
	case len(c.Steps) > maxSteps:
		add("steps", fmt.Sprintf("must have at most %d steps.", maxSteps))
	}
	seen := map[string]bool{}
	for i, s := range c.Steps {
		path := fmt.Sprintf("steps[%d]", i)
		if seen[s.StepID] {
			add(path+".step_id", "must be unique.")
		}
		seen[s.StepID] = true
		validateStep(s, path, add)
	}

	validatePromiseConfig(c.PromiseConfig, add)
	if c.ReplyConfig.OutOfOffice.Validate() != nil {
		add("reply_config.out_of_office", "must be delay or ignore.")
	}
	intents := map[string]types.PlaybookApprovalMode{
		"promise_to_pay": c.ReplyConfig.Intents.PromiseToPay,
		"says_paid":      c.ReplyConfig.Intents.SaysPaid,
		"dispute":        c.ReplyConfig.Intents.Dispute,
		"question":       c.ReplyConfig.Intents.Question,
		"contact_change": c.ReplyConfig.Intents.ContactChange,
	}
	for _, name := range []string{"promise_to_pay", "says_paid", "dispute", "question", "contact_change"} {
		if intents[name].Validate() != nil {
			add("reply_config.intents."+name, "must be ask or auto.")
		}
	}
	validateSending(c.Sending, add)
	if c.Stop.AfterDaysOverdue < 0 {
		add("stop.after_days_overdue", "must be 0 or more.")
	}
	if c.Stop.Then.Validate() != nil {
		add("stop.then", "must be hand_off_to_owner or stop.")
	}

	return errs.Err()
}

func validateCondition(c Condition, path string, add func(string, string)) {
	ops, ok := fieldOps[c.Field]
	if key, isMetadata := strings.CutPrefix(c.Field, FieldCustomerMetadataPrefix); isMetadata {
		ops, ok = equalityOps, metadataKeyPattern.MatchString(key)
	}
	if !ok {
		add(path+".field", "must be invoice.amount_due, invoice.currency, invoice.payment_method_type, customer.tags, customer.billing_entity_id or customer.metadata.<key>.")
		return
	}
	if !lo.Contains(ops, c.Op) {
		add(path+".op", fmt.Sprintf("must be one of %s for %s.", joinOps(ops), c.Field))
	}
	if strings.TrimSpace(string(c.Value)) == "" {
		add(path+".value", "is required.")
		return
	}

	switch c.Field {
	case FieldInvoiceAmountDue:
		if d, err := decimal.NewFromString(string(c.Value)); err != nil || d.IsNegative() {
			add(path+".value", "must be an amount of 0 or more.")
		}
		if !isCurrency(c.Currency) {
			add(path+".currency", "must be a three-letter currency code.")
		}
	case FieldInvoiceCurrency:
		if !isCurrency(string(c.Value)) {
			add(path+".value", "must be a three-letter currency code.")
		}
	}
	if c.Field != FieldInvoiceAmountDue && c.Currency != "" {
		add(path+".currency", "is only used with invoice.amount_due.")
	}
}

// ReservedStepID is the run summary's key among the step results of a run's workflow_runs output.
const ReservedStepID = "dunning"

func validateStep(s Step, path string, add func(string, string)) {
	if !stepIDPattern.MatchString(s.StepID) {
		add(path+".step_id", "must be 1-32 lowercase letters, digits or underscores.")
	}
	if s.StepID == ReservedStepID {
		add(path+".step_id", "is reserved for the run summary.")
	}
	if strings.TrimSpace(s.Name) == "" || len(s.Name) > 255 {
		add(path+".name", "is required and must be at most 255 characters.")
	}
	if s.WaitDays < 0 || s.WaitDays > maxWaitDays {
		add(path+".wait_days", fmt.Sprintf("must be from 0 to %d.", maxWaitDays))
	}
	if s.Action.Validate() != nil {
		add(path+".action", "must be send_email or pause_services.")
	}
	if s.Action == types.PlaybookStepActionSendEmail {
		// The email's fields are the send_dunning_email catalog action's input.
		validateCatalogInput(s, path, add)
		return
	}
	if s.Action == types.PlaybookStepActionPauseServices {
		validateCatalogInput(s, path, add)
	} else if s.ApprovalMode.Validate() != nil {
		add(path+".approval_mode", "must be ask or auto.")
	}
	// pause_services takes neither a tone nor a thread mode, so a pause step's are checked here.
	if s.Tone != "" && !s.Tone.Valid() {
		add(path+".tone", "must be friendly, firm or final.")
	}
	if s.ThreadMode.Validate() != nil {
		add(path+".thread_mode", "must be same_thread or new_thread.")
	}
}

func validatePromiseConfig(p PromiseConfig, add func(string, string)) {
	if p.GraceDays < 0 || p.GraceDays > maxWaitDays {
		add("promise_config.grace_days", fmt.Sprintf("must be from 0 to %d.", maxWaitDays))
	}
	if p.FollowUpApproval.Validate() != nil {
		add("promise_config.follow_up_approval", "must be ask or auto.")
	}
	if p.MaxPromises < 1 {
		add("promise_config.max_promises", "must be at least 1.")
	}
	if p.AdditionalPromiseApproval.Validate() != nil {
		add("promise_config.additional_promise_approval", "must be ask or auto.")
	}
	if p.MaxPromiseHorizonDays < 1 || p.MaxPromiseHorizonDays > maxWaitDays {
		add("promise_config.max_promise_horizon_days", fmt.Sprintf("must be from 1 to %d.", maxWaitDays))
	}
}

func validateSending(s Sending, add func(string, string)) {
	start, startErr := parseClock(s.Window.Start)
	end, endErr := parseClock(s.Window.End)
	if startErr != nil {
		add("sending.window.start", "must be a time of day as HH:MM.")
	}
	if endErr != nil {
		add("sending.window.end", "must be a time of day as HH:MM.")
	}
	if startErr == nil && endErr == nil && end <= start {
		add("sending.window.end", "must be after the window start.")
	}
	if s.Window.Timezone != types.PlaybookSendWindowCustomerTimezone && (s.Window.Timezone == "" || types.ValidateTimezone(s.Window.Timezone) != nil) {
		add("sending.window.timezone", "must be customer or an IANA time zone such as Europe/London.")
	}
}

// parseClock reads HH:MM as the time since midnight.
func parseClock(s string) (time.Duration, error) {
	t, err := time.Parse("15:04", s)
	if err != nil {
		return 0, err
	}
	return time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute, nil
}

func isCurrency(s string) bool {
	return len(s) == 3 && strings.Trim(strings.ToLower(s), "abcdefghijklmnopqrstuvwxyz") == ""
}

func joinOps(ops []types.PlaybookConditionOp) string {
	return strings.Join(lo.Map(ops, func(o types.PlaybookConditionOp, _ int) string { return string(o) }), ", ")
}
