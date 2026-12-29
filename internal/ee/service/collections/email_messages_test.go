package collections

import (
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

// uncertainReply is a console reply that failed after Nylas may have sent it, queued at queuedAt.
func uncertainReply(queuedAt time.Time, text string) *emaillog.EmailLog {
	return &emaillog.EmailLog{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_LOG), TemplateKey: types.EmailTemplateDunningReply,
		Direction: types.EmailDirectionOutbound, DeliveryStatus: types.EmailDeliveryStatusFailed,
		StatusReason: lo.ToPtr(replyMayHaveSentReason + ": timeout"), ToAddresses: []string{"ap@acme.test"},
		BodyText: lo.ToPtr(text), BaseModel: types.BaseModel{Status: types.StatusPublished, CreatedAt: queuedAt},
	}
}

// mailboxCopy is a message filed in the mailbox's Sent folder, sent at sentAt and recorded a second later; replyID is
// the console reply header it carries, if any.
func mailboxCopy(providerID string, sentAt time.Time, text, replyID string) *emaillog.EmailLog {
	m := sentMessage(providerID, types.EmailDirectionOutbound, sentAt)
	m.ToAddresses, m.BodyText, m.CreatedAt = []string{"ap@acme.test"}, lo.ToPtr(text), sentAt.Add(time.Second)

	m.Metadata = types.Metadata{}
	if replyID != "" {
		m.Metadata[emaillog.MetaConsoleReplyID] = replyID
	}

	return m
}

func TestConsoleReplyCopiesPairsAHeaderlessCopyOnlyWhenUnambiguous(t *testing.T) {
	noon := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	const text = "Thanks, noted."

	t.Run("one reply, one copy", func(t *testing.T) {
		r := uncertainReply(noon, text)
		c := mailboxCopy("msg-copy", noon.Add(5*time.Second), text, "")
		copies, ambiguous := consoleReplyCopies([]*emaillog.EmailLog{r}, []*emaillog.EmailLog{r, c}, "ar@flex.test")
		require.Equal(t, c, copies[r.ID])
		require.Empty(t, ambiguous)
	})

	t.Run("one copy, two replies with its text", func(t *testing.T) {
		a, b := uncertainReply(noon, text), uncertainReply(noon.Add(time.Second), text)
		c := mailboxCopy("msg-copy", noon.Add(5*time.Second), text, "")
		copies, ambiguous := consoleReplyCopies([]*emaillog.EmailLog{a, b}, []*emaillog.EmailLog{a, b, c}, "ar@flex.test")
		require.Empty(t, copies, "the copy settles neither reply")
		require.ElementsMatch(t, []string{a.ID, b.ID}, ambiguous[c.ID])
	})

	t.Run("one reply, two copies with its text", func(t *testing.T) {
		r := uncertainReply(noon, text)
		c1 := mailboxCopy("msg-copy-1", noon.Add(5*time.Second), text, "")
		c2 := mailboxCopy("msg-copy-2", noon.Add(time.Minute), text, "")
		copies, ambiguous := consoleReplyCopies([]*emaillog.EmailLog{r}, []*emaillog.EmailLog{r, c1, c2}, "ar@flex.test")
		require.Empty(t, copies, "an independent answer may share the reply's text")
		require.Equal(t, map[string][]string{c1.ID: {r.ID}, c2.ID: {r.ID}}, ambiguous)
	})

	t.Run("copy sent after the reply's window", func(t *testing.T) {
		r := uncertainReply(noon, text)
		c := mailboxCopy("msg-answer", noon.Add(consoleReplyWindow+time.Second), text, "")
		copies, ambiguous := consoleReplyCopies([]*emaillog.EmailLog{r}, []*emaillog.EmailLog{r, c}, "ar@flex.test")
		require.Empty(t, copies, "the mailbox answer is the merchant's own")
		require.Empty(t, ambiguous)
	})

	t.Run("copy sent before the reply was queued", func(t *testing.T) {
		r := uncertainReply(noon, text)
		c := mailboxCopy("msg-answer", noon.Add(-copyClockSkew-time.Second), text, "")
		c.CreatedAt = noon.Add(time.Second) // recorded late
		copies, ambiguous := consoleReplyCopies([]*emaillog.EmailLog{r}, []*emaillog.EmailLog{r, c}, "ar@flex.test")
		require.Empty(t, copies)
		require.Empty(t, ambiguous)
	})

	t.Run("copy once ambiguous, left matching one reply", func(t *testing.T) {
		r, other := uncertainReply(noon, text), uncertainReply(noon.Add(time.Second), text)
		other.DeliveryStatus, other.StatusReason = types.EmailDeliveryStatusSent, nil
		c := mailboxCopy("msg-copy", noon.Add(5*time.Second), text, "")
		c.Metadata[emaillog.MetaAmbiguousReplyCopy] = r.ID + "," + other.ID
		copies, ambiguous := consoleReplyCopies([]*emaillog.EmailLog{r}, []*emaillog.EmailLog{r, other, c}, "ar@flex.test")
		require.Empty(t, copies, "the other reply settling by its own copy does not make this one the reply's")
		require.ElementsMatch(t, []string{r.ID, other.ID}, ambiguous[c.ID])
	})

	t.Run("copy once ambiguous, the other reply rejected", func(t *testing.T) {
		r, other := uncertainReply(noon, text), uncertainReply(noon.Add(time.Second), text)
		other.StatusReason = lo.ToPtr("rejected")
		c := mailboxCopy("msg-copy", noon.Add(5*time.Second), text, "")
		c.Metadata[emaillog.MetaAmbiguousReplyCopy] = r.ID + "," + other.ID
		copies, ambiguous := consoleReplyCopies([]*emaillog.EmailLog{r}, []*emaillog.EmailLog{r, other, c}, "ar@flex.test")
		require.Equal(t, c, copies[r.ID], "a rejected reply sent nothing, so the copy is the one left's")
		require.Empty(t, ambiguous)
	})

	t.Run("copy once one of a reply's several copies", func(t *testing.T) {
		r := uncertainReply(noon, text)
		c := mailboxCopy("msg-copy", noon.Add(5*time.Second), text, "")
		c.Metadata[emaillog.MetaAmbiguousReplyCopy] = r.ID
		copies, ambiguous := consoleReplyCopies([]*emaillog.EmailLog{r}, []*emaillog.EmailLog{r, c}, "ar@flex.test")
		require.Empty(t, copies, "an independent answer may share the reply's text")
		require.Equal(t, []string{r.ID}, ambiguous[c.ID])
	})

	t.Run("header copy among replies with the same text", func(t *testing.T) {
		a, b := uncertainReply(noon, text), uncertainReply(noon.Add(time.Second), text)
		c := mailboxCopy("msg-copy", noon.Add(5*time.Second), text, b.ID)
		copies, ambiguous := consoleReplyCopies([]*emaillog.EmailLog{a, b}, []*emaillog.EmailLog{a, b, c}, "ar@flex.test")
		require.Equal(t, map[string]*emaillog.EmailLog{b.ID: c}, copies, "the header names its reply")
		require.Empty(t, ambiguous)
	})

	t.Run("header copy claimed leaves the headerless one to the other reply", func(t *testing.T) {
		a, b := uncertainReply(noon, text), uncertainReply(noon.Add(time.Second), text)
		withHeader := mailboxCopy("msg-copy-a", noon.Add(5*time.Second), text, a.ID)
		headerless := mailboxCopy("msg-copy-b", noon.Add(6*time.Second), text, "")
		logs := []*emaillog.EmailLog{a, b, withHeader, headerless}
		copies, ambiguous := consoleReplyCopies([]*emaillog.EmailLog{a, b}, logs, "ar@flex.test")
		require.Equal(t, map[string]*emaillog.EmailLog{a.ID: withHeader, b.ID: headerless}, copies)
		require.Empty(t, ambiguous)
	})
}
