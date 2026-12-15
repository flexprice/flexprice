package invoice

import (
	"time"

	"github.com/shopspring/decimal"
)

// InvoiceRequest is a batch of payments, each with the open invoices of its customer it may pay.
type InvoiceRequest struct {
	Items []*InvoiceQuery
}

// InvoiceQuery is one payment. Invoices are its customer's open invoices in every currency.
type InvoiceQuery struct {
	Amount    decimal.Decimal
	Currency  string
	Narration string
	Invoices  []*InvoiceRecord
}

// InvoiceRecord is an open invoice. DueDate is the date it is ordered by: the caller falls back to when it was
// finalized or created when it has no due date.
type InvoiceRecord struct {
	ID        string
	Number    string
	Remaining decimal.Decimal
	Currency  string
	DueDate   time.Time
}
