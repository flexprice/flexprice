package collections

import (
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

// sentMessage is a stored thread message: the customer's, or the mailbox's when outbound.
func sentMessage(providerID string, direction types.EmailDirection, sentAt time.Time) *emaillog.EmailLog {
	e := &emaillog.EmailLog{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_LOG), Direction: direction, Trigger: types.EmailTriggerInbound,
		FromAddress: "ap@acme.test", ProviderMessageID: lo.ToPtr(providerID), SentAt: &sentAt,
		BaseModel: types.BaseModel{Status: types.StatusPublished},
	}
	if direction == types.EmailDirectionOutbound {
		e.Trigger, e.FromAddress = types.EmailTriggerExternal, "ar@flex.test"
	}

	return e
}

// A customer message and a merchant message sent in the same second leave the customer awaiting an answer whichever
// was recorded first: the merchant's may have been written before it, so only a later message answers.
func TestComputeReplyStateEqualSecondIsIndependentOfRecordingOrder(t *testing.T) {
	noon := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	recorded := noon.Add(time.Hour)

	for _, merchantRecordedLast := range []bool{true, false} {
		customer := sentMessage("msg-customer", types.EmailDirectionInbound, noon)
		merchant := sentMessage("msg-merchant", types.EmailDirectionOutbound, noon)
		customer.CreatedAt, merchant.CreatedAt = recorded, recorded.Add(time.Second)
		if !merchantRecordedLast {
			customer.CreatedAt, merchant.CreatedAt = merchant.CreatedAt, customer.CreatedAt
		}

		state := computeReplyState([]*emaillog.EmailLog{customer, merchant}, "ar@flex.test")
		require.True(t, state.awaiting, "merchant recorded last %v: an equal-second message does not answer", merchantRecordedLast)
		require.Equal(t, 1, state.replies)

		later := sentMessage("msg-answer", types.EmailDirectionOutbound, noon.Add(time.Second))
		state = computeReplyState([]*emaillog.EmailLog{customer, merchant, later}, "ar@flex.test")
		require.False(t, state.awaiting, "merchant recorded last %v: a later message answers", merchantRecordedLast)
	}
}

// The latest of two customer messages sent in the same second is the same row whichever was recorded first.
func TestWrittenAfterEqualSecondIsIndependentOfRecordingOrder(t *testing.T) {
	noon := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	a := sentMessage("msg-a", types.EmailDirectionInbound, noon)
	b := sentMessage("msg-b", types.EmailDirectionInbound, noon)

	a.CreatedAt, b.CreatedAt = noon, noon.Add(time.Second)
	first := latestWritten([]*emaillog.EmailLog{a, b}, isMessage).ID

	a.CreatedAt, b.CreatedAt = b.CreatedAt, a.CreatedAt
	require.Equal(t, first, latestWritten([]*emaillog.EmailLog{a, b}, isMessage).ID)
}
