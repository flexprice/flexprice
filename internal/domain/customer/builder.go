package customer

import "github.com/samber/lo"

// customerBuilder copies an existing customer and applies field updates.
type customerBuilder struct {
	c *Customer
}

// NewCustomerBuilder returns a builder seeded from an existing customer.
func NewCustomerBuilder(c *Customer) *customerBuilder {
	if c == nil {
		return &customerBuilder{c: &Customer{}}
	}
	copied := *c
	if c.Metadata != nil {
		copied.Metadata = lo.Assign(map[string]string{}, c.Metadata)
	}
	return &customerBuilder{c: &copied}
}

func (b *customerBuilder) WithBillingEntityID(id *string) *customerBuilder {
	if b == nil || b.c == nil {
		return b
	}
	b.c.BillingEntityID = id
	return b
}

// WithoutMetadataKeys removes the given metadata keys.
func (b *customerBuilder) WithoutMetadataKeys(keys ...string) *customerBuilder {
	if b == nil || b.c == nil || b.c.Metadata == nil {
		return b
	}
	b.c.Metadata = lo.OmitByKeys(b.c.Metadata, keys)
	return b
}

// Build returns the updated customer, or nil if the builder is nil.
func (b *customerBuilder) Build() *Customer {
	if b == nil {
		return nil
	}
	return b.c
}
