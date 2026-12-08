package recognition

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/samber/lo"

	"github.com/flexprice/flexprice/internal/clock"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	contractsvc "github.com/flexprice/flexprice/internal/ee/service/contract"
	journalsvc "github.com/flexprice/flexprice/internal/ee/service/journal"
	pobsvc "github.com/flexprice/flexprice/internal/ee/service/pob"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
)

type recognitionService struct {
	db              postgres.IClient
	recognizers     []Recognizer
	journalService  journalsvc.JournalService
	billingJournal  journalsvc.BillingJournalService
	contractService contractsvc.ContractService
	pobService      pobsvc.PerformanceObligationService
	subRepo         subscription.Repository
	settingsRepo    settings.Repository
}

func NewRecognitionService(
	db postgres.IClient,
	recognizers []Recognizer,
	journalService journalsvc.JournalService,
	billingJournal journalsvc.BillingJournalService,
	contractService contractsvc.ContractService,
	pobService pobsvc.PerformanceObligationService,
	subRepo subscription.Repository,
	settingsRepo settings.Repository,
) RecognitionService {
	return &recognitionService{
		db:              db,
		recognizers:     recognizers,
		journalService:  journalService,
		billingJournal:  billingJournal,
		contractService: contractService,
		pobService:      pobService,
		subRepo:         subRepo,
		settingsRepo:    settingsRepo,
	}
}

func (s *recognitionService) Recognize(ctx context.Context, req RecognizeRequest) ([]*domainJournal.Entry, error) {
	rec, ok := lo.Find(s.recognizers, func(r Recognizer) bool { return r.Kind() == RecognizerKindContract })
	if !ok {
		return nil, nil
	}
	if req.DryRun {
		return rec.Recognize(ctx, req.ContractID, req.AsOf, RecognizeOptions{
			OpenMonth:       true,
			ExcludeStatuses: []types.JournalEntryStatus{types.JournalEntryStatusPreview},
		})
	}
	return s.recognizeUnit(ctx, rec, req.ContractID, req.AsOf)
}

func (s *recognitionService) Forecast(ctx context.Context, req ForecastRequest) ([]*domainJournal.Entry, error) {
	var all []*domainJournal.Entry
	for _, rec := range s.recognizers {
		ids, err := rec.Match(ctx, req.Filter)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			entries, err := rec.Recognize(ctx, id, req.AsOf, RecognizeOptions{
				OpenMonth:       true,
				ExcludeStatuses: []types.JournalEntryStatus{types.JournalEntryStatusPreview},
			})
			if errors.Is(err, errBillingPending) {
				continue
			}
			if err != nil {
				return nil, err
			}
			all = append(all, entries...)
		}
	}
	return all, nil
}

func (s *recognitionService) Recalculate(ctx context.Context, req RecalculateRequest) error {
	asOf := req.AsOf
	if asOf.IsZero() {
		asOf = clock.Now()
	}

	type pendingUnits struct {
		rec Recognizer
		ids []string
	}
	var errs []error
	plan := make([]pendingUnits, 0, len(s.recognizers))
	for _, rec := range s.recognizers {
		ids, err := rec.Due(ctx, time.Time{}, asOf, req.Scope)
		if err != nil {
			errs = append(errs, unitError(string(rec.Kind()), "due", err))
			continue
		}
		prepared := make([]string, 0, len(ids))
		for _, id := range ids {
			if err := rec.Prepare(ctx, id); err != nil {
				errs = append(errs, unitError(string(rec.Kind()), id, err))
				continue
			}
			prepared = append(prepared, id)
		}
		plan = append(plan, pendingUnits{rec: rec, ids: prepared})
	}

	// Units are selected from all history, so billing is reposted from all history too.
	if s.billingJournal != nil {
		errs = append(errs, s.billingJournal.Reconcile(ctx, time.Time{}, req.Scope))
	}

	for _, item := range plan {
		for _, id := range item.ids {
			_, err := s.recalculateUnit(ctx, item.rec, id, asOf)
			errs = append(errs, unitError(string(item.rec.Kind()), id, err))
		}
	}

	return errors.Join(errs...)
}

func (s *recognitionService) RunRecognition(ctx context.Context, req RecognitionRunRequest) error {
	configs, err := s.settingsRepo.ListAllTenantEnvSettingsByKey(ctx, types.SettingKeyRevenueRecognitionConfig)
	if err != nil {
		return err
	}
	envs := lo.Filter(configs, func(c *types.TenantEnvConfig, _ int) bool {
		cfg, err := utils.ToStruct[types.RevenueRecognitionConfig](c.Config)
		return err == nil && cfg.Enabled && c.TenantID != "" && c.EnvironmentID != "" &&
			(req.TenantID == "" || c.TenantID == req.TenantID) && (req.EnvironmentID == "" || c.EnvironmentID == req.EnvironmentID)
	})
	sort.Slice(envs, func(i, j int) bool {
		return envs[i].TenantID+envs[i].EnvironmentID < envs[j].TenantID+envs[j].EnvironmentID
	})

	resume := req.Resume
	if resume != nil && !lo.ContainsBy(envs, func(c *types.TenantEnvConfig) bool { return c.EnvironmentID == resume.EnvironmentID }) {
		resume = nil
	}

	progress := &progress{report: req.OnProgress, last: lo.FromPtr(resume)}
	var errs []error
	for _, env := range envs {
		var envResume *RecognitionCursor
		if resume != nil {
			if env.EnvironmentID != resume.EnvironmentID {
				continue
			}
			envResume, resume = resume, nil
		}

		envCtx := types.SetEnvironmentID(types.SetTenantID(ctx, env.TenantID), env.EnvironmentID)
		errs = append(errs, unitError("environment", env.EnvironmentID, s.recognizeEnvironment(envCtx, req, envResume, progress)))
	}

	return errors.Join(errs...)
}

func (s *recognitionService) Backfill(ctx context.Context, req BackfillRequest) error {
	var envResume *RecognitionCursor
	if req.Resume != nil && req.Resume.EnvironmentID == types.GetEnvironmentID(ctx) {
		envResume = req.Resume
	}
	unchanged := RecognitionCursor{EnvironmentID: types.GetEnvironmentID(ctx)}
	if envResume != nil {
		unchanged = *envResume
	}
	progress := &progress{report: req.OnProgress, last: unchanged}

	syncErr := forEachPage(func(page *types.QueryFilter) ([]*subscription.Subscription, error) {
		f := types.NewNoLimitSubscriptionFilter()
		f.QueryFilter, f.SubscriptionStatus = page, types.AllSubscriptionStatuses()
		return s.subRepo.List(ctx, f)
	}, func(listed *subscription.Subscription) error {
		defer progress.advance(unchanged, nil)
		sub, _, err := s.subRepo.GetWithLineItems(ctx, listed.ID)
		if err != nil {
			return unitError("subscription", listed.ID, err)
		}

		c, err := s.contractService.SyncForSubscription(ctx, sub)
		if err == nil && c != nil {
			_, err = s.pobService.SyncForContract(ctx, c)
		}

		return unitError("subscription", sub.ID, err)
	})
	// A unit whose sync failed is not due yet, so the cursor must not move past it.
	progress.failed = syncErr != nil

	return errors.Join(syncErr, s.recognizeEnvironment(ctx, RecognitionRunRequest{AsOf: req.AsOf}, envResume, progress))
}

func (s *recognitionService) recognizeEnvironment(ctx context.Context, req RecognitionRunRequest, resume *RecognitionCursor, progress *progress) error {
	envID := types.GetEnvironmentID(ctx)
	unchanged := RecognitionCursor{EnvironmentID: envID}
	if resume != nil {
		unchanged = *resume
	}

	startIdx := 0
	afterUnit := ""
	if resume != nil && (resume.Kind != "" || resume.UnitID != "") {
		if resume.Kind != "" {
			if idx := lo.IndexOf(lo.Map(s.recognizers, func(r Recognizer, _ int) RecognizerKind { return r.Kind() }), resume.Kind); idx >= 0 {
				startIdx = idx
				afterUnit = resume.UnitID
			}
		} else {
			afterUnit = resume.UnitID
		}
	}

	type pendingUnits struct {
		rec Recognizer
		ids []string
	}
	var errs []error
	plan := make([]pendingUnits, 0, len(s.recognizers)-startIdx)
	for i := startIdx; i < len(s.recognizers); i++ {
		rec := s.recognizers[i]
		ids, err := rec.Due(ctx, req.Since, req.AsOf, req.Scope)
		if err != nil {
			errs = append(errs, unitError(string(rec.Kind()), "due", err))
			progress.advance(unchanged, err)
			continue
		}
		if i == startIdx && afterUnit != "" {
			ids = lo.Filter(ids, func(id string, _ int) bool { return id > afterUnit })
		}
		prepared := make([]string, 0, len(ids))
		for _, id := range ids {
			err := rec.Prepare(ctx, id)
			errs = append(errs, unitError(string(rec.Kind()), id, err))
			progress.advance(unchanged, err)
			if err == nil {
				prepared = append(prepared, id)
			}
		}
		plan = append(plan, pendingUnits{rec: rec, ids: prepared})
	}

	if s.billingJournal != nil {
		err := s.billingJournal.Reconcile(ctx, req.Since, req.Scope)
		errs = append(errs, err)
		progress.failed = progress.failed || err != nil
	}

	for _, item := range plan {
		for _, id := range item.ids {
			_, err := s.recognizeUnit(ctx, item.rec, id, req.AsOf)
			errs = append(errs, unitError(string(item.rec.Kind()), id, err))
			progress.advance(RecognitionCursor{EnvironmentID: envID, Kind: item.rec.Kind(), UnitID: id}, err)
		}
	}

	return errors.Join(errs...)
}

func (s *recognitionService) recognizeUnit(ctx context.Context, r Recognizer, id string, asOf time.Time) ([]*domainJournal.Entry, error) {
	var generated []*domainJournal.Entry
	err := s.db.WithTx(ctx, func(ctx context.Context) error {
		if err := s.db.LockWithWait(ctx, postgres.LockRequest{Key: r.LockKey(id)}); err != nil {
			return err
		}
		previewStatuses := []types.JournalEntryStatus{types.JournalEntryStatusPreview}
		var err error
		generated, err = r.Recognize(ctx, id, asOf, RecognizeOptions{
			OpenMonth:       true,
			ExcludeStatuses: previewStatuses,
		})
		if err != nil {
			return err
		}
		draftEntries, previewEntries := lo.FilterReject(generated, func(e *domainJournal.Entry, _ int) bool {
			return e.EntryStatus() == types.JournalEntryStatusDraft
		})
		if err := s.journalService.ReplaceNonFinalized(ctx, r.ReplaceFilter(id, previewStatuses), previewEntries); err != nil {
			return err
		}
		return s.journalService.PostBatch(ctx, draftEntries)
	})
	return generated, err
}

func (s *recognitionService) recalculateUnit(ctx context.Context, r Recognizer, id string, asOf time.Time) ([]*domainJournal.Entry, error) {
	var generated []*domainJournal.Entry
	err := s.db.WithTx(ctx, func(ctx context.Context) error {
		if err := s.db.LockWithWait(ctx, postgres.LockRequest{Key: r.LockKey(id)}); err != nil {
			return err
		}
		nonFinalized := []types.JournalEntryStatus{types.JournalEntryStatusPreview, types.JournalEntryStatusDraft}
		filter := r.ReplaceFilter(id, nonFinalized)
		openMonth := true
		// A cutoff in an earlier month recalculates only the months ended by it, and keeps the entries after them.
		// Noon on the 1st stays in that month in every timezone.
		now := clock.Now()
		if cutoffMonth := time.Date(asOf.Year(), asOf.Month(), 1, 0, 0, 0, 0, time.UTC); cutoffMonth.Before(time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)) {
			openMonth, asOf = false, cutoffMonth.Add(12*time.Hour)
			filter.TimeRangeFilter = &types.TimeRangeFilter{EndTime: &cutoffMonth}
		}
		var err error
		generated, err = r.Recognize(ctx, id, asOf, RecognizeOptions{
			OpenMonth:       openMonth,
			ExcludeStatuses: nonFinalized,
		})
		if err != nil {
			return err
		}
		return s.journalService.ReplaceNonFinalized(ctx, filter, generated)
	})
	return generated, err
}

// progress reports the resume cursor. From the first failure on it repeats the last cursor before it, so a retry redoes
// the failed unit; redoing the units after it is safe, since recognition posts only what is missing.
type progress struct {
	report func(RecognitionCursor)
	last   RecognitionCursor
	failed bool
}

func (p *progress) advance(c RecognitionCursor, err error) {
	if err != nil {
		p.failed = true
	}
	if !p.failed {
		p.last = c
	}
	if p.report != nil {
		p.report(p.last)
	}
}

func forEachPage[T any](list func(page *types.QueryFilter) ([]T, error), fn func(T) error) error {
	const pageSize = 500
	var errs []error
	for offset := 0; ; offset += pageSize {
		page := types.NewDefaultQueryFilter()
		page.Limit, page.Offset = lo.ToPtr(pageSize), lo.ToPtr(offset)
		items, err := list(page)
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		for _, item := range items {
			errs = append(errs, fn(item))
		}
		if len(items) < pageSize {
			return errors.Join(errs...)
		}
	}
}

func unitError(kind, id string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s %s: %w", kind, id, err)
}
