package nylas

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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
		{"outlook blank line", "Done\n\nFrom: Acme Billing\n\nSent: Monday", "Done", "From: Acme Billing\n\nSent: Monday"},
		{"original message", "ok\n-----Original Message-----\nold", "ok", "-----Original Message-----\nold"},
		{"no quote", "Just a note", "Just a note", ""},
		// A message that is only a quote keeps its text as the reply rather than coming back empty.
		{"quote only", "> old text", "> old text", ""},
		// An answer written below the line it answers stays in the reply.
		{"inline answer", "Thanks,\n\n> When will you pay?\n\nFriday\n\n> Which account?\nThe usual one",
			"Thanks,\n\nFriday\n\nThe usual one", "> When will you pay?\n\n> Which account?"},
		{"inline answer then history", "Hi\n> When?\nFriday\nOn Mon, Acme wrote:\n> old",
			"Hi\nFriday", "> When?\nOn Mon, Acme wrote:\n> old"},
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
		Headers:     map[string]string{"X-B": "2", "X-A": "1"},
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
	assert.Equal(t, []Header{{Name: "X-A", Value: "1"}, {Name: "X-B", Value: "2"}}, got.CustomHeaders, "headers go out as custom headers")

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

func TestIsSent(t *testing.T) {
	forget := func() {
		sentFolderMu.Lock()
		delete(sentFolderCache, "ms-grant")
		sentFolderMu.Unlock()
	}
	forget()
	t.Cleanup(forget)
	folderCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/v3/grants/ms-grant/folders", r.URL.Path)
		folderCalls++
		_, _ = w.Write([]byte(`{"data":[` +
			`{"id":"AAMkInbox","name":"Inbox","system_folder":true,"attributes":["\\Inbox"]},` +
			`{"id":"AAMkSent","name":"Sent Items","system_folder":true,"attributes":["\\Sent"]},` +
			`{"id":"AAMkCustom","name":"Sent by vendors","attributes":[]}]}`))
	}))
	defer srv.Close()
	c, err := New(Config{APIKey: "key", BaseURL: srv.URL})
	require.NoError(t, err)
	ctx := context.Background()

	sent, err := c.IsSent(ctx, &Message{GrantID: "google-grant", Folders: []string{"INBOX", "SENT"}})
	require.NoError(t, err)
	require.True(t, sent, "Google's SENT label")
	require.Zero(t, folderCalls, "Google's label needs no lookup")

	sent, err = c.IsSent(ctx, &Message{GrantID: "ms-grant", Folders: []string{"AAMkSent"}})
	require.NoError(t, err)
	require.True(t, sent, "Microsoft's Sent folder is matched by its attribute, not its opaque id")

	for _, folders := range [][]string{{"AAMkInbox"}, {"AAMkCustom"}} {
		sent, err = c.IsSent(ctx, &Message{GrantID: "ms-grant", Folders: folders})
		require.NoError(t, err)
		require.False(t, sent, "a forged From still lands outside Sent: %v", folders)
	}
	require.Equal(t, 1, folderCalls, "the grant's Sent folder is cached")

	sent, err = c.IsSent(ctx, &Message{GrantID: "other"})
	require.NoError(t, err)
	require.False(t, sent, "a message in no folder")
}

// A grant whose folders run past the page cap is not classified from the pages read: Sent may be on a later one, and
// the partial set would be cached. A listing that ends within the cap is whole.
func TestIsSentFailsWhenTheFolderListingIsCut(t *testing.T) {
	forget := func() {
		sentFolderMu.Lock()
		delete(sentFolderCache, "big-grant")
		sentFolderMu.Unlock()
	}
	forget()
	t.Cleanup(forget)

	pages := maxFolderPages + 1
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := 0
		if token := r.URL.Query().Get("page_token"); token != "" {
			page = len(token)
		}

		next := ""
		if page+1 < pages {
			next = strings.Repeat("p", page+1)
		}

		folder := `{"id":"F` + strings.Repeat("x", page) + `","attributes":[]}`
		if page == pages-1 {
			folder = `{"id":"AAMkSent","attributes":["\\Sent"]}`
		}

		_, _ = w.Write([]byte(`{"data":[` + folder + `],"next_cursor":"` + next + `"}`))
	}))
	defer srv.Close()

	c, err := New(Config{APIKey: "key", BaseURL: srv.URL})
	require.NoError(t, err)

	_, err = c.IsSent(context.Background(), &Message{GrantID: "big-grant", Folders: []string{"AAMkSent"}})
	require.True(t, ierr.IsServiceUnavailable(err), "a cut listing is an error, not a message outside Sent: %v", err)

	pages = maxFolderPages
	sent, err := c.IsSent(context.Background(), &Message{GrantID: "big-grant", Folders: []string{"AAMkSent"}})
	require.NoError(t, err, "nothing was cached from the cut listing")
	require.True(t, sent, "Sent on the last page within the cap")
}

func TestConcurrentIdempotentRequestIsRetryable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":{"type":"api.concurrent_idempotent_request","message":"in flight"}}`))
	}))
	defer srv.Close()
	c, err := New(Config{APIKey: "key", BaseURL: srv.URL})
	require.NoError(t, err)
	_, err = c.Send(context.Background(), "g", emailtypes.OutboundEmail{To: []string{"a@b.c"}, Text: "x"}, "k")
	assert.True(t, ierr.IsServiceUnavailable(err), "in-flight duplicate should be retried, got %v", err)
}

func TestRateLimitKeepsRetryAfter(t *testing.T) {
	for header, want := range map[string]time.Duration{"120": 2 * time.Minute, "": 0, "soon": 0} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if header != "" {
				w.Header().Set("Retry-After", header)
			}
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"type":"rate_limit","message":"slow down"}}`))
		}))
		c, err := New(Config{APIKey: "key", BaseURL: srv.URL})
		require.NoError(t, err)
		_, err = c.Send(context.Background(), "g", emailtypes.OutboundEmail{To: []string{"a@b.c"}, Text: "x"}, "")
		srv.Close()
		require.True(t, IsRateLimited(err), "Retry-After %q", header)
		assert.Equal(t, want, RetryAfter(err), "Retry-After %q", header)
	}
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	assert.Equal(t, 90*time.Second, parseRetryAfter(now.Add(90*time.Second).Format(http.TimeFormat), now), "an HTTP date")
	assert.Zero(t, parseRetryAfter(now.Add(-time.Minute).Format(http.TimeFormat), now), "a date in the past")
}

func TestNewRejectsPlainHTTPBaseURL(t *testing.T) {
	for raw, ok := range map[string]bool{
		"https://api.eu.nylas.com": true,
		"http://127.0.0.1:8091":    true,
		"http://localhost:8091":    true,
		"http://api.nylas.com":     false,
		"ftp://api.nylas.com":      false,
	} {
		_, err := New(Config{APIKey: "key", BaseURL: raw})
		assert.Equal(t, ok, err == nil, raw)
	}
}

func TestTransportFailureLeavesTheGrantIDOutOfTheError(t *testing.T) {
	c, err := New(Config{APIKey: "key", BaseURL: "http://127.0.0.1:1"})
	require.NoError(t, err)
	err = c.RevokeGrant(context.Background(), "grant-secret-123")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "grant-secret-123")
}

func TestRedirectToPlainHTTPIsRefused(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://nylas.example"+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	c, err := New(Config{APIKey: "key", BaseURL: srv.URL})
	require.NoError(t, err)
	c.httpClient.Transport = srv.Client().Transport
	err = c.RevokeGrant(context.Background(), "grant-secret-123")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must use https", "refused before following, not a failed dial")
	assert.NotContains(t, err.Error(), "grant-secret-123")
}

func TestSendRejectsAttachmentsOverEncodedLimit(t *testing.T) {
	c, err := New(Config{APIKey: "key", BaseURL: "http://127.0.0.1:1"})
	require.NoError(t, err)
	// 2.5 MB raw is under 3 MB but over it once base64 encoded.
	_, err = c.Send(context.Background(), "g", emailtypes.OutboundEmail{
		To: []string{"a@b.c"}, Text: "x",
		Attachments: []emailtypes.Attachment{{Filename: "a.pdf", Content: make([]byte, 5<<19)}},
	}, "")
	assert.True(t, ierr.IsValidation(err), "got %v", err)
}

func TestSendRejectsRequestsOverTheWholeRequestLimit(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { called = true }))
	defer srv.Close()
	c, err := New(Config{APIKey: "key", BaseURL: srv.URL})
	require.NoError(t, err)
	attachment := emailtypes.Attachment{Filename: "inv.pdf", Content: make([]byte, MaxAttachmentBytes)}
	_, err = c.Send(context.Background(), "g", emailtypes.OutboundEmail{
		To: []string{"a@b.c"}, HTML: strings.Repeat("x", 600<<10), Attachments: []emailtypes.Attachment{attachment},
	}, "")
	assert.True(t, ierr.IsValidation(err), "an allowed attachment plus a long body is over the request limit: %v", err)
	assert.False(t, called, "rejected before calling Nylas")
}

func TestFits(t *testing.T) {
	attachment := emailtypes.Attachment{Filename: "inv.pdf", Content: make([]byte, MaxAttachmentBytes)}
	msg := emailtypes.OutboundEmail{To: []string{"a@b.c"}, HTML: "<p>hi</p>", Attachments: []emailtypes.Attachment{attachment}}
	assert.True(t, Fits(msg), "the largest allowed attachment with a short body")
	msg.HTML = strings.Repeat("x", 600<<10)
	assert.False(t, Fits(msg), "the same attachment with a long body is over the whole-request limit")
	msg.Attachments = nil
	assert.True(t, Fits(msg), "the long body alone")
}

func TestListThreadMessagesPageReadsFromTheGivenCursor(t *testing.T) {
	var tokens []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "pthread", r.URL.Query().Get("thread_id"))
		token := r.URL.Query().Get("page_token")
		tokens = append(tokens, token)
		if token == "" {
			_, _ = w.Write([]byte(`{"data":[{"id":"m1"}],"next_cursor":"page-2"}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"m2"}]}`))
	}))
	defer srv.Close()
	c, err := New(Config{APIKey: "key", BaseURL: srv.URL})
	require.NoError(t, err)

	first, err := c.ListThreadMessagesPage(context.Background(), "grant", "pthread", "")
	require.NoError(t, err)
	require.Equal(t, "m1", first.Messages[0].ID)
	require.Equal(t, "page-2", first.NextCursor, "the cursor to resume from")

	last, err := c.ListThreadMessagesPage(context.Background(), "grant", "pthread", first.NextCursor)
	require.NoError(t, err)
	require.Equal(t, "m2", last.Messages[0].ID)
	require.Empty(t, last.NextCursor, "the last page")
	require.Equal(t, []string{"", "page-2"}, tokens)
}

// A fetched message carries its headers, so a header set at send time can be read back from its Sent copy.
func TestGetMessageReadsItsHeaders(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/v3/grants/grant/messages/m1", r.URL.Path)
		require.Equal(t, "include_headers", r.URL.Query().Get("fields"))
		_, _ = w.Write([]byte(`{"data":{"id":"m1","headers":[{"name":"Received","value":"x"},{"name":"x-flexprice-reply-id","value":" elog_1 "}]}}`))
	}))
	defer srv.Close()
	c, err := New(Config{APIKey: "key", BaseURL: srv.URL})
	require.NoError(t, err)

	msg, err := c.GetMessage(context.Background(), "grant", "m1")
	require.NoError(t, err)
	require.Equal(t, "elog_1", msg.Header("X-Flexprice-Reply-Id"), "names match in any case and values are trimmed")
	require.Empty(t, msg.Header("X-Missing"))
	require.Nil(t, (&Message{}).Headers, "a message read without headers says so")
}

// The code exchange carries the API key as the client secret in the body, never as a bearer header; the grant lookup
// authenticates with it.
func TestExchangeCodeAndGetGrant(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v3/connect/token":
			assert.NotContains(t, r.Header, "Authorization")
			var body map[string]string
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, "key", body["client_secret"])
			assert.Equal(t, "https://console.test/integrations", body["redirect_uri"])
			_, _ = w.Write([]byte(`{"grant_id":"grant-1"}`))
		case "/v3/grants/grant-1":
			assert.Equal(t, "Bearer key", r.Header.Get("Authorization"))
			_, _ = w.Write([]byte(`{"data":{"email":"ar@flex.test","name":"AR"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c, err := New(Config{APIKey: "key", BaseURL: srv.URL})
	require.NoError(t, err)

	grantID, err := c.ExchangeCode(context.Background(), "client", "code-1", "https://console.test/integrations")
	require.NoError(t, err)
	require.Equal(t, "grant-1", grantID)
	grant, err := c.GetGrant(context.Background(), grantID)
	require.NoError(t, err)
	require.Equal(t, "ar@flex.test", grant.Email)
}
