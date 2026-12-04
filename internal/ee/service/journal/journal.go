package journal

import (
	"context"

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
	if err := e.EntryStatus().Validate(); err != nil {
		return "", err
	}
	if err := domainJournal.ValidateEntry(e.Lines()); err != nil {
		return "", err
	}

	period, err := s.periodService.PeriodFor(ctx, e.BusinessDate())
	if err != nil {
		return "", err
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

	entry := b.Build()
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
