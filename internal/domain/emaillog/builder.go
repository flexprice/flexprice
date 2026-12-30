package emaillog

import (
	"time"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

type emailLogBuilder struct {
	e *EmailLog
}

// NewEmailLogBuilder starts from a copy of e (or an empty email log when e is nil).
func NewEmailLogBuilder(e *EmailLog) *emailLogBuilder {
	if e == nil {
		return &emailLogBuilder{e: &EmailLog{Metadata: types.Metadata{}}}
	}

	cp := *e
	cp.ToAddresses = append([]string(nil), e.ToAddresses...)
	cp.CCAddresses = append([]string(nil), e.CCAddresses...)
	cp.Metadata = lo.Assign(types.Metadata{}, e.Metadata)
	cp.Attachments = append([]string(nil), e.Attachments...)

	return &emailLogBuilder{e: &cp}
}

func (b *emailLogBuilder) WithProviderMessageID(v string) *emailLogBuilder {
	b.e.ProviderMessageID = lo.ToPtr(v)
	return b
}

func (b *emailLogBuilder) WithDeliveryStatus(v types.EmailDeliveryStatus) *emailLogBuilder {
	b.e.DeliveryStatus = v
	return b
}

func (b *emailLogBuilder) WithStatusReason(v string) *emailLogBuilder {
	b.e.StatusReason = lo.ToPtr(v)
	return b
}

// WithoutStatusReason clears the reason, for an email that turned out to be sent.
func (b *emailLogBuilder) WithoutStatusReason() *emailLogBuilder {
	b.e.StatusReason = nil
	return b
}

func (b *emailLogBuilder) WithSentAt(v time.Time) *emailLogBuilder {
	b.e.SentAt = lo.ToPtr(v)
	return b
}

func (b *emailLogBuilder) WithDeliveredAt(v time.Time) *emailLogBuilder {
	b.e.DeliveredAt = lo.ToPtr(v)
	return b
}

func (b *emailLogBuilder) WithMetadata(key, value string) *emailLogBuilder {
	b.e.Metadata[key] = value
	return b
}

// WithThread places a sent email in its dunning thread.
func (b *emailLogBuilder) WithThread(threadID string) *emailLogBuilder {
	b.e.EmailThreadID = lo.ToPtr(threadID)
	return b
}

// WithThreadMessage records what the email's dunning thread shows of it.
func (b *emailLogBuilder) WithThreadMessage(fromName, bodyText string, attachments []string) *emailLogBuilder {
	b.e.FromName = lo.EmptyableToPtr(fromName)
	b.e.BodyText = lo.EmptyableToPtr(bodyText)
	b.e.Attachments = attachments
	return b
}

// WithAttachments records the file names the email carried.
func (b *emailLogBuilder) WithAttachments(names []string) *emailLogBuilder {
	b.e.Attachments = names
	return b
}

// WithPendingProviderThread marks a sent email whose provider thread is not yet fully recorded.
func (b *emailLogBuilder) WithPendingProviderThread(providerThreadID string) *emailLogBuilder {
	b.e.PendingProviderThreadID = lo.ToPtr(providerThreadID)
	return b
}

func (b *emailLogBuilder) Build() *EmailLog {
	return b.e
}
