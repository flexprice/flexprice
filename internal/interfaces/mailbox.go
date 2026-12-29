package interfaces

import (
	"context"

	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/nylas"
	"github.com/flexprice/flexprice/internal/types"
)

// MailboxService owns the connected Nylas mailboxes: their status, locks and grants, and removing them.
type MailboxService interface {
	Client() (*nylas.Client, error)

	// Lock is shared by sends and exclusive for a change, held until the transaction ends.
	Lock(ctx context.Context, id string, exclusive bool) error

	Current(ctx context.Context, id string) (*connection.Connection, error)

	// HoldsGrant locks the mailbox, and its row when forUpdate.
	HoldsGrant(ctx context.Context, id, grantHash string, forUpdate bool) (bool, error)

	PatchMetadata(ctx context.Context, conn *connection.Connection, patch map[string]interface{}, secret *types.ConnectionMetadata) error

	DefaultSender(ctx context.Context) (*connection.Connection, error)

	Grant(ctx context.Context, connectionID string) (*connection.Connection, string, error)

	GrantHolders(ctx context.Context, grantHash string) (map[string]*connection.Connection, error)

	MarkGrantDisconnected(ctx context.Context, grantID string) error

	Delete(ctx context.Context, id string) error
}
