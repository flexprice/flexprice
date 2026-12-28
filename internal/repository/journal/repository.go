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

// Repository persists immutable journal entries and their lines.
type Repository interface {
	// CreateWithLines saves the entry and lines; a posted idempotency key returns ErrAlreadyExists.
	CreateWithLines(ctx context.Context, e *domainJournal.Entry) error
	// GetIDByIdempotencyKey returns the ID of the entry posted under the key.
	GetIDByIdempotencyKey(ctx context.Context, key string) (string, error)
	// Get returns the entry with its lines.
	Get(ctx context.Context, id string) (*domainJournal.Entry, error)
	// List returns the matching entries with their lines.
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
	// UpdatePreviewLines sets the direction and amount of a preview entry's lines, matched by ID; any other entry fails.
	UpdatePreviewLines(ctx context.Context, entryID string, lines []*domainJournal.Line) error
	// SetLineProduct sets only the product on lines that name one of the invoice lines, in any entry of the invoices
	// and credit notes in sourceIDs, finalized ones included. Contract lines (with a POB) are left alone.
	SetLineProduct(ctx context.Context, sourceIDs, invoiceLineItemIDs []string, productID string) error
	// SoftDeleteNonFinalized soft-deletes the given entries and their lines; fails if any entry is finalized.
	SoftDeleteNonFinalized(ctx context.Context, ids []string) error
	// MarkFinalized transitions all published draft entries in periodID to finalized.
	MarkFinalized(ctx context.Context, periodID string) error
}
