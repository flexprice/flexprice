package arrfact

import (
	"time"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

// ARRFact is one segment of a subscription line or commitment with a constant annualized rate.
type ARRFact struct {
	id             string
	tenantID       string
	environmentID  string
	customerID     string
	subscriptionID string
	planID         *string
	productID      *string
	lineType       types.ARRLineType
	lineID         string
	segStart       time.Time
	segEnd         *time.Time
	currency       string
	grossARR       decimal.Decimal
	discountARR    decimal.Decimal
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

func (f *ARRFact) ProductID() *string {
	if f == nil {
		return nil
	}
	return f.productID
}

func (f *ARRFact) LineType() types.ARRLineType {
	if f == nil {
		return ""
	}
	return f.lineType
}

func (f *ARRFact) LineID() string {
	if f == nil {
		return ""
	}
	return f.lineID
}

func (f *ARRFact) SegStart() time.Time {
	if f == nil {
		return time.Time{}
	}
	return f.segStart
}

func (f *ARRFact) SegEnd() *time.Time {
	if f == nil {
		return nil
	}
	return f.segEnd
}

func (f *ARRFact) Currency() string {
	if f == nil {
		return ""
	}
	return f.currency
}

func (f *ARRFact) GrossARR() decimal.Decimal {
	if f == nil {
		return decimal.Zero
	}
	return f.grossARR
}

func (f *ARRFact) DiscountARR() decimal.Decimal {
	if f == nil {
		return decimal.Zero
	}
	return f.discountARR
}

// SameRate reports whether two segments have identical mutable attributes for diffing.
func (f *ARRFact) SameRate(o *ARRFact) bool {
	if f == nil || o == nil {
		return f == o
	}
	if (f.segEnd == nil) != (o.segEnd == nil) {
		return false
	}
	if f.segEnd != nil && !f.segEnd.Equal(*o.segEnd) {
		return false
	}
	if !f.grossARR.Equal(o.grossARR) {
		return false
	}
	if !f.discountARR.Equal(o.discountARR) {
		return false
	}
	if (f.planID == nil) != (o.planID == nil) {
		return false
	}
	if f.planID != nil && *f.planID != *o.planID {
		return false
	}
	if (f.productID == nil) != (o.productID == nil) {
		return false
	}
	if f.productID != nil && *f.productID != *o.productID {
		return false
	}
	if f.lineType != o.lineType {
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

func (b *Builder) WithProductID(productID *string) *Builder {
	b.fact.productID = productID
	return b
}

func (b *Builder) WithLineType(lineType types.ARRLineType) *Builder {
	b.fact.lineType = lineType
	return b
}

func (b *Builder) WithLineID(lineID string) *Builder {
	b.fact.lineID = lineID
	return b
}

func (b *Builder) WithSegStart(segStart time.Time) *Builder {
	b.fact.segStart = segStart
	return b
}

func (b *Builder) WithSegEnd(segEnd *time.Time) *Builder {
	b.fact.segEnd = segEnd
	return b
}

func (b *Builder) WithCurrency(currency string) *Builder {
	b.fact.currency = currency
	return b
}

func (b *Builder) WithGrossARR(grossARR decimal.Decimal) *Builder {
	b.fact.grossARR = grossARR
	return b
}

func (b *Builder) WithDiscountARR(discountARR decimal.Decimal) *Builder {
	b.fact.discountARR = discountARR
	return b
}

func (b *Builder) Build() *ARRFact {
	f := b.fact
	return &f
}
