package collections

import (
	"testing"

	"github.com/flexprice/flexprice/internal/email/nylas"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

// A customer's Reply-To is kept on their message, and the console's answer goes there; without one it goes to From.
func TestConsoleReplyGoesToTheCustomersReplyTo(t *testing.T) {
	match := &grantThreadMatch{ThreadID: "thr_1", EntityType: types.SystemEntityTypeInvoice, EntityID: "inv_1", ConnectionID: "conn_1"}
	from := []nylas.Address{{Email: "Notifications@Acme.test", Name: "Acme"}}

	withReplyTo := nylasMessageRow(match, "cust_1", &nylas.Message{ID: "m1", From: from,
		ReplyTo: []nylas.Address{{Email: " AP@Acme.test "}}})
	require.Equal(t, "notifications@acme.test", withReplyTo.FromAddress)
	require.Equal(t, "ap@acme.test", replyRecipient(withReplyTo))

	without := nylasMessageRow(match, "cust_1", &nylas.Message{ID: "m2", From: from})
	require.Equal(t, "notifications@acme.test", replyRecipient(without))
}
