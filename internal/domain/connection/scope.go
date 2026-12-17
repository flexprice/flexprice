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
	isProvider := func(c *Connection) bool { return c.ProviderType == provider }
	candidates := lo.Filter(InScope(ctx, published), func(c *Connection, _ int) bool { return isProvider(c) })

	if namedID := types.GetConnectionID(ctx); namedID != "" {
		named, ok := lo.Find(published, func(c *Connection) bool { return c.ID == namedID })
		if !ok || isProvider(named) {
			return namedCandidate(candidates, namedID, provider)
		}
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

func namedCandidate(candidates []*Connection, namedID string, provider types.SecretProvider) (*Connection, error) {
	if c, ok := lo.Find(candidates, func(c *Connection) bool { return c.ID == namedID }); ok {
		return c, nil
	}
	return nil, providerNotFound(provider)
}

func providerNotFound(provider types.SecretProvider) error {
	return ierr.NewError("connection not found").
		WithHintf("Connection with provider %s was not found in this environment", provider).
		WithReportableDetails(map[string]any{"provider_type": provider}).
		Mark(ierr.ErrNotFound)
}
