package subscription

import (
	"time"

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

func (b *subscriptionBuilder) WithPricingActivatedAt(at time.Time) *subscriptionBuilder {
	b.sub.PricingActivatedAt = &at
	return b
}

func (b *subscriptionBuilder) WithLineItems(items []*SubscriptionLineItem) *subscriptionBuilder {
	b.sub.LineItems = items
	return b
}

func (b *subscriptionBuilder) Build() *Subscription {
	return &b.sub
}
