package nylas

import "strings"

// Grant is the mailbox a grant reads and sends from.
type Grant struct {
	Email    string `json:"email"`
	Name     string `json:"name"`
	Provider string `json:"provider"`
}

type grantResponse struct {
	Data Grant `json:"data"`
}

type exchangeCodeRequest struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	GrantType    string `json:"grant_type"`
	Code         string `json:"code"`
	RedirectURI  string `json:"redirect_uri"`
}

type exchangeCodeResponse struct {
	GrantID string `json:"grant_id"`
}

type errorResponse struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// Address is a Nylas participant.
type Address struct {
	Name  string `json:"name,omitempty"`
	Email string `json:"email"`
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

// ThreadPage is one page of a thread's messages; NextCursor is empty on the last page.
type ThreadPage struct {
	Messages   []Message
	NextCursor string
}

// Folder is a mailbox folder or label.
type Folder struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	SystemFolder bool     `json:"system_folder"`
	Attributes   []string `json:"attributes"`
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

type sendResponse struct {
	Data sentMessage `json:"data"`
}

type sentMessage struct {
	ID       string `json:"id"`
	ThreadID string `json:"thread_id"`
}

type messageResponse struct {
	Data Message `json:"data"`
}

type messageListResponse struct {
	Data       []Message `json:"data"`
	NextCursor string    `json:"next_cursor"`
}

type folderListResponse struct {
	Data       []Folder `json:"data"`
	NextCursor string   `json:"next_cursor"`
}

// WebhookEvent is read first to choose the struct the body is decoded into.
type WebhookEvent struct {
	Type WebhookType `json:"type"`
}

// MessageWebhook is a message notification.
type MessageWebhook struct {
	Type WebhookType        `json:"type"`
	Data messageWebhookData `json:"data"`
}

type messageWebhookData struct {
	Object Message `json:"object"`
}

// GrantWebhook is a grant notification.
type GrantWebhook struct {
	Type WebhookType `json:"type"`
	// Time is when Nylas raised the notification, in Unix seconds; a redelivery keeps it.
	Time int64            `json:"time"`
	Data grantWebhookData `json:"data"`
}

type grantWebhookData struct {
	Object grantWebhookObject `json:"object"`
}

type grantWebhookObject struct {
	GrantID string `json:"grant_id"`
}
