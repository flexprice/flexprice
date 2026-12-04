package journal

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/samber/lo"

	"github.com/flexprice/flexprice/internal/api/dto"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	accountingperiodsvc "github.com/flexprice/flexprice/internal/ee/service/accountingperiod"
	contractsvc "github.com/flexprice/flexprice/internal/ee/service/contract"
	pobsvc "github.com/flexprice/flexprice/internal/ee/service/pob"
	"github.com/flexprice/flexprice/internal/ee/service/recognition"
	"github.com/flexprice/flexprice/internal/postgres"
	journalRepo "github.com/flexprice/flexprice/internal/repository/journal"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
)

// JournalService is the subledger for posting and reading balanced journal entries.
// Recognition runner methods remain here temporarily until Phase 3 moves them to service/recognition.
type JournalService interface {
	Post(ctx context.Context, entry *domainJournal.Entry) (string, error)
	PostBatch(ctx context.Context, entries []*domainJournal.Entry) error
	GetJournalEntry(ctx context.Context, id string) (*dto.JournalEntryResponse, error)
	GetJournalEntries(ctx context.Context, filter *journalRepo.Filter) (*dto.ListJournalEntriesResponse, error)
	Recognize(ctx context.Context, req RecognizeRequest) ([]*domainJournal.Entry, error)
	RunRecognition(ctx context.Context, req RecognitionRunRequest) error
	Backfill(ctx context.Context, req BackfillRequest) error
}

type journalService struct {
	db              postgres.IClient
	ledger          subledger
	journalRepo     journalRepo.Repository
	billing         BillingJournalService
	pobService      pobsvc.PerformanceObligationService
	contracts       recognition.ContractRecognizer
	invoices        recognition.InvoiceRecognizer
	contractService contractsvc.ContractService
	subRepo         subscription.Repository
	settingsRepo    settings.Repository
}

type RecognitionCursor struct {
	EnvironmentID string `json:"environment_id"`
	ContractID    string `json:"contract_id"`
}

type RecognizeRequest struct {
	ContractID string
	AsOf       time.Time
	DryRun     bool
}

type BackfillRequest struct {
	AsOf       time.Time
	Resume     *RecognitionCursor
	OnProgress func(RecognitionCursor)
}

type RecognitionRunRequest struct {
	Since         time.Time
	AsOf          time.Time
	TenantID      string
	EnvironmentID string
	Scope         recognition.Scope
	Resume        *RecognitionCursor
	OnProgress    func(RecognitionCursor)
}

func NewJournalService(
	db postgres.IClient,
	journalRepo journalRepo.Repository,
	periodService accountingperiodsvc.AccountingPeriodService,
	billing BillingJournalService,
	pobService pobsvc.PerformanceObligationService,
	contracts recognition.ContractRecognizer,
	invoices recognition.InvoiceRecognizer,
	contractService contractsvc.ContractService,
	subRepo subscription.Repository,
	settingsRepo settings.Repository,
) JournalService {
	return &journalService{
		db:              db,
		ledger:          subledger{journalRepo: journalRepo, periodService: periodService},
		journalRepo:     journalRepo,
		billing:         billing,
		pobService:      pobService,
		contracts:       contracts,
		invoices:        invoices,
		contractService: contractService,
		subRepo:         subRepo,
		settingsRepo:    settingsRepo,
	}
}

func (s *journalService) Post(ctx context.Context, entry *domainJournal.Entry) (string, error) {
	return s.ledger.post(ctx, entry)
}

func (s *journalService) PostBatch(ctx context.Context, entries []*domainJournal.Entry) error {
	return s.ledger.postBatch(ctx, entries)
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

func (s *journalService) Recognize(ctx context.Context, req RecognizeRequest) ([]*domainJournal.Entry, error) {
	if req.DryRun {
		return s.contracts.Recognize(ctx, req.ContractID, req.AsOf, true)
	}

	return s.recognize(ctx, s.contracts, req.ContractID, req.AsOf)
}

func (s *journalService) recognize(ctx context.Context, r recognition.Recognizer, id string, asOf time.Time) ([]*domainJournal.Entry, error) {
	var missing []*domainJournal.Entry
	err := s.db.WithTx(ctx, func(ctx context.Context) error {
		if err := s.db.LockWithWait(ctx, postgres.LockRequest{Key: r.LockKey(id)}); err != nil {
			return err
		}
		var err error
		if missing, err = r.Recognize(ctx, id, asOf, false); err != nil {
			return err
		}
		return s.PostBatch(ctx, missing)
	})
	return missing, err
}

func (s *journalService) RunRecognition(ctx context.Context, req RecognitionRunRequest) error {
	configs, err := s.settingsRepo.ListAllTenantEnvSettingsByKey(ctx, types.SettingKeyRevenueRecognitionConfig)
	if err != nil {
		return err
	}
	envs := lo.Filter(configs, func(c *types.TenantEnvConfig, _ int) bool {
		cfg, err := utils.ToStruct[types.RevenueRecognitionConfig](c.Config)
		return err == nil && cfg.Enabled && c.TenantID != "" && c.EnvironmentID != "" &&
			(req.TenantID == "" || c.TenantID == req.TenantID) && (req.EnvironmentID == "" || c.EnvironmentID == req.EnvironmentID)
	})
	// Stable order so a cursor means the same thing on retry.
	sort.Slice(envs, func(i, j int) bool {
		return envs[i].TenantID+envs[i].EnvironmentID < envs[j].TenantID+envs[j].EnvironmentID
	})

	resume := req.Resume
	if resume != nil && !lo.ContainsBy(envs, func(c *types.TenantEnvConfig) bool { return c.EnvironmentID == resume.EnvironmentID }) {
		resume = nil
	}

	var errs []error
	for _, env := range envs {
		after := ""
		if resume != nil {
			if env.EnvironmentID != resume.EnvironmentID {
				continue
			}
			after, resume = resume.ContractID, nil
		}

		envCtx := types.SetEnvironmentID(types.SetTenantID(ctx, env.TenantID), env.EnvironmentID)
		errs = append(errs, sourceError("environment", env.EnvironmentID, s.recognizeEnvironment(envCtx, req, after)))
	}

	return errors.Join(errs...)
}

func (s *journalService) Backfill(ctx context.Context, req BackfillRequest) error {
	after := ""
	if req.Resume != nil && req.Resume.EnvironmentID == types.GetEnvironmentID(ctx) {
		after = req.Resume.ContractID
	}
	unchanged := RecognitionCursor{EnvironmentID: types.GetEnvironmentID(ctx), ContractID: after}

	syncErr := postChanged(func(page *types.QueryFilter) ([]*subscription.Subscription, error) {
		f := types.NewNoLimitSubscriptionFilter()
		f.QueryFilter, f.SubscriptionStatus = page, types.AllSubscriptionStatuses()
		return s.subRepo.List(ctx, f)
	}, func(listed *subscription.Subscription) error {
		defer req.OnProgress(unchanged)
		sub, _, err := s.subRepo.GetWithLineItems(ctx, listed.ID)
		if err != nil {
			return sourceError("subscription", listed.ID, err)
		}

		c, err := s.contractService.SyncForSubscription(ctx, sub)
		if err == nil && c != nil {
			_, err = s.pobService.SyncForContract(ctx, c)
		}

		return sourceError("subscription", sub.ID, err)
	})

	return errors.Join(syncErr, s.recognizeEnvironment(ctx, RecognitionRunRequest{AsOf: req.AsOf, OnProgress: req.OnProgress}, after))
}

func (s *journalService) recognizeEnvironment(ctx context.Context, req RecognitionRunRequest, after string) error {
	contractIDs, err := s.contracts.Due(ctx, req.Since, req.AsOf, req.Scope)
	if err != nil {
		return err
	}
	contractIDs = lo.Filter(contractIDs, func(id string, _ int) bool { return id > after })

	unchanged := RecognitionCursor{EnvironmentID: types.GetEnvironmentID(ctx), ContractID: after}
	var errs []error
	for _, id := range contractIDs {
		errs = append(errs, sourceError("contract", id, s.pobService.Reconcile(ctx, id)))
		req.OnProgress(unchanged)
	}
	errs = append(errs, s.billing.Reconcile(ctx, req.Since, req.Scope))

	for _, id := range contractIDs {
		_, err := s.recognize(ctx, s.contracts, id, req.AsOf)
		errs = append(errs, sourceError("contract", id, err))
		req.OnProgress(RecognitionCursor{EnvironmentID: types.GetEnvironmentID(ctx), ContractID: id})
	}

	invoiceIDs, err := s.invoices.Due(ctx, req.Since, req.AsOf, req.Scope)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, id := range invoiceIDs {
		_, err := s.recognize(ctx, s.invoices, id, req.AsOf)
		errs = append(errs, sourceError("invoice", id, err))
	}

	return errors.Join(errs...)
}

func postChanged[T any](list func(page *types.QueryFilter) ([]T, error), post func(T) error) error {
	const pageSize = 500
	var errs []error
	for offset := 0; ; offset += pageSize {
		page := types.NewDefaultQueryFilter()
		page.Limit, page.Offset = lo.ToPtr(pageSize), lo.ToPtr(offset)
		sources, err := list(page)
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		for _, src := range sources {
			errs = append(errs, post(src))
		}
		if len(sources) < pageSize {
			return errors.Join(errs...)
		}
	}
}

func sourceError(kind, id string, err error) error {
	if err == nil {
		return nil
	}

	return fmt.Errorf("%s %s: %w", kind, id, err)
}
