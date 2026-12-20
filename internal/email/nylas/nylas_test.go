package nylas

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/flexprice/flexprice/internal/email/emailtypes"
	ierr "github.com/flexprice/flexprice/internal/errors"
)

func sign(body []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func TestVerifyWebhookSignature(t *testing.T) {
	body := []byte(`{"type":"message.created"}`)
	assert.True(t, VerifyWebhookSignature(body, sign(body, "s3cret"), "s3cret"))
	assert.False(t, VerifyWebhookSignature(body, sign(body, "other"), "s3cret"), "signed with another secret")
	assert.False(t, VerifyWebhookSignature([]byte(`{"type":"x"}`), sign(body, "s3cret"), "s3cret"), "body changed")
	assert.False(t, VerifyWebhookSignature(body, sign(body, ""), ""), "no secret configured must reject")
	assert.False(t, VerifyWebhookSignature(body, "not-hex", "s3cret"))
}

func TestHTMLToText(t *testing.T) {
	got := HTMLToText(`<html><head><style>p{color:red}</style></head><body><div>Hi team,</div><div><br></div>` +
		`<p>We paid&nbsp;yesterday &amp; attached the receipt.</p><script>alert(1)</script></body></html>`)
	assert.Equal(t, "Hi team,\n\nWe paid yesterday & attached the receipt.", got)
	assert.Equal(t, "plain text", HTMLToText("  plain text \n"))
}

func TestSplitQuoted(t *testing.T) {
	cases := []struct {
		name, in, reply, quoted string
	}{
		{"gmail", "Paid today.\n\nOn Mon, 14 Dec 2026 at 10:00, Acme <billing@acme.com> wrote:\n> Your invoice is overdue",
			"Paid today.", "On Mon, 14 Dec 2026 at 10:00, Acme <billing@acme.com> wrote:\n> Your invoice is overdue"},
		{"wrapped wrote line", "Will pay Friday\nOn Mon, 14 Dec 2026 at 10:00, Acme\n<billing@acme.com> wrote:\n> hi",
			"Will pay Friday", "On Mon, 14 Dec 2026 at 10:00, Acme\n<billing@acme.com> wrote:\n> hi"},
		{"outlook", "Done\n\nFrom: Acme Billing\nSent: Monday\nSubject: Invoice", "Done", "From: Acme Billing\nSent: Monday\nSubject: Invoice"},
		{"original message", "ok\n-----Original Message-----\nold", "ok", "-----Original Message-----\nold"},
		{"no quote", "Just a note", "Just a note", ""},
		// A message that is only a quote keeps its text as the reply rather than coming back empty.
		{"quote only", "> old text", "> old text", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reply, quoted := SplitQuoted(tc.in)
			assert.Equal(t, tc.reply, reply)
			assert.Equal(t, tc.quoted, quoted)
		})
	}
}

func TestSendBuildsReplyAndMapsErrors(t *testing.T) {
	var got sendRequest
	var gotKey, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		gotKey = r.Header.Get("Idempotency-Key")
		require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		_, _ = w.Write([]byte(`{"data":{"id":"msg_2","thread_id":"thr_1"}}`))
	}))
	defer srv.Close()

	c, err := New(Config{APIKey: "key", BaseURL: srv.URL})
	require.NoError(t, err)
	res, err := c.Send(context.Background(), "grant/1", emailtypes.OutboundEmail{
		IdempotencyKey: "email_1", From: "Acme Billing <billing@acme.com>", ReplyTo: "billing@acme.com",
		To: []string{"ap@customer.com"}, Subject: "Re: Invoice", Text: "Line one\nLine <two>",
		Attachments: []emailtypes.Attachment{{Filename: "invoice.pdf", Content: []byte("%PDF-1.4")}},
	}, "msg_1")
	require.NoError(t, err)

	assert.Equal(t, emailtypes.SendResult{ProviderMessageID: "msg_2", ProviderThreadID: "thr_1"}, res)
	assert.Equal(t, "/v3/grants/grant%2F1/messages/send", gotPath, "grant id is path-escaped")
	assert.Equal(t, "email_1", gotKey)
	assert.Equal(t, "msg_1", got.ReplyToMessageID)
	assert.Equal(t, []Address{{Name: "Acme Billing", Email: "billing@acme.com"}}, got.From)
	assert.Equal(t, "<div>Line one<br>Line &lt;two&gt;</div>", got.Body, "plain text is escaped into HTML")
	require.Len(t, got.Attachments, 1)
	assert.Equal(t, "application/pdf", got.Attachments[0].ContentType)

	for status, check := range map[int]func(error) bool{
		http.StatusBadRequest:          ierr.IsValidation,
		http.StatusNotFound:            ierr.IsNotFound,
		http.StatusUnauthorized:        ierr.IsInvalidOperation,
		http.StatusTooManyRequests:     ierr.IsServiceUnavailable,
		http.StatusInternalServerError: ierr.IsServiceUnavailable,
	} {
		failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":{"message":"nope"}}`))
		}))
		c, _ := New(Config{APIKey: "key", BaseURL: failing.URL})
		_, err := c.Send(context.Background(), "g", emailtypes.OutboundEmail{To: []string{"a@b.c"}, Text: "x"}, "")
		assert.True(t, check(err), "HTTP %d mapped to %v", status, err)
		failing.Close()
	}
}

func TestMessageInSentFolder(t *testing.T) {
	require.True(t, (&Message{Folders: []string{"INBOX", "SENT"}}).InSentFolder())
	require.False(t, (&Message{Folders: []string{"INBOX"}}).InSentFolder(), "a forged From still lands in the inbox")
	require.False(t, (&Message{}).InSentFolder())
}
