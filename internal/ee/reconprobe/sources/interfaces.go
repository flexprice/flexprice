package sources

import "context"

// Scope controls which tenants a check evaluates.
// If TenantAllowlist is non-empty, only listed tenants are allowed.
// TenantExcludelist always excludes listed tenants.
type Scope struct {
	TenantAllowlist   []string
	TenantExcludelist []string
}

// AllowsTenant reports whether tenantID is in scope.
func (s Scope) AllowsTenant(tenantID string) bool {
	for _, ex := range s.TenantExcludelist {
		if ex == tenantID {
			return false
		}
	}
	if len(s.TenantAllowlist) == 0 {
		return true
	}
	for _, al := range s.TenantAllowlist {
		if al == tenantID {
			return true
		}
	}
	return false
}

// Pinger is implemented by read-only source adapters that support health checks.
type Pinger interface {
	Ping(ctx context.Context) error
	Close() error
}

// Sources is the read-only source bundle passed into every core.Check.Run call.
// Domain-specific sub-interfaces (such as WalletAlertSources in PR 2) extend or
// compose on top of this narrow base contract without introducing circular imports.
type Sources interface {
	Pinger
	Scope() Scope
}

// NopSources is a no-op Sources implementation useful for unit tests, dry-runs,
// and base-layer wiring before live source adapters are attached.
type NopSources struct {
	scope Scope
}

// NewNopSources returns a NopSources configured with the given tenant scope.
func NewNopSources(scope Scope) *NopSources {
	return &NopSources{scope: scope}
}

func (n *NopSources) Ping(context.Context) error { return nil }
func (n *NopSources) Close() error               { return nil }
func (n *NopSources) Scope() Scope               { return n.scope }
