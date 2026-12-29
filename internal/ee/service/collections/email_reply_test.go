package collections

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/nylas"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

// A customer's Reply-To is kept on their message, and the console's answer goes there; without one it goes to From.
func TestConsoleReplyGoesToTheCustomersReplyTo(t *testing.T) {
	match := &grantThreadMatch{ThreadID: "thr_1", EntityType: types.SystemEntityTypeInvoice, EntityID: "inv_1", ConnectionID: "conn_1"}
	from := []nylas.Address{{Email: "Notifications@Acme.test", Name: "Acme"}}

	withReplyTo := newMessageLog(match, "cust_1", &nylas.Message{ID: "m1", From: from,
		ReplyTo: []nylas.Address{{Email: " AP@Acme.test "}}})
	require.Equal(t, "notifications@acme.test", withReplyTo.FromAddress)
	require.Equal(t, "ap@acme.test", replyRecipient(withReplyTo))

	without := newMessageLog(match, "cust_1", &nylas.Message{ID: "m2", From: from})
	require.Equal(t, "notifications@acme.test", replyRecipient(without))
}

// The idempotency key's limit is 128 characters, whatever their encoding.
func TestReplyIdempotencyKeyLimitCountsCharacters(t *testing.T) {
	req := &dto.SendEmailThreadReplyRequest{BodyText: "We will pay on Friday."}

	_, _, err := validateThreadReply("thr_1", strings.Repeat("é", 128), req)
	require.NoError(t, err, "128 two-byte characters are within the limit")

	_, _, err = validateThreadReply("thr_1", strings.Repeat("é", 129), req)
	require.True(t, ierr.IsValidation(err), "129 characters are over it: %v", err)
}

// stalledDB never hands out a connection, as a writer pool exhausted by other work; it gives up only when ctx does.
type stalledDB struct {
	postgres.IClient
}

func (stalledDB) WithTx(ctx context.Context, _ func(context.Context) error) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(5 * time.Second):
		return errors.New("still waiting for a connection")
	}
}

// Recording a reply's outcome outlives the request, but not an exhausted writer pool: it gives up after its own
// deadline, so the reply slot it holds is freed for the next reply.
func TestReplyOutcomeRecordingGivesUpOnAnExhaustedPool(t *testing.T) {
	wait := replyRecordWait
	replyRecordWait = 50 * time.Millisecond

	t.Cleanup(func() { replyRecordWait = wait })

	svc := newReminderService(ServiceParams{DB: stalledDB{}, Logger: logger.NewNoopLogger()})
	cancelled, cancel := context.WithCancel(context.Background())
	cancel() // the client went away while the reply was sending

	log := &emaillog.EmailLog{ID: "elog_1", FromAddress: "ar@flex.test", AnsweredEmailLogID: lo.ToPtr("elog_0")}
	for name, record := range map[string]func(){
		"sent":   func() { _, _ = svc.recordSentReply(cancelled, log, "thr_1", "msg-1") },
		"failed": func() { svc.abandonThreadReply(cancelled, log, "thr_1", true, context.Canceled) },
	} {
		start := time.Now()
		record()
		require.Less(t, time.Since(start), 2*time.Second, "%s: the recording waited on the pool past its deadline", name)
	}
}
