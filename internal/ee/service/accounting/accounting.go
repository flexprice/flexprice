// Package accounting keeps the books: billing gives the documents, their rules give the entries, the journal stores them.
package accounting

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/samber/lo"

	domainAccounting "github.com/flexprice/flexprice/internal/domain/accounting"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	billingsvc "github.com/flexprice/flexprice/internal/ee/service/billing"
	journalsvc "github.com/flexprice/flexprice/internal/ee/service/journal"
	revrecsvc "github.com/flexprice/flexprice/internal/ee/service/revrec"
	"github.com/flexprice/flexprice/internal/postgres"
	journalRepo "github.com/flexprice/flexprice/internal/repository/journal"
	"github.com/flexprice/flexprice/internal/types"
)

// e.g. the daily run: a week's events, Scope{EnvironmentID: "env_1"}, Since a week ago.
type HandleEventsRequest struct {
	Events []domainAccounting.Event
	// Scope is empty for a live change, which recalculates the one document's contract or invoice.
	Scope domainJournal.Scope
	// Since narrows an environment's revenue to what may have changed since it.
	Since time.Time
}

type AccountingService interface {
	// HandleEvents posts the events' entries, then recalculates revenue once, after the entries are committed.
	HandleEvents(ctx context.Context, req HandleEventsRequest) error
}

type accountingService struct {
	db      postgres.IClient
	journal journalsvc.JournalService
	billing billingsvc.BillingAccountingService
	revenue revrecsvc.RevenueRecognitionService
}

func NewAccountingService(db postgres.IClient, journal journalsvc.JournalService, billing billingsvc.BillingAccountingService, revenue revrecsvc.RevenueRecognitionService) AccountingService {
	return &accountingService{db: db, journal: journal, billing: billing, revenue: revenue}
}

const documentsPerPost = 500

func (s *accountingService) HandleEvents(ctx context.Context, req HandleEventsRequest) error {
	ofCreditNotes, err := s.billing.CreditNoteEventsOfVoided(ctx, req.Events)
	if err != nil {
		return err
	}
	eventsByDocument := lo.GroupBy(slices.Concat(req.Events, ofCreditNotes), func(e domainAccounting.Event) string { return e.SourceID })
	documentIDs := lo.Keys(eventsByDocument)
	slices.Sort(documentIDs)

	revenueScope := req.Scope
	var errs []error
	for _, batch := range lo.Chunk(documentIDs, documentsPerPost) {
		documents, failed, err := s.post(ctx, batch, eventsByDocument)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, documentID := range batch {
			if failure, found := failed[documentID]; found {
				errs = append(errs, fmt.Errorf("document %s: %w: %w", documentID, domainJournal.ErrUnitFailed, failure))
			}
		}
		if !req.Scope.IsEmpty() {
			continue
		}
		for _, document := range documents {
			if scope := revenueScopeOf(document); !scope.IsEmpty() {
				revenueScope = scope
			}
		}
	}

	if revenueScope.IsEmpty() {
		return errors.Join(errs...)
	}
	// The entries were only just committed, so the run reads the writer.
	errs = append(errs, s.revenue.RunRecognition(types.WithForceWriter(ctx), revrecsvc.RecognitionRunRequest{Since: req.Since, Scope: revenueScope}))
	return errors.Join(errs...)
}

// revenueScopeOf is the revenue a live change of the document recalculates.
// e.g. a payment, a refund or a one-off invoice changes no revenue, so its scope is empty.
func revenueScopeOf(document domainAccounting.Document) domainJournal.Scope {
	switch d := document.(type) {
	case domainAccounting.Invoice:
		if d.ContractID != "" {
			return domainJournal.Scope{ContractID: d.ContractID}
		}
		if len(d.EarnedOverTimeLines) > 0 {
			return domainJournal.Scope{InvoiceID: d.ID}
		}
	case domainAccounting.CreditNote:
		if d.ContractID != "" {
			return domainJournal.Scope{ContractID: d.ContractID}
		}
		if len(d.EarnedOverTimeLines) > 0 {
			return domainJournal.Scope{InvoiceID: d.InvoiceID}
		}
	}
	return domainJournal.Scope{}
}

// post writes one batch in one transaction. failed is the documents left out, by ID; their existing entries stay.
// e.g. 500 invoices, 2 of them with a line that has no performance obligation: 498 are written, 2 are in failed.
func (s *accountingService) post(ctx context.Context, documentIDs []string, eventsByDocument map[string][]domainAccounting.Event) (map[string]domainAccounting.Document, map[string]error, error) {
	var documents map[string]domainAccounting.Document
	var failed map[string]error
	err := s.db.WithTx(ctx, func(ctx context.Context) error {
		// One caller at a time per document, so an older read cannot overwrite a newer one.
		var events []domainAccounting.Event
		var lockKeys []string
		for _, documentID := range documentIDs {
			lockKeys = append(lockKeys, "accounting:document:"+documentID)
			events = append(events, eventsByDocument[documentID]...)
		}
		if err := s.db.LockWithWait(ctx, postgres.LockRequest{Keys: lockKeys}); err != nil {
			return err
		}

		var err error
		if documents, failed, err = s.billing.Load(ctx, events); err != nil {
			return err
		}

		// The revenue entries of the same invoice are not the document's own, and stay.
		own := &journalRepo.Filter{}
		for _, event := range events {
			own.EventTypes = append(own.EventTypes, event.Type)
		}
		var entries []*domainJournal.Entry
		var removedIDs []string
		for _, documentID := range documentIDs {
			if failed[documentID] != nil {
				continue
			}
			document, loaded := documents[documentID]
			if !loaded {
				removedIDs = append(removedIDs, documentID)
				continue
			}

			documentEntries := document.Entries()
			if err := validateEntries(documentEntries); err != nil {
				failed[documentID] = err
				delete(documents, documentID)
				continue
			}
			own.SourceEntityIDs = append(own.SourceEntityIDs, documentID)
			entries = append(entries, documentEntries...)
		}

		// e.g. an invoice whose subscription was archived: its billing and revenue entries are removed.
		if len(removedIDs) > 0 {
			if err := s.journal.Post(ctx, &journalRepo.Filter{SourceEntityIDs: removedIDs}, nil); err != nil {
				return err
			}
		}
		// An empty filter would match the whole environment.
		if len(entries) == 0 {
			return nil
		}
		for _, entry := range entries {
			own.EventTypes = append(own.EventTypes, entry.EventType())
		}
		own.EventTypes = lo.Uniq(own.EventTypes)
		return s.journal.Post(ctx, own, entries)
	})
	if err != nil {
		return nil, nil, err
	}
	return documents, failed, nil
}

func validateEntries(entries []*domainJournal.Entry) error {
	for _, entry := range entries {
		if len(entry.Lines()) == 0 {
			continue
		}
		if err := domainJournal.ValidateEntry(entry.Lines()); err != nil {
			return err
		}
	}
	return nil
}
