// Package nylas sends and reads mail through mailboxes connected with Nylas v3 grants.
package nylas

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/email/emailtypes"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
)

const defaultBaseURL = "https://api.us.nylas.com"

// Client is the Nylas API the connected mailboxes use.
type Client interface {
	// AuthorizationURL is the Hosted Auth sign-in page for query.
	AuthorizationURL(query url.Values) string

	// ExchangeCode trades a Hosted Auth code for its grant ID.
	ExchangeCode(ctx context.Context, clientID, code, redirectURI string) (string, error)

	// GetGrant reads the mailbox behind grantID.
	GetGrant(ctx context.Context, grantID string) (*Grant, error)

	// RevokeGrant deletes a grant so Nylas stops syncing a disconnected mailbox. A grant already gone is not an error.
	RevokeGrant(ctx context.Context, grantID string) error

	// Send sends msg from the grant's mailbox. A replyToMessageID keeps the message in that message's thread. HTML is
	// sent when present; plain text is escaped into HTML so line breaks survive.
	Send(ctx context.Context, grantID string, msg emailtypes.OutboundEmail, replyToMessageID string) (emailtypes.SendResult, error)

	// GetMessage reads one message of a grant with its headers, used when a webhook carries a truncated message or no
	// headers.
	GetMessage(ctx context.Context, grantID, messageID string) (*Message, error)

	// ListThreadMessagesPage reads one page of a grant's thread from pageToken; an empty token reads the first page.
	ListThreadMessagesPage(ctx context.Context, grantID, threadID, pageToken string) (*ThreadPage, error)

	// IsSent reports a message the mailbox itself sent, as its provider filed it: in the grant's Sent folder. Unlike
	// the From header, a sender outside the mailbox cannot set this.
	IsSent(ctx context.Context, msg *Message) (bool, error)
}

type client struct {
	apiKey     string
	baseURL    string
	httpClient *http.Client
}

// NewClient builds the client connected mailboxes use. Without a valid Nylas configuration it returns nil, so mailbox
// operations report that Nylas is not configured while the rest of the server still starts.
func NewClient(cfg *config.Configuration, log *logger.Logger) Client {
	nylasCfg := cfg.Email.Nylas
	if strings.TrimSpace(nylasCfg.APIKey) == "" {
		return nil
	}

	baseURL := nylasCfg.BaseURL
	if baseURL == "" {
		baseURL = defaultBaseURL
	}

	baseURL = strings.TrimRight(baseURL, "/")
	if err := ValidateBaseURL(baseURL); err != nil {
		log.Error(context.Background(), "nylas is configured but invalid; connected mailboxes are off", "error", err)
		return nil
	}

	// A non-https redirect URL only stops new connections (MailboxService.StartOAuth); connected mailboxes keep working.
	if redirectURL := nylasCfg.RedirectURL; redirectURL != "" {
		if err := ValidateBaseURL(redirectURL); err != nil {
			log.Error(context.Background(), "nylas redirect_url must use https; new mailboxes cannot connect", "error", err)
		}
	}

	return &client{
		apiKey:     nylasCfg.APIKey,
		baseURL:    baseURL,
		httpClient: &http.Client{Timeout: 30 * time.Second, CheckRedirect: checkRedirect},
	}
}

// checkRedirect holds every redirect to ValidateBaseURL, so a downgrade to plain HTTP cannot carry the credentials.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return ierr.NewError("nylas request stopped after 10 redirects").Mark(ierr.ErrHTTPClient)
	}

	// The refusal is the provider's failure, so the URL check's validation mark stays out of its cause chain.
	if err := ValidateBaseURL(req.URL.String()); err != nil {
		return ierr.NewError("nylas redirected to a URL that would send credentials in the clear").Mark(ierr.ErrHTTPClient)
	}

	return nil
}

// ValidateBaseURL refuses a base URL that would send credentials in the clear: https, or http only to loopback.
func ValidateBaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ierr.NewErrorf("nylas base URL %q is not a valid URL", raw).Mark(ierr.ErrValidation)
	}

	if u.Scheme == "https" {
		return nil
	}

	if u.Scheme == "http" {
		host := u.Hostname()
		if host == "localhost" {
			return nil
		}

		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return nil
		}
	}

	return ierr.NewError("nylas base URL must use https").Mark(ierr.ErrValidation)
}

func (c *client) do(ctx context.Context, method, path string, body any, headers map[string]string, out any) error {
	var reader io.Reader

	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}

		reader = bytes.NewReader(data)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return err
	}

	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Accept", "application/json")

	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	for k, v := range headers {
		if v == "" {
			req.Header.Del(k)
			continue
		}

		req.Header.Set(k, v)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		// The request URL carries the grant ID, so the error leaves it out.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}

		return ierr.WithError(err).WithHint("Could not reach Nylas, try again shortly").Mark(ierr.ErrHTTPClient)
	}

	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return statusError(resp)
	}

	if out == nil {
		return nil
	}

	return json.NewDecoder(resp.Body).Decode(out)
}
