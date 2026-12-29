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
	"maps"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/email/emailtypes"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

const DefaultBaseURL = "https://api.us.nylas.com"

// maxRequestBytes is the most Nylas accepts in a JSON send, the whole request included; larger needs multipart.
const maxRequestBytes = 3 << 20

// maxEncodedAttachmentBytes leaves room under the request limit for the body, headers and addresses.
const maxEncodedAttachmentBytes = maxRequestBytes - 512<<10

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
	if err := ValidateBaseURL(cfg.BaseURL); err != nil {
		return nil, err
	}

	return &Client{cfg: cfg, httpClient: &http.Client{Timeout: 30 * time.Second, CheckRedirect: CheckRedirect}}, nil
}

// CheckRedirect holds every redirect to ValidateBaseURL, so a downgrade to plain HTTP cannot carry the credentials.
func CheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("nylas request stopped after 10 redirects")
	}

	return ValidateBaseURL(req.URL.String())
}

// TransportError is a failed Nylas round trip without the request URL, which carries the grant ID.
func TransportError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}

	return ierr.WithError(err).WithHint("Could not reach Nylas, try again shortly").Mark(ierr.ErrHTTPClient)
}

// ValidateBaseURL refuses a base URL that would send credentials in the clear: https, or http only to loopback.
func ValidateBaseURL(raw string) error {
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

// Header is one message header, as Nylas sends custom headers and returns a fetched message's headers.
type Header struct {
	Name  string `json:"name"`
	Value string `json:"value"`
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
	CustomHeaders    []Header         `json:"custom_headers,omitempty"`
}

// Message is the part of a Nylas message object the dunning inbox reads.
type Message struct {
	ID       string    `json:"id"`
	GrantID  string    `json:"grant_id"`
	ThreadID string    `json:"thread_id"`
	Subject  string    `json:"subject"`
	From     []Address `json:"from"`
	ReplyTo  []Address `json:"reply_to"`
	To       []Address `json:"to"`
	CC       []Address `json:"cc"`
	Date     int64     `json:"date"`
	Body     string    `json:"body"`
	Snippet  string    `json:"snippet"`
	// Folders are the message's folder (Microsoft, IMAP) or label (Google) ids; Google's sent label is "SENT".
	Folders []string `json:"folders"`
	// Headers is nil unless the message was fetched with its headers. IMAP and EWS mailboxes return only the headers
	// Nylas generates, so a custom header set at send time may be missing.
	Headers []Header `json:"headers"`
}

// Header is the trimmed value of the message's first header with the name, in any case.
func (m *Message) Header(name string) string {
	for _, h := range m.Headers {
		if strings.EqualFold(h.Name, name) {
			return strings.TrimSpace(h.Value)
		}
	}

	return ""
}

// InFolders reports whether the message is filed in any of the folder ids.
func (m *Message) InFolders(ids []string) bool {
	for _, f := range m.Folders {
		for _, id := range ids {
			if strings.EqualFold(f, id) {
				return true
			}
		}
	}

	return false
}

// Folder is a mailbox folder or label.
type Folder struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	SystemFolder bool     `json:"system_folder"`
	Attributes   []string `json:"attributes"`
}

// isSent reports the mailbox's own Sent folder: Google's SENT label, or the folder Microsoft and IMAP mark \Sent.
func (f Folder) isSent() bool {
	if strings.EqualFold(f.ID, "SENT") {
		return true
	}

	for _, a := range f.Attributes {
		if strings.EqualFold(a, `\Sent`) {
			return true
		}
	}

	return false
}

// sentFolderTTL is how long a grant's Sent folder ids are reused; they change only if the mailbox is rebuilt.
const sentFolderTTL = time.Hour

type sentFolders struct {
	ids       []string
	fetchedAt time.Time
}

var (
	sentFolderMu    sync.Mutex
	sentFolderCache = map[string]sentFolders{}
)

// IsSent reports a message the mailbox itself sent, as its provider filed it: in the grant's Sent folder. Unlike the
// From header, a sender outside the mailbox cannot set this. Google labels it SENT; Microsoft and IMAP use their own
// folder ids, which are looked up once per grant and cached.
func (c *Client) IsSent(ctx context.Context, msg *Message) (bool, error) {
	if msg.InFolders([]string{"SENT"}) {
		return true, nil
	}

	if len(msg.Folders) == 0 {
		return false, nil
	}

	ids, err := c.sentFolderIDs(ctx, msg.GrantID)
	if err != nil {
		return false, err
	}

	return msg.InFolders(ids), nil
}

func (c *Client) sentFolderIDs(ctx context.Context, grantID string) ([]string, error) {
	sentFolderMu.Lock()
	cached, ok := sentFolderCache[grantID]
	sentFolderMu.Unlock()
	if ok && time.Since(cached.fetchedAt) < sentFolderTTL {
		return cached.ids, nil
	}

	folders, err := c.ListFolders(ctx, grantID)
	if err != nil {
		return nil, err
	}

	ids := []string{}
	for _, f := range folders {
		if f.isSent() {
			ids = append(ids, f.ID)
		}
	}

	sentFolderMu.Lock()
	sentFolderCache[grantID] = sentFolders{ids: ids, fetchedAt: time.Now()}
	sentFolderMu.Unlock()
	return ids, nil
}

// maxFolderPages bounds the folder listing.
const maxFolderPages = 10

// ListFolders lists the grant's folders or labels. A listing past the page cap is an error, so a partial Sent set is
// never cached.
func (c *Client) ListFolders(ctx context.Context, grantID string) ([]Folder, error) {
	var folders []Folder
	cursor := ""
	for page := 0; page < maxFolderPages; page++ {
		query := url.Values{"limit": {"200"}}
		if cursor != "" {
			query.Set("page_token", cursor)
		}

		var result struct {
			Data       []Folder `json:"data"`
			NextCursor string   `json:"next_cursor"`
		}

		path := "/v3/grants/" + url.PathEscape(grantID) + "/folders?" + query.Encode()
		if err := c.do(ctx, http.MethodGet, path, nil, nil, &result); err != nil {
			return nil, err
		}

		folders = append(folders, result.Data...)

		cursor = result.NextCursor
		if cursor == "" {
			break
		}
	}

	if cursor != "" {
		return nil, ierr.NewErrorf("nylas folder listing exceeds %d pages", maxFolderPages).
			WithHint("The mailbox has too many folders to find its Sent folder").
			Mark(ierr.ErrServiceUnavailable)
	}

	return folders, nil
}

// Fits reports whether msg is within what Nylas accepts in one send, the whole request included.
func Fits(msg emailtypes.OutboundEmail) bool {
	req, err := newSendRequest(msg, "")
	return err == nil && requestFits(req)
}

func requestFits(req sendRequest) bool {
	encoded, err := json.Marshal(req)
	return err == nil && len(encoded) <= maxRequestBytes
}

func newSendRequest(msg emailtypes.OutboundEmail, replyToMessageID string) (sendRequest, error) {
	req := sendRequest{
		To:               addresses(msg.To),
		CC:               addresses(msg.CC),
		Subject:          msg.Subject,
		Body:             msg.HTML,
		ReplyToMessageID: replyToMessageID,
	}

	for _, name := range slices.Sorted(maps.Keys(msg.Headers)) {
		req.CustomHeaders = append(req.CustomHeaders, Header{Name: name, Value: msg.Headers[name]})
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
			return sendRequest{}, ierr.NewError("attachments too large").
				WithHintf("Attachments sent from a connected mailbox must total under %.1f MB", float64(MaxAttachmentBytes)/(1<<20)).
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

	return req, nil
}

// Send sends msg from the grant's mailbox. A replyToMessageID keeps the message in that message's thread.
// HTML is sent when present; plain text is escaped into HTML so line breaks survive.
func (c *Client) Send(ctx context.Context, grantID string, msg emailtypes.OutboundEmail, replyToMessageID string) (emailtypes.SendResult, error) {
	if grantID == "" {
		return emailtypes.SendResult{}, fmt.Errorf("nylas grant id is required")
	}

	req, err := newSendRequest(msg, replyToMessageID)
	if err != nil {
		return emailtypes.SendResult{}, err
	}
	// Nylas limits the whole request, so a long body can push an allowed attachment over.
	if !requestFits(req) {
		return emailtypes.SendResult{}, ierr.NewError("email too large").
			WithHint("The email and its attachments are over the 3 MB a connected mailbox can send").
			Mark(ierr.ErrValidation)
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

// GetMessage reads one message of a grant with its headers, used when a webhook carries a truncated message or no
// headers.
func (c *Client) GetMessage(ctx context.Context, grantID, messageID string) (*Message, error) {
	var result struct {
		Data Message `json:"data"`
	}

	path := "/v3/grants/" + url.PathEscape(grantID) + "/messages/" + url.PathEscape(messageID) + "?fields=include_headers"
	if err := c.do(ctx, http.MethodGet, path, nil, nil, &result); err != nil {
		return nil, err
	}

	return &result.Data, nil
}

// ThreadPage is one page of a thread's messages; NextCursor is empty on the last page.
type ThreadPage struct {
	Messages   []Message
	NextCursor string
}

// ListThreadMessagesPage reads one page of a grant's thread from pageToken; an empty token reads the first page.
func (c *Client) ListThreadMessagesPage(ctx context.Context, grantID, threadID, pageToken string) (*ThreadPage, error) {
	query := url.Values{"thread_id": {threadID}, "limit": {"50"}}
	if pageToken != "" {
		query.Set("page_token", pageToken)
	}

	var result struct {
		Data       []Message `json:"data"`
		NextCursor string    `json:"next_cursor"`
	}

	if err := c.do(ctx, http.MethodGet, "/v3/grants/"+url.PathEscape(grantID)+"/messages?"+query.Encode(), nil, nil, &result); err != nil {
		return nil, err
	}

	return &ThreadPage{Messages: result.Data, NextCursor: result.NextCursor}, nil
}

// RevokeGrant deletes a grant so Nylas stops syncing a disconnected mailbox. A grant already gone is not an error.
func (c *Client) RevokeGrant(ctx context.Context, grantID string) error {
	err := c.do(ctx, http.MethodDelete, "/v3/grants/"+url.PathEscape(grantID), nil, nil, nil)
	if ierr.IsNotFound(err) {
		return nil
	}

	return err
}

// AuthorizationURL is the Hosted Auth sign-in page for query.
func (c *Client) AuthorizationURL(query url.Values) string {
	return c.cfg.BaseURL + "/v3/connect/auth?" + query.Encode()
}

// ExchangeCode trades a Hosted Auth code for its grant ID. The API key is the client secret, sent in the body only.
func (c *Client) ExchangeCode(ctx context.Context, clientID, code, redirectURI string) (string, error) {
	body := map[string]string{
		"client_id": clientID, "client_secret": c.cfg.APIKey,
		"grant_type": "authorization_code", "code": code, "redirect_uri": redirectURI,
	}

	var out struct {
		GrantID string `json:"grant_id"`
	}

	if err := c.do(ctx, http.MethodPost, "/v3/connect/token", body, map[string]string{"Authorization": ""}, &out); err != nil {
		return "", err
	}

	if out.GrantID == "" {
		return "", fmt.Errorf("nylas returned no grant id")
	}

	return out.GrantID, nil
}

// Grant is the mailbox a grant reads and sends from.
type Grant struct {
	Email    string `json:"email"`
	Name     string `json:"name"`
	Provider string `json:"provider"`
}

// GetGrant reads the mailbox behind grantID.
func (c *Client) GetGrant(ctx context.Context, grantID string) (*Grant, error) {
	var out struct {
		Data Grant `json:"data"`
	}

	if err := c.do(ctx, http.MethodGet, "/v3/grants/"+url.PathEscape(grantID), nil, nil, &out); err != nil {
		return nil, err
	}

	if out.Data.Email == "" {
		return nil, fmt.Errorf("nylas grant has no email address")
	}

	return &out.Data, nil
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
		if v == "" {
			req.Header.Del(k)
			continue
		}

		req.Header.Set(k, v)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return TransportError(err)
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

// rateLimitedError marks a 429. Nylas caches the rejection against the idempotency key, so a retry needs a new key.
type rateLimitedError struct {
	retryAfter time.Duration
}

func (e *rateLimitedError) Error() string { return "nylas rate limited the request" }

// IsRateLimited reports whether Nylas definitively rejected the request with a 429, so nothing was sent.
func IsRateLimited(err error) bool {
	var rl *rateLimitedError
	return errors.As(err, &rl)
}

// RetryAfter is how long Nylas asked a rate-limited caller to wait, or zero when it did not say.
func RetryAfter(err error) time.Duration {
	var rl *rateLimitedError
	if errors.As(err, &rl) {
		return rl.retryAfter
	}

	return 0
}

// parseRetryAfter reads a Retry-After header in seconds or as an HTTP date.
func parseRetryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}

	if secs, err := strconv.Atoi(v); err == nil {
		return max(time.Duration(secs)*time.Second, 0)
	}

	if at, err := http.ParseTime(v); err == nil {
		return max(at.Sub(now), 0)
	}

	return 0
}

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
		rl := &rateLimitedError{retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())}
		err = ierr.WithError(rl).WithMessagef("nylas returned HTTP 429: %s", payload.Error.Message)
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
