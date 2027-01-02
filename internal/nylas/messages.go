package nylas

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"maps"
	"mime"
	"net/http"
	"net/mail"
	"net/url"
	"path/filepath"
	"slices"
	"strings"

	"github.com/flexprice/flexprice/internal/email/emailtypes"
	ierr "github.com/flexprice/flexprice/internal/errors"
)

// maxRequestBytes is the most Nylas accepts in a JSON send, the whole request included; larger needs multipart.
const maxRequestBytes = 3 << 20

// maxEncodedAttachmentBytes leaves room under the request limit for the body, headers and addresses.
const maxEncodedAttachmentBytes = maxRequestBytes - 512<<10

// MaxAttachmentBytes is the raw attachment size that stays under the encoded limit once base64 adds a third.
const MaxAttachmentBytes = maxEncodedAttachmentBytes / 4 * 3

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
			Filename:    a.Filename,
			ContentType: contentType,
			Content:     base64.StdEncoding.EncodeToString(a.Content),
		})
	}

	return req, nil
}

func (c *client) Send(ctx context.Context, grantID string, msg emailtypes.OutboundEmail, replyToMessageID string) (emailtypes.SendResult, error) {
	if grantID == "" {
		return emailtypes.SendResult{}, ierr.NewError("nylas grant id is required").Mark(ierr.ErrValidation)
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

	headers := map[string]string{}
	if msg.IdempotencyKey != "" {
		headers["Idempotency-Key"] = msg.IdempotencyKey
	}

	var out sendResponse
	if err := c.do(ctx, http.MethodPost, "/v3/grants/"+url.PathEscape(grantID)+"/messages/send", req, headers, &out); err != nil {
		return emailtypes.SendResult{}, err
	}

	if out.Data.ID == "" || out.Data.ThreadID == "" {
		return emailtypes.SendResult{}, ierr.NewError("nylas send response omitted message or thread id").Mark(ierr.ErrHTTPClient)
	}

	return emailtypes.SendResult{ProviderMessageID: out.Data.ID, ProviderThreadID: out.Data.ThreadID}, nil
}

func (c *client) GetMessage(ctx context.Context, grantID, messageID string) (*Message, error) {
	var out messageResponse

	path := "/v3/grants/" + url.PathEscape(grantID) + "/messages/" + url.PathEscape(messageID) + "?fields=include_headers"
	if err := c.do(ctx, http.MethodGet, path, nil, nil, &out); err != nil {
		return nil, err
	}

	return &out.Data, nil
}

func (c *client) ListThreadMessagesPage(ctx context.Context, grantID, threadID, pageToken string) (*ThreadPage, error) {
	query := url.Values{"thread_id": {threadID}, "limit": {"50"}}
	if pageToken != "" {
		query.Set("page_token", pageToken)
	}

	var out messageListResponse
	if err := c.do(ctx, http.MethodGet, "/v3/grants/"+url.PathEscape(grantID)+"/messages?"+query.Encode(), nil, nil, &out); err != nil {
		return nil, err
	}

	return &ThreadPage{Messages: out.Data, NextCursor: out.NextCursor}, nil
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
