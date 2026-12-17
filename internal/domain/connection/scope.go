package connection

import (
	"context"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// IsStorageProvider reports whether a provider is storage, which is never owned by a billing entity.
func IsStorageProvider(provider types.SecretProvider) bool {
	return provider == types.SecretProviderS3 || provider == types.SecretProviderGCS
}

// InScope keeps the connections usable for the billing entity in ctx. Storage is always kept.
// Without an entity, any owned connection drops every non-storage connection (fail closed).
func InScope(ctx context.Context, conns []*Connection) []*Connection {
	entityID := types.GetBillingEntityID(ctx)
	if entityID == "" {
		anyOwned := lo.ContainsBy(conns, func(c *Connection) bool {
			return !IsStorageProvider(c.ProviderType) && lo.FromPtr(c.BillingEntityID) != ""
		})
		if !anyOwned {
			return conns
		}
	}

	return lo.Filter(conns, func(c *Connection, _ int) bool {
		if IsStorageProvider(c.ProviderType) {
			return true
		}
		return entityID != "" && lo.FromPtr(c.BillingEntityID) == entityID
	})
}

// WithOwner puts the connection's owner entity in ctx, so lookups resolve to this connection.
func WithOwner(ctx context.Context, c *Connection) context.Context {
	if owner := lo.FromPtr(c.BillingEntityID); owner != "" {
		return types.SetBillingEntityID(ctx, owner)
	}
	return ctx
}

// WithNamed scopes ctx to the connection a request named, so provider lookups resolve to exactly it.
func WithNamed(ctx context.Context, c *Connection) context.Context {
	return types.SetConnectionID(WithOwner(ctx, c), c.ID)
}

// ForProvider picks the provider's connection from the published connections for ctx. When ctx names
// a connection of the provider, only that one is returned. Otherwise the one in scope is returned, and
// several in scope are rejected rather than resolved to an arbitrary one. Storage keeps the first match.
func ForProvider(ctx context.Context, published []*Connection, provider types.SecretProvider) (*Connection, error) {
	var candidates []*Connection
	for _, c := range InScope(ctx, published) {
		if c.ProviderType == provider {
			candidates = append(candidates, c)
		}
	}

	if namedID := types.GetConnectionID(ctx); namedID != "" && namesProvider(published, namedID, provider) {
		return namedCandidate(candidates, namedID, provider)
	}

	if len(candidates) > 1 && !IsStorageProvider(provider) {
		return nil, ierr.NewError("several connections match the provider").
			WithHintf("More than one published %s connection exists here; archive the duplicates or name the connection to use", provider).
			WithReportableDetails(map[string]any{"provider_type": provider, "connection_count": len(candidates)}).
			Mark(ierr.ErrInvalidOperation)
	}
	if len(candidates) == 0 {
		return nil, providerNotFound(provider)
	}
	return candidates[0], nil
}

// namesProvider reports whether the named connection is the provider's. One no longer published counts,
// so a lookup for the provider fails rather than falling back to another connection.
func namesProvider(published []*Connection, namedID string, provider types.SecretProvider) bool {
	for _, c := range published {
		if c.ID == namedID {
			return c.ProviderType == provider
		}
	}
	return true
}

func namedCandidate(candidates []*Connection, namedID string, provider types.SecretProvider) (*Connection, error) {
	for _, c := range candidates {
		if c.ID == namedID {
			return c, nil
		}
	}
	return nil, providerNotFound(provider)
}

func providerNotFound(provider types.SecretProvider) error {
	return ierr.NewError("connection not found").
		WithHintf("Connection with provider %s was not found in this environment", provider).
		WithReportableDetails(map[string]any{"provider_type": provider}).
		Mark(ierr.ErrNotFound)
}
