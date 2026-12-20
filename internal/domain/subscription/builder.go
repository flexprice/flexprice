package subscription

import (
	"time"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

type subscriptionBuilder struct {
	sub Subscription
}

// NewSubscriptionBuilder copies the subscription so edits leave the caller's snapshot intact.
func NewSubscriptionBuilder(existing *Subscription) *subscriptionBuilder {
	b := &subscriptionBuilder{}
	if existing != nil {
		b.sub = *existing
	}
	return b
}

func (b *subscriptionBuilder) WithMarkupPercent(percent *decimal.Decimal) *subscriptionBuilder {
	b.sub.MarkupPercent = percent
	return b
}

func (b *subscriptionBuilder) WithCreatedAt(at time.Time) *subscriptionBuilder {
	b.sub.CreatedAt = at
	return b
}

func (b *subscriptionBuilder) WithSubscriptionStatus(status types.SubscriptionStatus) *subscriptionBuilder {
	b.sub.SubscriptionStatus = status
	return b
}

func (b *subscriptionBuilder) WithActivatedAt(at time.Time) *subscriptionBuilder {
	b.sub.ActivatedAt = &at
	return b
}

func (b *subscriptionBuilder) WithLineItems(items []*SubscriptionLineItem) *subscriptionBuilder {
	b.sub.LineItems = items
	return b
}

func (b *subscriptionBuilder) Build() *Subscription {
	return &b.sub
}
