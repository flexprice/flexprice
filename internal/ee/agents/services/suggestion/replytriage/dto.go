package replytriage

import (
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/shopspring/decimal"
)

// ReplyTriageRequest is one customer reply with its thread and the invoice it is about.
type ReplyTriageRequest struct {
	Invoice InvoiceContext
	// Messages is the thread oldest first; the last one is the customer reply to read.
	Messages []*ThreadMessage
	// Today is the current instant; TimeZone (IANA, default UTC) is the customer's, for resolving relative dates.
	Today    time.Time
	TimeZone string
	// SignOff is the name the AR team's replies are signed with, as reminders are; empty uses "Accounts Receivable".
	SignOff string
}

type InvoiceContext struct {
	Number          string
	CustomerName    string
	Currency        string
	AmountRemaining decimal.Decimal
	DueDate         *time.Time
}

type ThreadMessage struct {
	Inbound bool
	From    string
	Subject string
	SentAt  time.Time
	Body    string
}

func (r *ReplyTriageRequest) validate() error {
	if r == nil || len(r.Messages) == 0 || r.Messages[len(r.Messages)-1] == nil || !r.Messages[len(r.Messages)-1].Inbound {
		return ierr.NewError("reply triage needs the customer reply to read").
			WithHint("Pass the thread with the customer's reply last").
			Mark(ierr.ErrValidation)
	}
	return nil
}

func (r *ReplyTriageRequest) newest() *ThreadMessage {
	return r.Messages[len(r.Messages)-1]
}

// location is the customer's time zone, UTC when unset or unknown.
func (r *ReplyTriageRequest) location() *time.Location {
	if loc, err := time.LoadLocation(r.TimeZone); err == nil && r.TimeZone != "" {
		return loc
	}
	return time.UTC
}

// modelOutput is the strict JSON the model answers with; outputSchema is its schema.
type modelOutput struct {
	Intent     string          `json:"intent"`
	Confidence int             `json:"confidence"`
	Quote      string          `json:"quote"`
	Reason     string          `json:"reason"`
	Extracted  modelExtracted  `json:"extracted"`
	DraftReply modelDraftReply `json:"draft_reply"`
}

type modelExtracted struct {
	PromisedDate      *string        `json:"promised_date"`
	PromisedAmount    *string        `json:"promised_amount"`
	Tranches          []modelTranche `json:"tranches"`
	ClaimedPaymentRef *string        `json:"claimed_payment_ref"`
	DisputeCategory   *string        `json:"dispute_category"`
	NewContact        *modelContact  `json:"new_contact"`
}

type modelTranche struct {
	Amount string `json:"amount"`
	Date   string `json:"date"`
}

type modelContact struct {
	Name           string `json:"name"`
	Email          string `json:"email"`
	Role           string `json:"role"`
	ReplacePrimary bool   `json:"replace_primary"`
}

type modelDraftReply struct {
	Subject string `json:"subject"`
	Body    string `json:"body"`
}
