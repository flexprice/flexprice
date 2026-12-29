package interfaces

import (
	"context"

	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/nylas"
	"github.com/flexprice/flexprice/internal/types"
)

// MailboxService owns the connected Nylas mailboxes: their grants, and removing them.
type MailboxService interface {
	// Client is the deployment's Nylas client, or an invalid-operation error when Nylas is not configured.
	Client() (*nylas.Client, error)

	// PatchMetadata writes patch, and secret when not nil, over the stored mailbox read under its row lock, so keys
	// patch does not name keep their stored values: a concurrent reconnect's grant is never written back stale. conn is
	// updated to match.
	PatchMetadata(ctx context.Context, conn *connection.Connection, patch map[string]interface{}, secret *types.ConnectionMetadata) error

	// Delete removes a mailbox and revokes its grant at Nylas unless another mailbox holds it.
	Delete(ctx context.Context, id string) error
}
