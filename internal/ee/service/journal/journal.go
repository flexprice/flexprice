package journal

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/samber/lo"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/flexprice/flexprice/internal/api/dto"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	accountingperiodsvc "github.com/flexprice/flexprice/internal/ee/service/accountingperiod"
	ierr "github.com/flexprice/flexprice/internal/errors"
	journalRepo "github.com/flexprice/flexprice/internal/repository/journal"
	"github.com/flexprice/flexprice/internal/types"
)

type JournalService interface {
	// Post makes the entries under the filter equal to the given ones: unchanged kept, changed in place, missing added, others removed.
	Post(ctx context.Context, filter *journalRepo.Filter, entries []*domainJournal.Entry) error
	GetJournalEntry(ctx context.Context, id string) (*dto.JournalEntryResponse, error)
	GetJournalEntries(ctx context.Context, filter *journalRepo.Filter) (*dto.ListJournalEntriesResponse, error)

	// The reads and the product fix below are the repository's own; every other service reads the journal through here.
	List(ctx context.Context, filter *journalRepo.Filter) ([]*domainJournal.Entry, error)
	SumLines(ctx context.Context, filter *journalRepo.SumFilter) ([]*journalRepo.LineSum, error)
	SumEntryLines(ctx context.Context, filter *journalRepo.EntrySumFilter) ([]*journalRepo.EntryLineSum, error)
	Currencies(ctx context.Context) ([]string, error)
	ContractIDsPostedSince(ctx context.Context, since time.Time) ([]string, error)
	SetLineProduct(ctx context.Context, sourceIDs, invoiceLineItemIDs []string, productID string) error
}

type journalService struct {
	journalRepo.Repository
	periodService accountingperiodsvc.AccountingPeriodService
}

func NewJournalService(
	journalRepo journalRepo.Repository,
	periodService accountingperiodsvc.AccountingPeriodService,
) JournalService {
	return &journalService{
		Repository:    journalRepo,
		periodService: periodService,
	}
}

func (s *journalService) Post(ctx context.Context, filter *journalRepo.Filter, entries []*domainJournal.Entry) error {
	if filter == nil {
		return ierr.NewError("filter is required").
			WithHint("A scope filter is required when replacing journal entries").
			Mark(ierr.ErrValidation)
	}
	if err := filter.Validate(); err != nil {
		return err
	}

	// Oldest first, so runs posting at the same time create missing periods in one order and cannot deadlock.
	entries = slices.SortedStableFunc(slices.Values(entries), func(a, b *domainJournal.Entry) int { return a.BusinessDate().Compare(b.BusinessDate()) })
	desired := make([]*domainJournal.Entry, 0, len(entries))
	for _, e := range entries {
		if len(e.Lines()) == 0 {
			continue
		}
		prepared, err := s.prepareEntry(ctx, e)
		if err != nil {
			return err
		}
		desired = append(desired, prepared)
	}

	listFilter := *filter
	listFilter.QueryFilter = types.NewNoLimitQueryFilter()
	existing, err := s.Repository.List(ctx, &listFilter)
	if err != nil {
		return err
	}

	// A reversal names the entry it undoes by key, and gets that entry's ID: the row that stays, or the one being inserted.
	undoneIDs := map[string]string{}
	existingSlots := map[string]string{}
	for _, e := range existing {
		if e.IdempotencyKey() != "" {
			undoneIDs[e.IdempotencyKey()] = e.ID()
			existingSlots[e.IdempotencyKey()] = entrySlot(e)
		}
	}
	for _, d := range desired {
		if d.IdempotencyKey() != "" && existingSlots[d.IdempotencyKey()] != entrySlot(d) {
			undoneIDs[d.IdempotencyKey()] = d.ID()
		}
	}
	for i, d := range desired {
		if id, ok := undoneIDs[d.ReversalOf()]; ok {
			desired[i] = domainJournal.NewBuilder(d).WithReversalOf(id).Build()
		}
	}

	// Same slot (all but the lines): equal lines keep the row, different lines change it in place, the rest is inserted.
	bySlot := map[string][]*domainJournal.Entry{}
	for _, e := range existing {
		bySlot[entrySlot(e)] = append(bySlot[entrySlot(e)], e)
	}

	var changed []*domainJournal.Entry
	for _, d := range desired {
		slot := entrySlot(d)
		i := slices.IndexFunc(bySlot[slot], func(e *domainJournal.Entry) bool { return linesEquivalent(e.Lines(), d.Lines()) })
		if i < 0 {
			changed = append(changed, d)
			continue
		}
		bySlot[slot] = slices.Delete(bySlot[slot], i, i+1)
	}

	var toInsert, toUpdate []*domainJournal.Entry
	for _, d := range changed {
		slot := entrySlot(d)
		if len(bySlot[slot]) == 0 {
			toInsert = append(toInsert, d)
			continue
		}
		toUpdate = append(toUpdate, domainJournal.NewBuilder(bySlot[slot][0]).WithLines(d.Lines()).Build())
		bySlot[slot] = bySlot[slot][1:]
	}

	var toDelete []string
	for _, unmatched := range bySlot {
		for _, e := range unmatched {
			toDelete = append(toDelete, e.ID())
		}
	}

	if err := s.Repository.Delete(ctx, toDelete); err != nil {
		return err
	}
	if err := s.Repository.ReplaceLines(ctx, toUpdate...); err != nil {
		return err
	}
	return s.Repository.CreateWithLines(ctx, toInsert...)
}

func (s *journalService) prepareEntry(ctx context.Context, e *domainJournal.Entry) (*domainJournal.Entry, error) {
	if err := e.EntryStatus().Validate(); err != nil {
		return nil, err
	}
	if err := domainJournal.ValidateEntry(e.Lines()); err != nil {
		return nil, err
	}

	period, err := s.periodService.PeriodFor(ctx, e.BusinessDate())
	if err != nil {
		return nil, err
	}

	b := domainJournal.NewBuilder(e).
		WithID(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_JOURNAL_ENTRY)).
		WithAccountingPeriodID(period.ID()).
		WithLines(lo.Map(e.Lines(), func(line *domainJournal.Line, _ int) *domainJournal.Line {
			return domainJournal.NewLineBuilder(line).WithID(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_JOURNAL_LINE)).Build()
		})).
		WithCreatedAt(clock.Now())
	if e.EventType() != types.JournalEventRevenueEarned && e.EventType() != types.JournalEventRevenueOffset {
		b = b.WithIdempotencyKey(domainJournal.IdempotencyKey(e.EventType(), e.SourceEntityID()))
	}
	return b.Build(), nil
}

// entrySlot is everything that identifies an entry but its lines.
func entrySlot(e *domainJournal.Entry) string {
	return strings.Join([]string{
		string(e.EventType()), string(e.SourceEntityType()), e.SourceEntityID(), e.AccountingPeriodID(),
		e.BusinessDate().Format(time.DateOnly), e.CustomerID(), e.ContractID(), e.Currency(), e.ReversalOf(), string(e.EntryStatus()),
	}, "|")
}

func linesEquivalent(a, b []*domainJournal.Line) bool {
	if len(a) != len(b) {
		return false
	}
	sortLines := func(src []*domainJournal.Line) []*domainJournal.Line {
		out := append([]*domainJournal.Line(nil), src...)
		slices.SortFunc(out, func(x, y *domainJournal.Line) int {
			if c := cmp.Compare(x.Account(), y.Account()); c != 0 {
				return c
			}
			if c := cmp.Compare(x.Direction(), y.Direction()); c != 0 {
				return c
			}
			if c := cmp.Compare(x.POBID(), y.POBID()); c != 0 {
				return c
			}
			if c := cmp.Compare(x.ProductID(), y.ProductID()); c != 0 {
				return c
			}
			if c := cmp.Compare(x.InvoiceLineItemID(), y.InvoiceLineItemID()); c != 0 {
				return c
			}
			return x.Amount().Cmp(y.Amount())
		})
		return out
	}
	sa, sb := sortLines(a), sortLines(b)
	for i := range sa {
		if sa[i].Account() != sb[i].Account() ||
			sa[i].Direction() != sb[i].Direction() ||
			sa[i].POBID() != sb[i].POBID() ||
			sa[i].ProductID() != sb[i].ProductID() ||
			sa[i].InvoiceLineItemID() != sb[i].InvoiceLineItemID() ||
			!sa[i].Amount().Equal(sb[i].Amount()) {
			return false
		}
	}
	return true
}

func (s *journalService) GetJournalEntry(ctx context.Context, id string) (*dto.JournalEntryResponse, error) {
	e, err := s.Repository.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return dto.NewJournalEntryResponse(e), nil
}

func (s *journalService) GetJournalEntries(ctx context.Context, filter *journalRepo.Filter) (*dto.ListJournalEntriesResponse, error) {
	if filter == nil {
		filter = journalRepo.NewFilter()
	}
	if err := filter.Validate(); err != nil {
		return nil, err
	}

	entries, err := s.Repository.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	count := len(entries)
	if !filter.IsUnlimited() {
		count, err = s.Repository.Count(ctx, filter)
		if err != nil {
			return nil, err
		}
	}

	return &dto.ListJournalEntriesResponse{
		Items:      lo.Map(entries, func(e *domainJournal.Entry, _ int) *dto.JournalEntryResponse { return dto.NewJournalEntryResponse(e) }),
		Pagination: types.NewPaginationResponse(count, filter.GetLimit(), filter.GetOffset()),
	}, nil
}
