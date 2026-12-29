package collections

import (
	"context"

	"github.com/flexprice/flexprice/internal/types"
)

// ConversationLockKey is the advisory lock every writer to an invoice's dunning conversation takes first: a reminder
// send, a recorded reply and a merchant's answer. Taking it before any thread or message row keeps their locks from
// crossing.
func ConversationLockKey(ctx context.Context, invoiceID string) string {
	return "collections_conversation:" + types.GetTenantID(ctx) + ":" + types.GetEnvironmentID(ctx) + ":" + invoiceID
}
