// Package nylas sends and reads mail through mailboxes connected with Nylas v3 grants.
package nylas

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/email/emailtypes"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

const DefaultBaseURL = "https://api.us.nylas.com"

// maxEncodedAttachmentBytes is the most base64 attachment data Nylas accepts in a JSON send; larger needs multipart.
const maxEncodedAttachmentBytes = 3 << 20

// MaxAttachmentBytes is the raw attachment size that stays under the encoded limit once base64 adds a third.
const MaxAttachmentBytes = maxEncodedAttachmentBytes / 4 * 3

type Config struct {
	APIKey  string
	BaseURL string
}

type Client struct {
	cfg        Config
	httpClient *http.Client
}

func New(cfg Config) (*Client, error) {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, fmt.Errorf("nylas API key is not configured")
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = DefaultBaseURL
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if err := validateBaseURL(cfg.BaseURL); err != nil {
		return nil, err
	}
	return &Client{cfg: cfg, httpClient: &http.Client{Timeout: 30 * time.Second}}, nil
}

// validateBaseURL keeps the API key on HTTPS; plain HTTP is allowed only for a loopback test server.
func validateBaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("nylas base URL %q is not a valid URL", raw)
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
	return fmt.Errorf("nylas base URL must use https")
}

func (c *Client) Name() types.EmailProvider { return types.EmailProviderNylas }

// Address is a Nylas participant.
type Address struct {
	Name  string `json:"name,omitempty"`
	Email string `json:"email"`
}

type sendAttachment struct {
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	Content     string `json:"content"`
}

type sendRequest struct {
	From             []Address        `json:"from,omitempty"`
	To               []Address        `json:"to"`
	CC               []Address        `json:"cc,omitempty"`
	ReplyTo          []Address        `json:"reply_to,omitempty"`
	Subject          string           `json:"subject"`
	Body             string           `json:"body"`
	ReplyToMessageID string           `json:"reply_to_message_id,omitempty"`
	Attachments      []sendAttachment `json:"attachments,omitempty"`
}

// Message is the part of a Nylas message object the dunning inbox reads.
type Message struct {
	ID       string    `json:"id"`
	GrantID  string    `json:"grant_id"`
	ThreadID string    `json:"thread_id"`
	Subject  string    `json:"subject"`
	From     []Address `json:"from"`
	To       []Address `json:"to"`
	CC       []Address `json:"cc"`
	Date     int64     `json:"date"`
	Body     string    `json:"body"`
	Snippet  string    `json:"snippet"`
	// Folders are the message's folder (Microsoft) or label (Google) ids; Google's sent label is "SENT".
	Folders []string `json:"folders"`
}

// InSentFolder reports a message the mailbox itself sent, as its provider filed it. Unlike the From header, a
// sender outside the mailbox cannot set this.
func (m *Message) InSentFolder() bool {
	for _, f := range m.Folders {
		if strings.EqualFold(f, "SENT") {
			return true
		}
	}
	return false
}

// Send sends msg from the grant's mailbox. A replyToMessageID keeps the message in that message's thread.
// HTML is sent when present; plain text is escaped into HTML so line breaks survive.
func (c *Client) Send(ctx context.Context, grantID string, msg emailtypes.OutboundEmail, replyToMessageID string) (emailtypes.SendResult, error) {
	if grantID == "" {
		return emailtypes.SendResult{}, fmt.Errorf("nylas grant id is required")
	}
	req := sendRequest{
		To:               addresses(msg.To),
		CC:               addresses(msg.CC),
		Subject:          msg.Subject,
		Body:             msg.HTML,
		ReplyToMessageID: replyToMessageID,
	}
	if req.Body == "" {
		req.Body = TextToHTML(msg.Text)
	}
	if from := parseAddress(msg.From); from.Email != "" {
		req.From = []Address{from}
	}
	if replyTo := parseAddress(msg.ReplyTo); replyTo.Email != "" {
		req.ReplyTo = []Address{replyTo}
	}
	size := 0
	for _, a := range msg.Attachments {
		size += len(a.Content)
		if size > MaxAttachmentBytes {
			return emailtypes.SendResult{}, ierr.NewError("attachments too large").
				WithHint("Attachments sent from a connected mailbox must total under 2.25 MB").
				Mark(ierr.ErrValidation)
		}
		contentType := mime.TypeByExtension(filepath.Ext(a.Filename))
		if contentType == "" {
			contentType = http.DetectContentType(a.Content)
		}
		req.Attachments = append(req.Attachments, sendAttachment{
			Filename: a.Filename, ContentType: contentType, Content: base64.StdEncoding.EncodeToString(a.Content),
		})
	}

	var result struct {
		Data struct {
			ID       string `json:"id"`
			ThreadID string `json:"thread_id"`
		} `json:"data"`
	}
	headers := map[string]string{}
	if msg.IdempotencyKey != "" {
		headers["Idempotency-Key"] = msg.IdempotencyKey
	}
	if err := c.do(ctx, http.MethodPost, "/v3/grants/"+url.PathEscape(grantID)+"/messages/send", req, headers, &result); err != nil {
		return emailtypes.SendResult{}, err
	}
	if result.Data.ID == "" || result.Data.ThreadID == "" {
		return emailtypes.SendResult{}, fmt.Errorf("nylas send response omitted message or thread id")
	}
	return emailtypes.SendResult{ProviderMessageID: result.Data.ID, ProviderThreadID: result.Data.ThreadID}, nil
}

// GetMessage reads one message of a grant, used when a webhook only carries a truncated message.
func (c *Client) GetMessage(ctx context.Context, grantID, messageID string) (*Message, error) {
	var result struct {
		Data Message `json:"data"`
	}
	path := "/v3/grants/" + url.PathEscape(grantID) + "/messages/" + url.PathEscape(messageID)
	if err := c.do(ctx, http.MethodGet, path, nil, nil, &result); err != nil {
		return nil, err
	}
	return &result.Data, nil
}

// RevokeGrant deletes a grant so Nylas stops syncing a disconnected mailbox. A grant already gone is not an error.
func (c *Client) RevokeGrant(ctx context.Context, grantID string) error {
	err := c.do(ctx, http.MethodDelete, "/v3/grants/"+url.PathEscape(grantID), nil, nil, nil)
	if ierr.IsNotFound(err) {
		return nil
	}
	return err
}

func (c *Client) do(ctx context.Context, method, path string, body any, headers map[string]string, out any) error {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.cfg.BaseURL+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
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

// errRateLimited marks a 429. Nylas caches the rejection against the idempotency key, so a retry needs a new key.
var errRateLimited = errors.New("nylas rate limited the request")

// IsRateLimited reports whether Nylas definitively rejected the request with a 429, so nothing was sent.
func IsRateLimited(err error) bool { return errors.Is(err, errRateLimited) }

// statusError maps a Nylas error response: 404 is not found, other 4xx except 429 cannot succeed on retry.
func statusError(resp *http.Response) error {
	var payload struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&payload)
	err := ierr.NewErrorf("nylas returned HTTP %d: %s", resp.StatusCode, payload.Error.Message)
	if resp.StatusCode == http.StatusTooManyRequests {
		err = ierr.WithError(errRateLimited).WithMessagef("nylas returned HTTP 429: %s", payload.Error.Message)
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return err.WithHint("The mailbox or message was not found at Nylas").Mark(ierr.ErrNotFound)
	case resp.StatusCode == http.StatusConflict && payload.Error.Type == "api.concurrent_idempotent_request":
		// The same idempotency key is still in flight at Nylas; retrying later is safe.
		return err.WithHint("This email is already being sent, try again shortly").Mark(ierr.ErrServiceUnavailable)
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return err.WithHint("The connected mailbox needs to be reconnected").Mark(ierr.ErrInvalidOperation)
	case resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests:
		return err.WithHint("The mailbox provider rejected the email").Mark(ierr.ErrValidation)
	}
	return err.WithHint("Nylas is unavailable, try again shortly").Mark(ierr.ErrServiceUnavailable)
}

// VerifyWebhookSignature checks the hex HMAC-SHA256 Nylas puts in X-Nylas-Signature over the raw body.
func VerifyWebhookSignature(body []byte, signature, secret string) bool {
	if secret == "" || signature == "" {
		return false
	}
	got, err := hex.DecodeString(strings.TrimSpace(signature))
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return hmac.Equal(got, mac.Sum(nil))
}

func addresses(emails []string) []Address {
	out := make([]Address, 0, len(emails))
	for _, e := range emails {
		if a := parseAddress(e); a.Email != "" {
			out = append(out, a)
		}
	}
	return out
}

// parseAddress reads "Name <email>" or a bare address.
func parseAddress(s string) Address {
	s = strings.TrimSpace(s)
	if s == "" {
		return Address{}
	}
	if a, err := mail.ParseAddress(s); err == nil {
		return Address{Name: a.Name, Email: a.Address}
	}
	return Address{Email: s}
}
