package journal

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/samber/lo"

	"github.com/flexprice/flexprice/internal/api/dto"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	accountingperiodsvc "github.com/flexprice/flexprice/internal/ee/service/accountingperiod"
	ierr "github.com/flexprice/flexprice/internal/errors"
	journalRepo "github.com/flexprice/flexprice/internal/repository/journal"
	"github.com/flexprice/flexprice/internal/types"
)

// JournalService is the pure subledger for posting and reading balanced journal entries.
type JournalService interface {
	Post(ctx context.Context, entry *domainJournal.Entry) (string, error)
	PostBatch(ctx context.Context, entries []*domainJournal.Entry) error
	ReplaceNonFinalized(ctx context.Context, filter *journalRepo.Filter, entries []*domainJournal.Entry) error
	MarkFinalized(ctx context.Context, periodID string) error
	GetJournalEntry(ctx context.Context, id string) (*dto.JournalEntryResponse, error)
	GetJournalEntries(ctx context.Context, filter *journalRepo.Filter) (*dto.ListJournalEntriesResponse, error)
}

type journalService struct {
	journalRepo   journalRepo.Repository
	periodService accountingperiodsvc.AccountingPeriodService
}

func NewJournalService(
	journalRepo journalRepo.Repository,
	periodService accountingperiodsvc.AccountingPeriodService,
) JournalService {
	return &journalService{
		journalRepo:   journalRepo,
		periodService: periodService,
	}
}

func (s *journalService) Post(ctx context.Context, e *domainJournal.Entry) (string, error) {
	if len(e.Lines()) == 0 {
		return "", nil
	}
	entry, err := s.prepareEntry(ctx, e)
	if err != nil {
		return "", err
	}

	// Look the key up first: a duplicate insert aborts the caller's transaction.
	if key := entry.IdempotencyKey(); key != "" {
		id, err := s.journalRepo.GetIDByIdempotencyKey(ctx, key)
		if err == nil {
			return id, nil
		}
		if !ierr.IsNotFound(err) {
			return "", err
		}
	}

	err = s.journalRepo.CreateWithLines(ctx, entry)
	if ierr.IsAlreadyExists(err) {
		return s.journalRepo.GetIDByIdempotencyKey(ctx, entry.IdempotencyKey())
	}
	if err != nil {
		return "", err
	}

	return entry.ID(), nil
}

func (s *journalService) PostBatch(ctx context.Context, entries []*domainJournal.Entry) error {
	for _, e := range entries {
		if _, err := s.Post(ctx, e); err != nil {
			return err
		}
	}
	return nil
}

func (s *journalService) ReplaceNonFinalized(ctx context.Context, filter *journalRepo.Filter, entries []*domainJournal.Entry) error {
	if filter == nil {
		return ierr.NewError("filter is required").
			WithHint("A scope filter is required when replacing non-finalized journal entries").
			Mark(ierr.ErrValidation)
	}
	if err := filter.Validate(); err != nil {
		return err
	}

	desired := make([]*domainJournal.Entry, 0, len(entries))
	for _, e := range entries {
		if len(e.Lines()) == 0 {
			continue
		}
		if e.EntryStatus() == types.JournalEntryStatusFinalized {
			return ierr.NewError("cannot write finalized journal entries via replace").
				WithHint("Use MarkFinalized to finalize draft journal entries").
				Mark(ierr.ErrValidation)
		}
		prepared, err := s.prepareEntry(ctx, e)
		if err != nil {
			return err
		}
		desired = append(desired, prepared)
	}

	listFilter := *filter
	listFilter.QueryFilter = types.NewNoLimitQueryFilter()
	existing, err := s.journalRepo.List(ctx, &listFilter)
	if err != nil {
		return err
	}
	for _, e := range existing {
		if e.EntryStatus() == types.JournalEntryStatusFinalized {
			return ierr.NewError("cannot replace finalized journal entries").
				WithHint("Finalized journal entries are immutable").
				Mark(ierr.ErrValidation)
		}
	}

	// Entries in the same slot (all but the lines) are compared: equal lines keep the row, and a preview whose lines have
	// the same accounts and POBs takes the new amounts in place.
	bySlot := map[string][]*domainJournal.Entry{}
	for _, e := range existing {
		bySlot[entrySlot(e)] = append(bySlot[entrySlot(e)], e)
	}

	var toInsert []*domainJournal.Entry
	var toUpdate []*domainJournal.Entry
	for _, d := range desired {
		slot := entrySlot(d)
		candidates := bySlot[slot]

		i := slices.IndexFunc(candidates, func(e *domainJournal.Entry) bool { return linesEquivalent(e.Lines(), d.Lines()) })
		if i < 0 && d.EntryStatus() == types.JournalEntryStatusPreview {
			shape, ok := lineShape(d.Lines())
			i = slices.IndexFunc(candidates, func(e *domainJournal.Entry) bool {
				existingShape, existingOK := lineShape(e.Lines())
				return ok && existingOK && existingShape == shape
			})
			if i >= 0 {
				toUpdate = append(toUpdate, withAmountsOf(candidates[i], d))
			}
		}
		if i < 0 {
			toInsert = append(toInsert, d)
			continue
		}
		bySlot[slot] = slices.Delete(candidates, i, i+1)
	}

	var toDelete []string
	for _, unmatched := range bySlot {
		for _, e := range unmatched {
			toDelete = append(toDelete, e.ID())
		}
	}

	if len(toDelete) > 0 {
		if err := s.journalRepo.SoftDeleteNonFinalized(ctx, toDelete); err != nil {
			return err
		}
	}
	for _, e := range toUpdate {
		if err := s.journalRepo.UpdatePreviewLines(ctx, e.ID(), e.Lines()); err != nil {
			return err
		}
	}
	for _, e := range toInsert {
		if err := s.journalRepo.CreateWithLines(ctx, e); err != nil {
			return err
		}
	}
	return nil
}

func (s *journalService) MarkFinalized(ctx context.Context, periodID string) error {
	if periodID == "" {
		return ierr.NewError("accounting period id is required").
			WithHint("Accounting period id is required").
			Mark(ierr.ErrValidation)
	}
	return s.journalRepo.MarkFinalized(ctx, periodID)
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
		b = b.WithIdempotencyKey(string(e.EventType()) + ":" + e.SourceEntityID())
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

// lineShape is the entry's sorted account:POB:product:invoice line keys; ok is false when a key repeats, so lines can't be paired by it.
func lineShape(lines []*domainJournal.Line) (string, bool) {
	keys := lo.Map(lines, func(l *domainJournal.Line, _ int) string {
		return string(l.Account()) + ":" + l.POBID() + ":" + l.ProductID() + ":" + l.InvoiceLineItemID()
	})
	if len(lo.Uniq(keys)) != len(keys) {
		return "", false
	}
	slices.Sort(keys)
	return strings.Join(keys, ","), true
}

// withAmountsOf is the existing entry with only the lines whose direction or amount change, each taken from the line of
// next with the same lineShape key, so an update writes just those rows.
func withAmountsOf(existing, next *domainJournal.Entry) *domainJournal.Entry {
	nextLines := lo.KeyBy(next.Lines(), func(l *domainJournal.Line) string {
		return string(l.Account()) + ":" + l.POBID() + ":" + l.ProductID() + ":" + l.InvoiceLineItemID()
	})
	var changed []*domainJournal.Line
	for _, l := range existing.Lines() {
		n := nextLines[string(l.Account())+":"+l.POBID()+":"+l.ProductID()+":"+l.InvoiceLineItemID()]
		if n.Direction() == l.Direction() && n.Amount().Equal(l.Amount()) {
			continue
		}
		changed = append(changed, domainJournal.NewLineBuilder(l).WithDirection(n.Direction()).WithAmount(n.Amount()).Build())
	}
	return domainJournal.NewBuilder(existing).WithLines(changed).Build()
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
	e, err := s.journalRepo.Get(ctx, id)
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

	entries, err := s.journalRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	count := len(entries)
	if !filter.IsUnlimited() {
		count, err = s.journalRepo.Count(ctx, filter)
		if err != nil {
			return nil, err
		}
	}

	return &dto.ListJournalEntriesResponse{
		Items:      lo.Map(entries, func(e *domainJournal.Entry, _ int) *dto.JournalEntryResponse { return dto.NewJournalEntryResponse(e) }),
		Pagination: types.NewPaginationResponse(count, filter.GetLimit(), filter.GetOffset()),
	}, nil
}
