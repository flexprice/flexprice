// Package accounting is the rules of the books: the entries a document's events post, read from the document alone.
package accounting

import (
	"slices"
	"time"

	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/domain/journal"
	"github.com/flexprice/flexprice/internal/types"
)

// Event is something that happened to a document, e.g. invoice_finalized on an invoice.
type Event struct {
	Type     types.JournalEventType
	SourceID string
}

// Line is one amount of a document, after discounts and before tax. e.g. 100 of seats for April on an invoice.
type Line struct {
	// POBID is set on a contract; InvoiceLineItemID is the invoice line the amount is for.
	POBID             string
	InvoiceLineItemID string
	ProductID         string
	Amount            decimal.Decimal
	// The service period of an invoice's line; a line with none starts and ends when the invoice was finalized.
	PeriodStart time.Time
	PeriodEnd   time.Time
}

// sumByPOB adds up the lines of one POB, since a contract's deferred revenue is tracked by POB.
// e.g. seats 90 for April and seats 40 for an upgrade → seats 130.
func sumByPOB(lines []Line) []Line {
	var summed []Line
	for _, line := range lines {
		i := slices.IndexFunc(summed, func(s Line) bool { return line.POBID != "" && s.POBID == line.POBID })
		if i < 0 {
			summed = append(summed, line)
			continue
		}
		summed[i].Amount = summed[i].Amount.Add(line.Amount)
	}
	return summed
}

// journalLine names the line by its POB on a contract, and by its invoice line anywhere else.
func (l Line) journalLine(account types.LedgerAccountKey) *journal.LineBuilder {
	line := journal.NewLineBuilder(nil).WithAccount(account).WithProductID(l.ProductID)
	if l.POBID != "" {
		return line.WithPOBID(l.POBID)
	}
	return line.WithInvoiceLineItemID(l.InvoiceLineItemID)
}

type Document interface {
	// Entries are all the document's entries, in order; a reversal names the entry it undoes by key.
	Entries() []*journal.Entry
}

func debit(account types.LedgerAccountKey, amount decimal.Decimal) []*journal.Line {
	if amount.IsZero() {
		return nil
	}
	return []*journal.Line{journal.NewLineBuilder(nil).WithAccount(account).WithNet(amount.Neg()).Build()}
}

func credit(account types.LedgerAccountKey, amount decimal.Decimal) []*journal.Line {
	if amount.IsZero() {
		return nil
	}
	return []*journal.Line{journal.NewLineBuilder(nil).WithAccount(account).WithNet(amount).Build()}
}

func debitLines(account types.LedgerAccountKey, lines []Line) []*journal.Line {
	var posted []*journal.Line
	for _, line := range lines {
		if line.Amount.IsZero() {
			continue
		}
		posted = append(posted, line.journalLine(account).WithNet(line.Amount.Neg()).Build())
	}
	return posted
}

func creditLines(account types.LedgerAccountKey, lines []Line) []*journal.Line {
	var posted []*journal.Line
	for _, line := range lines {
		if line.Amount.IsZero() {
			continue
		}
		posted = append(posted, line.journalLine(account).WithNet(line.Amount).Build())
	}
	return posted
}
