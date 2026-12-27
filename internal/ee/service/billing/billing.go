// Package billing is where accounting reads its documents from: Flexprice's own billing today.
package billing

import (
	"context"
	"time"

	domainAccounting "github.com/flexprice/flexprice/internal/domain/accounting"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
)

type BillingAccountingService interface {
	// Load reads the events' documents by ID; a draft, or a document of an archived subscription, is left out.
	// failed is the documents that cannot be posted, by ID. e.g. a contract line with no performance obligation.
	Load(ctx context.Context, events []domainAccounting.Event) (documents map[string]domainAccounting.Document, failed map[string]error, err error)
	// EventsSince is the events of every document in the scope changed since `since`; zero is every document.
	EventsSince(ctx context.Context, since time.Time, scope domainJournal.Scope) ([]domainAccounting.Event, error)
}
