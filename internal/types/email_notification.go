package types

import (
	"time"

	"github.com/samber/lo"
)

// EmailDeliveryStatus is where one sent email stands, from queued to its final outcome.
type EmailDeliveryStatus string

const (
	EmailDeliveryStatusQueued          EmailDeliveryStatus = "queued"
	EmailDeliveryStatusSent            EmailDeliveryStatus = "sent"
	EmailDeliveryStatusDeliveryDelayed EmailDeliveryStatus = "delivery_delayed"
	EmailDeliveryStatusDelivered       EmailDeliveryStatus = "delivered"
	EmailDeliveryStatusBounced         EmailDeliveryStatus = "bounced"
	EmailDeliveryStatusComplained      EmailDeliveryStatus = "complained"
	EmailDeliveryStatusFailed          EmailDeliveryStatus = "failed"
	EmailDeliveryStatusSuppressed      EmailDeliveryStatus = "suppressed"
	EmailDeliveryStatusSkipped         EmailDeliveryStatus = "skipped"
	// EmailDeliveryStatusReceived is a customer's email recorded in a dunning thread.
	EmailDeliveryStatusReceived EmailDeliveryStatus = "received"
)

func (s EmailDeliveryStatus) Validate() error {
	return validateEnum("delivery_status", s, []EmailDeliveryStatus{
		EmailDeliveryStatusQueued,
		EmailDeliveryStatusSent,
		EmailDeliveryStatusDeliveryDelayed,
		EmailDeliveryStatusDelivered,
		EmailDeliveryStatusBounced,
		EmailDeliveryStatusComplained,
		EmailDeliveryStatusFailed,
		EmailDeliveryStatusSuppressed,
		EmailDeliveryStatusSkipped,
		EmailDeliveryStatusReceived,
	})
}

// emailDeliveryProgress orders the statuses an email moves through on its way to the inbox.
var emailDeliveryProgress = []EmailDeliveryStatus{
	EmailDeliveryStatusQueued,
	EmailDeliveryStatusSent,
	EmailDeliveryStatusDeliveryDelayed,
	EmailDeliveryStatusDelivered,
	EmailDeliveryStatusComplained,
}

// IsFinal reports a status that never changes again.
func (s EmailDeliveryStatus) IsFinal() bool {
	return s == EmailDeliveryStatusBounced || s == EmailDeliveryStatusFailed ||
		s == EmailDeliveryStatusSuppressed || s == EmailDeliveryStatusSkipped || s == EmailDeliveryStatusReceived
}

// CanMoveTo reports whether next may replace s: statuses only move forward, any non-final status
// may end as bounced, failed or suppressed, and final statuses never change.
func (s EmailDeliveryStatus) CanMoveTo(next EmailDeliveryStatus) bool {
	if s.IsFinal() {
		return false
	}
	if next == EmailDeliveryStatusSkipped {
		return s == EmailDeliveryStatusQueued
	}
	if next.IsFinal() {
		return true
	}
	return lo.IndexOf(emailDeliveryProgress, next) > lo.IndexOf(emailDeliveryProgress, s)
}

// EmailTrigger says whether an email was sent automatically or by a user, or reached a dunning thread from outside
// Flexprice.
type EmailTrigger string

const (
	EmailTriggerAuto   EmailTrigger = "auto"
	EmailTriggerManual EmailTrigger = "manual"
	// EmailTriggerInbound is a customer's email received in a dunning thread.
	EmailTriggerInbound EmailTrigger = "inbound"
	// EmailTriggerExternal is an email the merchant sent from the connected mailbox itself.
	EmailTriggerExternal EmailTrigger = "external"
)

func (t EmailTrigger) Validate() error {
	return validateEnum("trigger", t, []EmailTrigger{EmailTriggerAuto, EmailTriggerManual, EmailTriggerInbound, EmailTriggerExternal})
}

// EmailTemplateKey names the template an email was rendered from.
type EmailTemplateKey string

const (
	EmailTemplateInvoiceFinalized       EmailTemplateKey = "invoice_finalized"
	EmailTemplateInvoicePaymentReminder EmailTemplateKey = "invoice_payment_reminder"
	EmailTemplateDunningReply           EmailTemplateKey = "dunning_reply"
	// EmailTemplateCustomerReply is a customer's email received in a dunning thread; it has no template.
	EmailTemplateCustomerReply EmailTemplateKey = "customer_reply"
	// EmailTemplateMailboxMessage is an email the merchant sent from the connected mailbox itself; it has no template.
	EmailTemplateMailboxMessage EmailTemplateKey = "mailbox_message"
)

func (k EmailTemplateKey) Validate() error {
	return validateEnum("template_key", k, []EmailTemplateKey{
		EmailTemplateInvoiceFinalized,
		EmailTemplateInvoicePaymentReminder,
		EmailTemplateDunningReply,
		EmailTemplateCustomerReply,
		EmailTemplateMailboxMessage,
	})
}

// EmailDirection says whether an email went to the customer or came from them.
type EmailDirection string

const (
	EmailDirectionOutbound EmailDirection = "outbound"
	EmailDirectionInbound  EmailDirection = "inbound"
)

func (d EmailDirection) Validate() error {
	return validateEnum("direction", d, []EmailDirection{EmailDirectionOutbound, EmailDirectionInbound})
}

// EmailProvider names the service that delivers an email.
type EmailProvider string

const (
	EmailProviderResend EmailProvider = "resend"
	EmailProviderLocal  EmailProvider = "local"
	EmailProviderNylas  EmailProvider = "nylas"
)

func (p EmailProvider) Validate() error {
	return validateEnum("provider", p, []EmailProvider{EmailProviderResend, EmailProviderLocal, EmailProviderNylas})
}

// EmailThreadStatus says whether a dunning thread's invoice is still owed; a closed thread still records new messages.
type EmailThreadStatus string

const (
	EmailThreadStatusOpen   EmailThreadStatus = "open"
	EmailThreadStatusClosed EmailThreadStatus = "closed"
)

func (s EmailThreadStatus) Validate() error {
	return validateEnum("thread_status", s, []EmailThreadStatus{EmailThreadStatusOpen, EmailThreadStatusClosed})
}

// EmailThreadFilter selects dunning threads, newest first by default. It is built by services only.
type EmailThreadFilter struct {
	*QueryFilter

	EntityType        SystemEntityType    `json:"-"`
	EntityIDs         []string            `json:"-"`
	ThreadIDs         []string            `json:"-"`
	ConnectionIDs     []string            `json:"-"`
	Provider          EmailProvider       `json:"-"`
	ProviderThreadIDs []string            `json:"-"`
	ThreadStatuses    []EmailThreadStatus `json:"-"`
	// AcrossTenants drops the tenant and environment scope, under the same rule as EmailLogFilter.AcrossTenants.
	AcrossTenants bool `json:"-"`
}

// NewEmailThreadFilter selects published threads without a limit.
func NewEmailThreadFilter() *EmailThreadFilter {
	return &EmailThreadFilter{QueryFilter: NewNoLimitQueryFilter()}
}

func (f *EmailThreadFilter) query() *QueryFilter {
	if f.QueryFilter == nil {
		return NewNoLimitQueryFilter()
	}
	return f.QueryFilter
}

// GetLimit implements BaseFilter interface
func (f *EmailThreadFilter) GetLimit() int { return f.query().GetLimit() }

// GetOffset implements BaseFilter interface
func (f *EmailThreadFilter) GetOffset() int { return f.query().GetOffset() }

// GetSort implements BaseFilter interface
func (f *EmailThreadFilter) GetSort() string { return f.query().GetSort() }

// GetOrder implements BaseFilter interface
func (f *EmailThreadFilter) GetOrder() string { return f.query().GetOrder() }

// GetStatus implements BaseFilter interface
func (f *EmailThreadFilter) GetStatus() string { return f.query().GetStatus() }

// GetExpand implements BaseFilter interface
func (f *EmailThreadFilter) GetExpand() Expand { return f.query().GetExpand() }

// IsUnlimited implements BaseFilter interface
func (f *EmailThreadFilter) IsUnlimited() bool { return f.query().IsUnlimited() }

// Validate implements BaseFilter interface
func (f *EmailThreadFilter) Validate() error { return f.query().Validate() }

// EmailLogFilter selects email logs, newest first by default.
type EmailLogFilter struct {
	*QueryFilter
	*TimeRangeFilter

	EntityType       SystemEntityType      `json:"entity_type,omitempty" form:"entity_type" validate:"omitempty"`
	EntityIDs        []string              `json:"entity_ids,omitempty" form:"entity_ids" validate:"omitempty"`
	CustomerIDs      []string              `json:"customer_ids,omitempty" form:"customer_ids" validate:"omitempty"`
	DeliveryStatuses []EmailDeliveryStatus `json:"delivery_statuses,omitempty" form:"delivery_statuses" validate:"omitempty"`
	Triggers         []EmailTrigger        `json:"triggers,omitempty" form:"triggers" validate:"omitempty"`
	// Direction selects emails sent to customers (outbound, the default) or received from them (inbound).
	Direction EmailDirection `json:"direction,omitempty" form:"direction" validate:"omitempty"`

	// The fields below are set by services only; requests never bind them.

	// AllDirections drops the direction rule, as reading a conversation's messages needs.
	AllDirections bool `json:"-" form:"-"`
	// AnyStatus returns archived emails too, not only published ones.
	AnyStatus          bool               `json:"-" form:"-"`
	EmailThreadIDs     []string           `json:"-" form:"-"`
	ConnectionIDs      []string           `json:"-" form:"-"`
	TemplateKeys       []EmailTemplateKey `json:"-" form:"-"`
	Provider           EmailProvider      `json:"-" form:"-"`
	ProviderMessageIDs []string           `json:"-" form:"-"`
	// SentOnly keeps emails that were sent or received (sent_at set).
	SentOnly bool `json:"-" form:"-"`
	// HasPendingProviderThread keeps emails with a pending provider thread; PendingProviderThreadIDs, those with one
	// of these.
	HasPendingProviderThread bool     `json:"-" form:"-"`
	PendingProviderThreadIDs []string `json:"-" form:"-"`
	// MetadataTrue keeps emails whose metadata sets every key to "true"; MetadataNotTrue, those setting none of them.
	MetadataTrue    []string `json:"-" form:"-"`
	MetadataNotTrue []string `json:"-" form:"-"`
	// SendUncertain, when set, keeps emails marked as possibly sent (true) or not so marked (false).
	SendUncertain *bool `json:"-" form:"-"`
	// RetryWaitingAt keeps emails whose next attempt is after this time.
	RetryWaitingAt *time.Time `json:"-" form:"-"`
	// ExcludeConnectionIDs leaves out emails of these connections; emails without one are kept.
	ExcludeConnectionIDs []string `json:"-" form:"-"`
	// AcrossTenants drops the tenant and environment scope. It is the cross-tenant exception of the root AGENTS.md:
	// only maintenance sweeps and provider notification matching set it, and they scope each follow-up to the row's
	// own tenant and environment.
	AcrossTenants bool `json:"-" form:"-"`
}

func NewEmailLogFilter() *EmailLogFilter {
	return &EmailLogFilter{QueryFilter: NewDefaultQueryFilter()}
}

func (f *EmailLogFilter) Validate() error {
	if f.QueryFilter != nil {
		if err := f.QueryFilter.Validate(); err != nil {
			return err
		}
	}
	if f.TimeRangeFilter != nil {
		if err := f.TimeRangeFilter.Validate(); err != nil {
			return err
		}
	}
	for _, s := range f.DeliveryStatuses {
		if err := s.Validate(); err != nil {
			return err
		}
	}
	for _, t := range f.Triggers {
		if err := t.Validate(); err != nil {
			return err
		}
	}
	if f.Direction != "" {
		return f.Direction.Validate()
	}
	return nil
}

// GetDirection is the direction the filter selects; outbound when unset, so a customer's replies stay out of the
// email history unless asked for.
func (f *EmailLogFilter) GetDirection() EmailDirection {
	if f.Direction == "" {
		return EmailDirectionOutbound
	}
	return f.Direction
}

// GetLimit implements BaseFilter interface
func (f *EmailLogFilter) GetLimit() int {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetLimit()
	}
	return f.QueryFilter.GetLimit()
}

// GetOffset implements BaseFilter interface
func (f *EmailLogFilter) GetOffset() int {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetOffset()
	}
	return f.QueryFilter.GetOffset()
}

// GetSort implements BaseFilter interface
func (f *EmailLogFilter) GetSort() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetSort()
	}
	return f.QueryFilter.GetSort()
}

// GetOrder implements BaseFilter interface
func (f *EmailLogFilter) GetOrder() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetOrder()
	}
	return f.QueryFilter.GetOrder()
}

// GetStatus implements BaseFilter interface
func (f *EmailLogFilter) GetStatus() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetStatus()
	}
	return f.QueryFilter.GetStatus()
}

// GetExpand implements BaseFilter interface
func (f *EmailLogFilter) GetExpand() Expand {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetExpand()
	}
	return f.QueryFilter.GetExpand()
}

// IsUnlimited implements BaseFilter interface
func (f *EmailLogFilter) IsUnlimited() bool {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().IsUnlimited()
	}
	return f.QueryFilter.IsUnlimited()
}
