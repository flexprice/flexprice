package connection

import (
	"context"

	"github.com/flexprice/flexprice/internal/types"
)

// Repository defines the interface for connection data operations
type Repository interface {
	Create(ctx context.Context, connection *Connection) error
	Get(ctx context.Context, id string) (*Connection, error)
	// GetByProvider returns the first in-scope published connection of the provider.
	GetByProvider(ctx context.Context, provider types.SecretProvider) (*Connection, error)
	// ListPublishedByProvider returns every published connection for a provider across all tenants and environments.
	ListPublishedByProvider(ctx context.Context, provider types.SecretProvider) ([]*Connection, error)
	// ListAllPublished returns every published connection for the current tenant and environment
	ListAllPublished(ctx context.Context) ([]*Connection, error)
	// ListPublishedInScope returns ListAllPublished narrowed by InScope.
	ListPublishedInScope(ctx context.Context) ([]*Connection, error)
	List(ctx context.Context, filter *types.ConnectionFilter) ([]*Connection, error)
	Count(ctx context.Context, filter *types.ConnectionFilter) (int, error)
	// Update saves the connection's settings; it never changes the owning billing entity.
	Update(ctx context.Context, connection *Connection) error
	// UpdateBillingEntity saves only the connection's owning billing entity.
	UpdateBillingEntity(ctx context.Context, connection *Connection) error
	// PatchMetadata merges patch into the stored metadata in one statement, so keys it does not name keep their
	// current values; secret, when not nil, replaces the stored secret. Unlike Update, it never writes back a stale
	// read of the rest of the connection. connection.Metadata is updated to match.
	PatchMetadata(ctx context.Context, connection *Connection, patch map[string]interface{}, secret *types.ConnectionMetadata) error
	Delete(ctx context.Context, connection *Connection) error
	// HoldsGrantForShare share-locks the connection until the surrounding transaction ends, so an archive waits for
	// it, and reports whether it is still published with the grant whose hash is grantHash.
	HoldsGrantForShare(ctx context.Context, id, grantHash string) (bool, error)
	// FindPublishedMailbox returns the id of the published Nylas connection in this tenant and environment for the
	// mailbox address, compared case-insensitively, or ErrNotFound when there is none.
	FindPublishedMailbox(ctx context.Context, address string) (string, error)
	// GrantHeldElsewhere reports whether a published Nylas connection other than connectionID, in any tenant or
	// environment, holds the grant whose hash is grantHash. It reads no row data; see the root AGENTS.md exception.
	GrantHeldElsewhere(ctx context.Context, connectionID, grantHash string) (bool, error)
}
