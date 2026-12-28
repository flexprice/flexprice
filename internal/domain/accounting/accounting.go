// Package accounting is the rules of the books: the entries a document's events post, read from the document alone.
package accounting

import (
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/domain/journal"
	"github.com/flexprice/flexprice/internal/types"
)

// Event is something that happened to a document, e.g. invoice_finalized on an invoice.
type Event struct {
	Type     types.JournalEventType
	SourceID string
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

func debitLines(account types.LedgerAccountKey, lines []*journal.Line) []*journal.Line {
	var posted []*journal.Line
	for _, line := range lines {
		if line.Net().IsZero() {
			continue
		}
		posted = append(posted, journal.NewLineBuilder(line).WithAccount(account).WithNet(line.Net().Neg()).Build())
	}
	return posted
}

func creditLines(account types.LedgerAccountKey, lines []*journal.Line) []*journal.Line {
	var posted []*journal.Line
	for _, line := range lines {
		if line.Net().IsZero() {
			continue
		}
		posted = append(posted, journal.NewLineBuilder(line).WithAccount(account).Build())
	}
	return posted
}
