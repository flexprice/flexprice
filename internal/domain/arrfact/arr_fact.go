package arrfact

import (
	"time"

	"github.com/shopspring/decimal"
)

// ARRFact is one segment of a subscription's product with a constant annualized rate.
type ARRFact struct {
	id              string
	tenantID        string
	environmentID   string
	customerID      string
	subscriptionID  string
	planID          *string
	productID       string
	segmentStart    time.Time
	segmentEnd      *time.Time
	currency        string
	grossAmount     decimal.Decimal
	discountApplied decimal.Decimal
}

func (f *ARRFact) ID() string {
	if f == nil {
		return ""
	}
	return f.id
}

func (f *ARRFact) TenantID() string {
	if f == nil {
		return ""
	}
	return f.tenantID
}

func (f *ARRFact) EnvironmentID() string {
	if f == nil {
		return ""
	}
	return f.environmentID
}

func (f *ARRFact) CustomerID() string {
	if f == nil {
		return ""
	}
	return f.customerID
}

func (f *ARRFact) SubscriptionID() string {
	if f == nil {
		return ""
	}
	return f.subscriptionID
}

func (f *ARRFact) PlanID() *string {
	if f == nil {
		return nil
	}
	return f.planID
}

func (f *ARRFact) ProductID() string {
	if f == nil {
		return ""
	}
	return f.productID
}

func (f *ARRFact) SegmentStart() time.Time {
	if f == nil {
		return time.Time{}
	}
	return f.segmentStart
}

func (f *ARRFact) SegmentEnd() *time.Time {
	if f == nil {
		return nil
	}
	return f.segmentEnd
}

func (f *ARRFact) Currency() string {
	if f == nil {
		return ""
	}
	return f.currency
}

func (f *ARRFact) GrossAmount() decimal.Decimal {
	if f == nil {
		return decimal.Zero
	}
	return f.grossAmount
}

func (f *ARRFact) DiscountApplied() decimal.Decimal {
	if f == nil {
		return decimal.Zero
	}
	return f.discountApplied
}

// SameRate reports whether two segments have identical mutable attributes for diffing.
func (f *ARRFact) SameRate(o *ARRFact) bool {
	if f == nil || o == nil {
		return f == o
	}
	if (f.segmentEnd == nil) != (o.segmentEnd == nil) {
		return false
	}
	if f.segmentEnd != nil && !f.segmentEnd.Equal(*o.segmentEnd) {
		return false
	}
	if !f.grossAmount.Equal(o.grossAmount) {
		return false
	}
	if !f.discountApplied.Equal(o.discountApplied) {
		return false
	}
	if (f.planID == nil) != (o.planID == nil) {
		return false
	}
	if f.planID != nil && *f.planID != *o.planID {
		return false
	}
	if f.productID != o.productID {
		return false
	}
	if f.currency != o.currency {
		return false
	}
	return true
}

// Builder copies an existing ARRFact and applies field updates to the copy.
type Builder struct {
	fact ARRFact
}

// NewBuilder returns a builder seeded from f; a nil f starts empty.
func NewBuilder(f *ARRFact) *Builder {
	b := &Builder{}
	if f != nil {
		b.fact = *f
	}
	return b
}

func (b *Builder) WithID(id string) *Builder {
	b.fact.id = id
	return b
}

func (b *Builder) WithTenantID(tenantID string) *Builder {
	b.fact.tenantID = tenantID
	return b
}

func (b *Builder) WithEnvironmentID(environmentID string) *Builder {
	b.fact.environmentID = environmentID
	return b
}

func (b *Builder) WithCustomerID(customerID string) *Builder {
	b.fact.customerID = customerID
	return b
}

func (b *Builder) WithSubscriptionID(subscriptionID string) *Builder {
	b.fact.subscriptionID = subscriptionID
	return b
}

func (b *Builder) WithPlanID(planID *string) *Builder {
	b.fact.planID = planID
	return b
}

func (b *Builder) WithProductID(productID string) *Builder {
	b.fact.productID = productID
	return b
}

func (b *Builder) WithSegmentStart(segmentStart time.Time) *Builder {
	b.fact.segmentStart = segmentStart
	return b
}

func (b *Builder) WithSegmentEnd(segmentEnd *time.Time) *Builder {
	b.fact.segmentEnd = segmentEnd
	return b
}

func (b *Builder) WithCurrency(currency string) *Builder {
	b.fact.currency = currency
	return b
}

func (b *Builder) WithGrossAmount(grossAmount decimal.Decimal) *Builder {
	b.fact.grossAmount = grossAmount
	return b
}

func (b *Builder) WithDiscountApplied(discountApplied decimal.Decimal) *Builder {
	b.fact.discountApplied = discountApplied
	return b
}

func (b *Builder) Build() *ARRFact {
	f := b.fact
	return &f
}
