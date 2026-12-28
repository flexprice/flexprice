package testutil

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/domain/accountingperiod"
	"github.com/flexprice/flexprice/internal/domain/journal"
	ierr "github.com/flexprice/flexprice/internal/errors"
	accountingPeriodRepo "github.com/flexprice/flexprice/internal/repository/accountingperiod"
	journalRepo "github.com/flexprice/flexprice/internal/repository/journal"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// InMemoryJournalStore implements journalRepo.Repository.
type InMemoryJournalStore struct {
	*InMemoryStore[*journal.Entry]
	// keys mirrors the idempotency key unique index.
	keys *InMemoryStore[string]
	// owners holds each entry's tenant and environment, which the domain entry does not carry.
	owners *InMemoryStore[string]
	// periods resolves an entry's period start for SumLines.
	periods *InMemoryAccountingPeriodStore
}

func NewInMemoryJournalStore(periods *InMemoryAccountingPeriodStore) *InMemoryJournalStore {
	return &InMemoryJournalStore{
		InMemoryStore: NewInMemoryStore[*journal.Entry](),
		keys:          NewInMemoryStore[string](),
		owners:        NewInMemoryStore[string](),
		periods:       periods,
	}
}

func (s *InMemoryJournalStore) CreateWithLines(ctx context.Context, e *journal.Entry) error {
	if err := e.EntryStatus().Validate(); err != nil {
		return err
	}
	if err := journal.ValidateEntry(e.Lines()); err != nil {
		return err
	}
	if e.IdempotencyKey() != "" {
		if err := s.keys.Create(ctx, s.key(ctx, e.IdempotencyKey()), e.ID()); err != nil {
			return err
		}
	}
	if err := s.owners.Create(ctx, e.ID(), s.key(ctx, "")); err != nil {
		return err
	}
	return s.InMemoryStore.Create(ctx, e.ID(), journal.NewBuilder(e).Build())
}

// owned mirrors the tenant and environment filter every Postgres query applies.
func (s *InMemoryJournalStore) owned(ctx context.Context, id string) bool {
	owner, err := s.owners.Get(ctx, id)
	return err == nil && owner == s.key(ctx, "")
}

func (s *InMemoryJournalStore) SoftDeleteNonFinalized(ctx context.Context, ids []string) error {
	ids = lo.Filter(ids, func(id string, _ int) bool { return s.owned(ctx, id) })
	for _, id := range ids {
		e, err := s.InMemoryStore.Get(ctx, id)
		if err != nil {
			continue
		}
		if e.EntryStatus() == types.JournalEntryStatusFinalized {
			return ierr.NewError("cannot delete finalized journal entries").
				WithHint("Finalized journal entries are immutable").
				Mark(ierr.ErrValidation)
		}
	}
	for _, id := range ids {
		_ = s.InMemoryStore.Delete(ctx, id)
	}
	return nil
}

func (s *InMemoryJournalStore) SumEntryLines(ctx context.Context, f *journalRepo.EntrySumFilter) ([]*journalRepo.EntryLineSum, error) {
	entries, err := s.List(ctx, &journalRepo.Filter{
		QueryFilter:      types.NewNoLimitQueryFilter(),
		EntryStatuses:    f.EntryStatuses,
		SourceEntityType: f.SourceEntityType,
		SourceEntityIDs:  f.SourceEntityIDs,
		CustomerIDs:      f.CustomerIDs,
	})
	if err != nil {
		return nil, err
	}
	entries = lo.Filter(entries, func(e *journal.Entry, _ int) bool {
		return s.owned(ctx, e.ID()) && (f.Currency == "" || e.Currency() == f.Currency)
	})
	slices.SortStableFunc(entries, func(a, b *journal.Entry) int { return a.BusinessDate().Compare(b.BusinessDate()) })

	var sums []*journalRepo.EntryLineSum
	for _, e := range entries {
		byKey := map[string]*journalRepo.EntryLineSum{}
		for _, l := range e.Lines() {
			if (len(f.POBIDs) > 0 && !lo.Contains(f.POBIDs, l.POBID())) || (len(f.Accounts) > 0 && !lo.Contains(f.Accounts, l.Account())) {
				continue
			}
			key := string(l.Account()) + ":" + l.POBID() + ":" + l.ProductID() + ":" + l.InvoiceLineItemID()
			sum, ok := byKey[key]
			if !ok {
				sum = &journalRepo.EntryLineSum{EntryID: e.ID(), EventType: e.EventType(), EntryStatus: e.EntryStatus(),
					SourceEntityType: e.SourceEntityType(), SourceEntityID: e.SourceEntityID(), BusinessDate: e.BusinessDate(),
					Account: l.Account(), POBID: l.POBID(), ProductID: l.ProductID(), InvoiceLineItemID: l.InvoiceLineItemID()}
				byKey[key] = sum
				sums = append(sums, sum)
			}
			sum.Net = sum.Net.Add(l.Net())
			if l.Direction() == types.JournalDirectionDebit {
				sum.Debit = sum.Debit.Add(l.Amount())
			}
		}
	}
	return sums, nil
}

func (s *InMemoryJournalStore) UpdatePreviewLines(ctx context.Context, entryID string, lines []*journal.Line) error {
	e, err := s.Get(ctx, entryID)
	if err != nil {
		return err
	}
	if e.EntryStatus() != types.JournalEntryStatusPreview {
		return ierr.NewError("only a preview journal entry's lines can change").
			WithHint("Draft and finalized journal entries are immutable").
			Mark(ierr.ErrValidation)
	}
	byID := lo.KeyBy(lines, func(l *journal.Line) string { return l.ID() })
	updated := lo.Map(e.Lines(), func(l *journal.Line, _ int) *journal.Line {
		if next, ok := byID[l.ID()]; ok {
			return journal.NewLineBuilder(l).WithDirection(next.Direction()).WithAmount(next.Amount()).Build()
		}
		return l
	})
	return s.InMemoryStore.Update(ctx, entryID, journal.NewBuilder(e).WithLines(updated).Build())
}

func (s *InMemoryJournalStore) SetLineProduct(ctx context.Context, sourceIDs, invoiceLineItemIDs []string, productID string) error {
	entries, err := s.InMemoryStore.List(ctx, nil, nil, nil)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !s.owned(ctx, e.ID()) || !lo.Contains(sourceIDs, e.SourceEntityID()) {
			continue
		}
		var lines []*journal.Line
		for _, l := range e.Lines() {
			if l.POBID() == "" && lo.Contains(invoiceLineItemIDs, l.InvoiceLineItemID()) {
				l = journal.NewLineBuilder(l).WithProductID(productID).Build()
			}
			lines = append(lines, l)
		}
		if err := s.InMemoryStore.Update(ctx, e.ID(), journal.NewBuilder(e).WithLines(lines).Build()); err != nil {
			return err
		}
	}
	return nil
}

func (s *InMemoryJournalStore) MarkFinalized(ctx context.Context, periodID string) error {
	entries, err := s.InMemoryStore.List(ctx, nil, nil, nil)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.AccountingPeriodID() == periodID && e.EntryStatus() == types.JournalEntryStatusDraft {
			updated := journal.NewBuilder(e).WithEntryStatus(types.JournalEntryStatusFinalized).Build()
			if err := s.InMemoryStore.Update(ctx, e.ID(), updated); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *InMemoryJournalStore) GetIDByIdempotencyKey(ctx context.Context, key string) (string, error) {
	return s.keys.Get(ctx, s.key(ctx, key))
}

func (s *InMemoryJournalStore) key(ctx context.Context, idempotencyKey string) string {
	return types.GetTenantID(ctx) + ":" + types.GetEnvironmentID(ctx) + ":" + idempotencyKey
}

func (s *InMemoryJournalStore) Get(ctx context.Context, id string) (*journal.Entry, error) {
	e, err := s.InMemoryStore.Get(ctx, id)
	if err != nil || !s.owned(ctx, id) {
		return nil, ierr.NewError("journal entry not found").
			WithHintf("Journal entry with ID %s was not found", id).
			Mark(ierr.ErrNotFound)
	}
	return journal.NewBuilder(e).Build(), nil
}

func (s *InMemoryJournalStore) List(ctx context.Context, filter *journalRepo.Filter) ([]*journal.Entry, error) {
	if filter == nil {
		filter = journalRepo.NewFilter()
	}
	return s.InMemoryStore.List(ctx, filter, journalFilterFn, nil)
}

func (s *InMemoryJournalStore) ContractIDsPostedSince(ctx context.Context, since time.Time) ([]string, error) {
	entries, err := s.List(ctx, &journalRepo.Filter{QueryFilter: types.NewNoLimitQueryFilter()})
	if err != nil {
		return nil, err
	}
	posted := lo.Filter(entries, func(e *journal.Entry, _ int) bool { return e.ContractID() != "" && !e.CreatedAt().Before(since) })
	return lo.Uniq(lo.Map(posted, func(e *journal.Entry, _ int) string { return e.ContractID() })), nil
}

func (s *InMemoryJournalStore) Currencies(ctx context.Context) ([]string, error) {
	entries, err := s.List(ctx, &journalRepo.Filter{QueryFilter: types.NewNoLimitQueryFilter()})
	if err != nil {
		return nil, err
	}
	counts := lo.CountValues(lo.Map(entries, func(e *journal.Entry, _ int) string { return e.Currency() }))
	currencies := lo.Keys(counts)
	slices.SortFunc(currencies, func(a, b string) int { return cmp.Or(counts[b]-counts[a], strings.Compare(a, b)) })
	return currencies, nil
}

func (s *InMemoryJournalStore) Count(ctx context.Context, filter *journalRepo.Filter) (int, error) {
	if filter == nil {
		filter = journalRepo.NewFilter()
	}
	return s.InMemoryStore.Count(ctx, filter, journalFilterFn)
}

// sumKey is one SumLines group; zero values stand for the opening row or an ungrouped key.
type sumKey struct {
	periodStart                              time.Time
	account                                  types.LedgerAccountKey
	eventType                                types.JournalEventType
	customerID, contractID, pobID, productID string
}

func (s *InMemoryJournalStore) SumLines(ctx context.Context, f *journalRepo.SumFilter) ([]*journalRepo.LineSum, error) {
	periods, err := s.periods.List(ctx, &accountingPeriodRepo.Filter{QueryFilter: types.NewNoLimitQueryFilter()})
	if err != nil {
		return nil, err
	}
	starts := lo.SliceToMap(periods, func(p *accountingperiod.AccountingPeriod) (string, time.Time) {
		return p.ID(), p.PeriodStart()
	})
	entries, err := s.InMemoryStore.List(ctx, nil, nil, nil)
	if err != nil {
		return nil, err
	}

	matches := func(values []string, value string) bool { return len(values) == 0 || lo.Contains(values, value) }
	grouped := func(key types.RevenueReportGroupBy, value string) string {
		return lo.Ternary(lo.Contains(f.GroupBy, key), value, "")
	}
	nets := map[sumKey]decimal.Decimal{}
	for _, e := range entries {
		start := starts[e.AccountingPeriodID()]
		if e.Currency() != f.Currency || start.After(f.PeriodEnd) || !matches(f.CustomerIDs, e.CustomerID()) ||
			!matches(f.ContractIDs, e.ContractID()) || (f.CreatedAtLTE != nil && e.CreatedAt().After(*f.CreatedAtLTE)) ||
			(len(f.EntryStatuses) > 0 && !lo.Contains(f.EntryStatuses, e.EntryStatus())) {
			continue
		}
		opening := start.Before(f.PeriodStart)
		if opening && f.ExcludeOpening {
			continue
		}
		for _, l := range e.Lines() {
			if (len(f.Accounts) > 0 && !lo.Contains(f.Accounts, l.Account())) || !matches(f.POBIDs, l.POBID()) || !matches(f.ProductIDs, l.ProductID()) {
				continue
			}
			key := sumKey{
				periodStart: lo.Ternary(opening, time.Time{}, start),
				account:     l.Account(),
				eventType:   lo.Ternary(opening, types.JournalEventType(""), e.EventType()),
				customerID:  grouped(types.RevenueReportGroupByCustomer, e.CustomerID()),
				contractID:  grouped(types.RevenueReportGroupByContract, e.ContractID()),
				pobID:       grouped(types.RevenueReportGroupByPOB, l.POBID()),
				productID:   grouped(types.RevenueReportGroupByProduct, l.ProductID()),
			}
			nets[key] = nets[key].Add(l.Net())
		}
	}

	return lo.MapToSlice(nets, func(k sumKey, net decimal.Decimal) *journalRepo.LineSum {
		return &journalRepo.LineSum{
			PeriodStart: lo.EmptyableToPtr(k.periodStart),
			Account:     k.account,
			EventType:   k.eventType,
			CustomerID:  lo.EmptyableToPtr(k.customerID),
			ContractID:  lo.EmptyableToPtr(k.contractID),
			POBID:       lo.EmptyableToPtr(k.pobID),
			ProductID:   lo.EmptyableToPtr(k.productID),
			Net:         net,
		}
	}), nil
}

func journalFilterFn(_ context.Context, e *journal.Entry, filter interface{}) bool {
	f, ok := filter.(*journalRepo.Filter)
	if !ok {
		return true
	}
	matches := func(values []string, value string) bool { return len(values) == 0 || lo.Contains(values, value) }
	if !matches(f.JournalEntryIDs, e.ID()) || !matches(f.AccountingPeriodIDs, e.AccountingPeriodID()) ||
		!matches(f.CustomerIDs, e.CustomerID()) || !matches(f.ContractIDs, e.ContractID()) ||
		!matches(f.SourceEntityIDs, e.SourceEntityID()) {
		return false
	}
	if len(f.EventTypes) > 0 && !lo.Contains(f.EventTypes, e.EventType()) {
		return false
	}
	if len(f.EntryStatuses) > 0 && !lo.Contains(f.EntryStatuses, e.EntryStatus()) {
		return false
	}
	if f.SourceEntityType != "" && e.SourceEntityType() != f.SourceEntityType {
		return false
	}
	if (len(f.Accounts) > 0 || len(f.POBIDs) > 0) && !lo.ContainsBy(e.Lines(), func(l *journal.Line) bool {
		return (len(f.Accounts) == 0 || lo.Contains(f.Accounts, l.Account())) && matches(f.POBIDs, l.POBID())
	}) {
		return false
	}
	if f.TimeRangeFilter != nil {
		if f.StartTime != nil && e.BusinessDate().Before(*f.StartTime) {
			return false
		}
		if f.EndTime != nil && !e.BusinessDate().Before(*f.EndTime) {
			return false
		}
	}
	return true
}
