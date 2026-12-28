package journal

import (
	"context"
	"time"

	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

// LineSum is the net of matching lines for one period, account, event type and group.
type LineSum struct {
	PeriodStart *time.Time // nil on the opening row (all periods before SumFilter.PeriodStart)
	Account     types.LedgerAccountKey
	EventType   types.JournalEventType // empty on the opening row
	CustomerID  *string                // set only when grouped by it
	ContractID  *string
	POBID       *string
	ProductID   *string
	Net         decimal.Decimal // credit − debit
}

// EntryLineSum is the net of one entry's lines on one account, POB, product and invoice line.
type EntryLineSum struct {
	EntryID           string
	EventType         types.JournalEventType
	EntryStatus       types.JournalEntryStatus
	SourceEntityType  types.RevRecEntityType
	SourceEntityID    string
	BusinessDate      time.Time
	Account           types.LedgerAccountKey
	POBID             string
	ProductID         string
	InvoiceLineItemID string
	Net               decimal.Decimal // credit − debit
	Debit             decimal.Decimal // the debit lines alone
}

// Repository persists journal entries and their lines. It saves what it is given; the journal service validates.
type Repository interface {
	// CreateWithLines saves the entries and their lines together; a posted idempotency key returns ErrAlreadyExists.
	CreateWithLines(ctx context.Context, entries ...*domainJournal.Entry) error
	Get(ctx context.Context, id string) (*domainJournal.Entry, error)
	List(ctx context.Context, filter *Filter) ([]*domainJournal.Entry, error)
	Count(ctx context.Context, filter *Filter) (int, error)
	// Currencies lists the currencies of published entries, most entries first.
	Currencies(ctx context.Context) ([]string, error)
	// ContractIDsPostedSince is every contract with a published entry created at or after since.
	ContractIDsPostedSince(ctx context.Context, since time.Time) ([]string, error)
	// SumLines nets matching lines per period, account, event type and group; earlier periods fold into one opening row.
	SumLines(ctx context.Context, f *SumFilter) ([]*LineSum, error)
	// SumEntryLines nets matching lines per entry, account and POB, oldest business date first, without loading entries.
	SumEntryLines(ctx context.Context, f *EntrySumFilter) ([]*EntryLineSum, error)
	// ReplaceLines gives each existing entry the lines it carries here; the entry rows keep their IDs.
	ReplaceLines(ctx context.Context, entries ...*domainJournal.Entry) error
	// SetLineProduct sets only the product on lines that name one of the invoice lines, in any entry of the invoices
	// and credit notes in sourceIDs. Contract lines (with a POB) are left alone.
	SetLineProduct(ctx context.Context, sourceIDs, invoiceLineItemIDs []string, productID string) error
	Delete(ctx context.Context, ids []string) error
}
