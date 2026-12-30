package nylas

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/flexprice/flexprice/internal/config"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
)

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
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reply, quoted := SplitQuoted(tc.in)
			assert.Equal(t, tc.reply, reply)
			assert.Equal(t, tc.quoted, quoted)
		})
	}
}

func TestConcurrentIdempotentRequestIsRetryable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":{"type":"api.concurrent_idempotent_request","message":"in flight"}}`))
	}))
	defer srv.Close()

	c := testClient(t, srv.URL)
	err := c.RevokeGrant(context.Background(), "g")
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
		c := testClient(t, srv.URL)
		err := c.RevokeGrant(context.Background(), "g")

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
		cfg := &config.Configuration{}
		cfg.Email.Nylas = config.NylasEmailConfig{APIKey: "key", BaseURL: raw}
		assert.Equal(t, ok, NewClient(cfg, logger.NewNoopLogger()) != nil, raw)
	}
}

func TestTransportFailureLeavesTheGrantIDOutOfTheError(t *testing.T) {
	c := testClient(t, "http://127.0.0.1:1")
	err := c.RevokeGrant(context.Background(), "grant-secret-123")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "grant-secret-123")
}

func TestRedirectToPlainHTTPIsRefused(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://nylas.example"+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()

	c := testClient(t, srv.URL)

	c.httpClient.Transport = srv.Client().Transport
	err := c.RevokeGrant(context.Background(), "grant-secret-123")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "in the clear", "refused before following, not a failed dial")
	assert.NotContains(t, err.Error(), "grant-secret-123")
	assert.False(t, ierr.IsValidation(err), "a provider redirect is not the caller's error: %v", err)
	assert.True(t, ierr.IsHTTPClient(err))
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

	c := testClient(t, srv.URL)

	grantID, err := c.ExchangeCode(context.Background(), "client", "code-1", "https://console.test/integrations")
	require.NoError(t, err)
	require.Equal(t, "grant-1", grantID)
	grant, err := c.GetGrant(context.Background(), grantID)
	require.NoError(t, err)
	require.Equal(t, "ar@flex.test", grant.Email)
}
