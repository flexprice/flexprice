package tenant

import (
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/types"
)

// Builder changes a copy of a Tenant; the original is never mutated.
type Builder struct {
	t Tenant
}

// NewBuilder starts a builder from a copy of t, including its metadata map.
func NewBuilder(t *Tenant) *Builder {
	b := &Builder{t: *t}
	b.t.Metadata = make(types.Metadata, len(t.Metadata))
	for k, v := range t.Metadata {
		b.t.Metadata[k] = v
	}
	return b
}

// WithSettings applies the editable tenant fields without changing billing ownership or status.
func (b *Builder) WithSettings(name *string, details TenantBillingDetails, metadata *types.Metadata) *Builder {
	if name != nil && *name != "" {
		b.t.Name = *name
	}
	b.t.BillingDetails = details
	if metadata != nil {
		b.t.Metadata = *metadata
	}
	b.t.UpdatedAt = clock.Now()
	return b
}

// WithInternalStatus sets the tenant's internal status.
func (b *Builder) WithInternalStatus(s types.TenantInternalStatus) *Builder {
	b.t.InternalStatus = s
	return b
}

// WithBillingAddress sets the address in the tenant's billing details.
func (b *Builder) WithBillingAddress(a TenantAddress) *Builder {
	b.t.BillingDetails.Address = a
	return b
}

// WithBillingScope sets the tenant's billing scope.
func (b *Builder) WithBillingScope(scope string) *Builder {
	b.t.BillingScope = scope
	return b
}

// Build returns the resulting tenant copy.
func (b *Builder) Build() *Tenant {
	out := b.t
	return &out
}
