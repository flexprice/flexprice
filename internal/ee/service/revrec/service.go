package revrec

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/samber/lo"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/creditnote"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/taxapplied"
	accountingperiodsvc "github.com/flexprice/flexprice/internal/ee/service/accountingperiod"
	contractsvc "github.com/flexprice/flexprice/internal/ee/service/contract"
	journalsvc "github.com/flexprice/flexprice/internal/ee/service/journal"
	pobsvc "github.com/flexprice/flexprice/internal/ee/service/pob"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	contractRepo "github.com/flexprice/flexprice/internal/repository/contract"
	journalRepo "github.com/flexprice/flexprice/internal/repository/journal"
	pobRepo "github.com/flexprice/flexprice/internal/repository/pob"
	tmodels "github.com/flexprice/flexprice/internal/temporal/models"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/types"
)

type RecognizerKind string

const (
	RecognizerKindContract RecognizerKind = "contract"
	RecognizerKindInvoice  RecognizerKind = "invoice"
)

// errBillingPending fails a unit whose invoice or credit note entries are not posted yet, so it is retried rather than
// recognized from incomplete billing.
var errBillingPending = ierr.NewError("billing entries are not posted yet").
	WithHint("Recognition retries once the invoice and credit note entries are posted").
	Mark(ierr.ErrInvalidOperation)

// errUnitSkipped leaves a unit's entries as they are; its contract's subscription is archived.
var errUnitSkipped = errors.New("unit skipped")

// UnitFilter selects a recognizer's units: with Since, those that may have changed since it, as of AsOf; else every
// unit the other fields match. Empty fields match everything.
type UnitFilter struct {
	Since       time.Time
	AsOf        time.Time
	Currency    string
	ContractIDs []string
	CustomerIDs []string
	// SubscriptionIDs keeps standalone subscriptions' invoices; contracts are not matched by subscription.
	SubscriptionIDs []string
	// ReplacesDrafts is set by a recalculation, which rebuilds revenue under the current settings, so an invoice that has
	// earned anything is a unit even when it has earned all of it.
	ReplacesDrafts bool
}

type RecognizeOptions struct {
	OpenMonth       bool
	ExcludeStatuses []types.JournalEntryStatus
	// Amortization is the environment's setting for standalone invoices, read once per run; contracts' POBs carry their
	// own. Empty is the default, period_even_prorated.
	Amortization types.AmortizationMethod
}

// Recognizer computes the recognition entries the journal is missing for one kind of unit; it never posts them.
type Recognizer interface {
	Kind() RecognizerKind
	Units(ctx context.Context, filter UnitFilter) ([]string, error)
	Recognize(ctx context.Context, id string, asOf time.Time, opts RecognizeOptions) ([]*domainJournal.Entry, error)
}

// unitLockKey is the lock a unit's recognition shares with the billing posts that move its deferred revenue.
func unitLockKey(kind RecognizerKind, id string) string {
	if kind == RecognizerKindInvoice {
		return domainJournal.InvoiceLockKey(id)
	}
	return domainJournal.ContractLockKey(id)
}

// unitEntries selects a unit's recognition entries in the given statuses, the ones a rerun replaces.
func unitEntries(kind RecognizerKind, id string, statuses []types.JournalEntryStatus) *journalRepo.Filter {
	if kind == RecognizerKindInvoice {
		return &journalRepo.Filter{
			SourceEntityType: types.RevRecEntityTypeInvoice,
			SourceEntityIDs:  []string{id},
			EventTypes:       []types.JournalEventType{types.JournalEventRevenueEarned},
			EntryStatuses:    statuses,
		}
	}
	return &journalRepo.Filter{
		ContractIDs:   []string{id},
		EventTypes:    []types.JournalEventType{types.JournalEventRevenueEarned, types.JournalEventRevenueOffset},
		EntryStatuses: statuses,
	}
}

type RecognitionCursor struct {
	EnvironmentID string         `json:"environment_id"`
	Kind          RecognizerKind `json:"kind"`
	UnitID        string         `json:"unit_id"`
}

type RecognitionRunRequest struct {
	Since         time.Time
	AsOf          time.Time
	TenantID      string
	EnvironmentID string
	Scope         domainJournal.Scope
	Resume        *RecognitionCursor
	OnProgress    func(RecognitionCursor)
}

type ForecastRequest struct {
	Filter UnitFilter
	AsOf   time.Time
}

// RecalculateRequest recalculates the scope as of AsOf. An AsOf in an earlier month recalculates only the months ended
// by it.
type RecalculateRequest struct {
	Scope domainJournal.Scope
	AsOf  time.Time
}

// RevenueRecognitionService posts the revenue recognition and offset entries the journal is missing.
type RevenueRecognitionService interface {
	// RunRecognition recognizes every revenue recognition environment, or the request's one, as of AsOf.
	RunRecognition(ctx context.Context, req RecognitionRunRequest) error
	// Backfill syncs the environment's contracts and POBs from its subscriptions.
	Backfill(ctx context.Context) error
	// Forecast is what a recognition as of AsOf would post for the filter's units; it posts nothing.
	Forecast(ctx context.Context, req ForecastRequest) ([]*domainJournal.Entry, error)
	// Recalculate replaces the scope's non-finalized recognition entries with ones computed as of AsOf.
	Recalculate(ctx context.Context, req RecalculateRequest) error
	// StartRecognition recalculates one contract, one customer or the environment in the background.
	StartRecognition(ctx context.Context, req *dto.RecognizeRevenueRequest) (*dto.RevenueRecognitionRunResponse, error)
	// GetRecognition reports a run started by StartRecognition: the given run, else the workflow's latest.
	GetRecognition(ctx context.Context, workflowID, runID string) (*dto.RevenueRecognitionRunResponse, error)
}

func entryStatusForDate(lastDay, openMonthStart time.Time) types.JournalEntryStatus {
	if !lastDay.Before(openMonthStart) {
		return types.JournalEntryStatusPreview
	}
	return types.JournalEntryStatusDraft
}

// localMidnight is the local midnight of a month end, as the earning functions read it.
func localMidnight(monthEnd time.Time, loc *time.Location) time.Time {
	return time.Date(monthEnd.Year(), monthEnd.Month(), monthEnd.Day(), 0, 0, 0, 0, loc)
}

// timezones resolves the timezone a unit's months are counted in.
type timezones struct {
	subRepo      subscription.Repository
	customerRepo customer.Repository
}

// of is the subscription's timezone, else the customer's.
func (z timezones) of(ctx context.Context, customerID, subscriptionID string) (*time.Location, error) {
	if subscriptionID != "" {
		sub, err := z.subRepo.Get(ctx, subscriptionID)
		if err != nil {
			return nil, err
		}
		return types.LoadTimezone(sub.Timezone), nil
	}
	c, err := z.customerRepo.Get(ctx, customerID)
	if err != nil {
		return nil, err
	}
	return types.LoadTimezone(c.Timezone), nil
}

type revenueRecognitionService struct {
	db              postgres.IClient
	recognizers     []Recognizer
	journalService  journalsvc.JournalService
	contractService contractsvc.ContractService
	pobService      pobsvc.PerformanceObligationService
	contractRepo    contractRepo.Repository
	customerRepo    customer.Repository
	subRepo         subscription.Repository
	settingsRepo    settings.Repository
	temporal        temporalservice.TemporalService
}

func NewRevenueRecognitionService(
	db postgres.IClient,
	journalService journalsvc.JournalService,
	contractService contractsvc.ContractService,
	pobService pobsvc.PerformanceObligationService,
	periodService accountingperiodsvc.AccountingPeriodService,
	journalRepo journalRepo.Repository,
	contractRepo contractRepo.Repository,
	pobRepo pobRepo.Repository,
	invoiceRepo invoice.Repository,
	creditNoteRepo creditnote.Repository,
	taxAppliedRepo taxapplied.Repository,
	subRepo subscription.Repository,
	customerRepo customer.Repository,
	settingsRepo settings.Repository,
	temporal temporalservice.TemporalService,
) RevenueRecognitionService {
	return &revenueRecognitionService{
		db: db,
		recognizers: []Recognizer{
			NewContractRecognizer(contractRepo, pobRepo, pobService, periodService, journalRepo, subRepo, customerRepo),
			NewInvoiceRecognizer(invoiceRepo, creditNoteRepo, taxAppliedRepo, contractRepo, journalRepo, periodService, subRepo, customerRepo),
		},
		journalService:  journalService,
		contractService: contractService,
		pobService:      pobService,
		contractRepo:    contractRepo,
		customerRepo:    customerRepo,
		subRepo:         subRepo,
		settingsRepo:    settingsRepo,
		temporal:        temporal,
	}
}

func (s *revenueRecognitionService) Forecast(ctx context.Context, req ForecastRequest) ([]*domainJournal.Entry, error) {
	cfg, err := settings.GetRevenueRecognitionConfig(ctx, s.settingsRepo)
	if err != nil {
		return nil, err
	}

	var all []*domainJournal.Entry
	for _, rec := range s.recognizers {
		ids, err := rec.Units(ctx, req.Filter)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			entries, err := rec.Recognize(ctx, id, req.AsOf, RecognizeOptions{
				OpenMonth:       true,
				ExcludeStatuses: []types.JournalEntryStatus{types.JournalEntryStatusPreview},
				Amortization:    cfg.EffectiveAmortizationMethod(),
			})
			if errors.Is(err, errBillingPending) || errors.Is(err, errUnitSkipped) {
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

func (s *revenueRecognitionService) Recalculate(ctx context.Context, req RecalculateRequest) error {
	asOf := req.AsOf
	if asOf.IsZero() {
		asOf = clock.Now()
	}

	cfg, err := settings.GetRevenueRecognitionConfig(ctx, s.settingsRepo)
	if err != nil {
		return err
	}

	var errs []error
	for _, rec := range s.recognizers {
		filter := scopeFilter(req.Scope, time.Time{}, asOf)
		filter.ReplacesDrafts = true
		ids, err := rec.Units(ctx, filter)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s units: %w", rec.Kind(), err))
			continue
		}
		for _, id := range ids {
			_, err := s.recalculateUnit(ctx, rec, id, asOf, cfg.EffectiveAmortizationMethod())
			errs = append(errs, unitError(string(rec.Kind()), id, err))
		}
	}
	return errors.Join(errs...)
}

func (s *revenueRecognitionService) RunRecognition(ctx context.Context, req RecognitionRunRequest) error {
	envs, err := settings.RevenueRecognitionEnvironments(ctx, s.settingsRepo, req.TenantID, req.EnvironmentID)
	if err != nil {
		return err
	}

	resume := req.Resume
	if resume != nil && !lo.ContainsBy(envs, func(c *settings.TenantEnvConfig) bool { return c.EnvironmentID == resume.EnvironmentID }) {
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
		if err := s.recognizeEnvironment(envCtx, req, envResume, progress); err != nil {
			errs = append(errs, fmt.Errorf("environment %s: %w", env.EnvironmentID, err))
		}
	}

	return errors.Join(errs...)
}

// Backfill derives the contract and POBs of every subscription in the environment, the first step of a backfill.
func (s *revenueRecognitionService) Backfill(ctx context.Context) error {
	return forEachPage(func(page *types.QueryFilter) ([]*subscription.Subscription, error) {
		f := types.NewNoLimitSubscriptionFilter()
		f.QueryFilter, f.SubscriptionStatus = page, types.AllSubscriptionStatuses()
		return s.subRepo.List(ctx, f)
	}, func(listed *subscription.Subscription) error {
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
}

func (s *revenueRecognitionService) recognizeEnvironment(ctx context.Context, req RecognitionRunRequest, resume *RecognitionCursor, progress *progress) error {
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

	cfg, err := settings.GetRevenueRecognitionConfig(ctx, s.settingsRepo)
	if err != nil {
		progress.advance(unchanged, err)
		return err
	}

	var errs []error
	for i := startIdx; i < len(s.recognizers); i++ {
		rec := s.recognizers[i]
		ids, err := rec.Units(ctx, scopeFilter(req.Scope, req.Since, req.AsOf))
		if err != nil {
			errs = append(errs, fmt.Errorf("%s units: %w", rec.Kind(), err))
			progress.advance(unchanged, err)
			continue
		}
		if i == startIdx && afterUnit != "" {
			ids = lo.Filter(ids, func(id string, _ int) bool { return id > afterUnit })
		}
		for _, id := range ids {
			_, err := s.recognizeUnit(ctx, rec, id, req.AsOf, cfg.EffectiveAmortizationMethod())
			errs = append(errs, unitError(string(rec.Kind()), id, err))
			progress.advance(RecognitionCursor{EnvironmentID: envID, Kind: rec.Kind(), UnitID: id}, err)
		}
	}

	return errors.Join(errs...)
}

// scopeFilter selects the scope's units that may have changed since `since`; a zero since selects all of them.
func scopeFilter(scope domainJournal.Scope, since, asOf time.Time) UnitFilter {
	filter := UnitFilter{Since: since, AsOf: asOf}
	if scope.ContractID != "" {
		filter.ContractIDs = []string{scope.ContractID}
	}
	if scope.CustomerID != "" {
		filter.CustomerIDs = []string{scope.CustomerID}
	}
	return filter
}

func (s *revenueRecognitionService) recognizeUnit(ctx context.Context, r Recognizer, id string, asOf time.Time, amortization types.AmortizationMethod) ([]*domainJournal.Entry, error) {
	var generated []*domainJournal.Entry
	err := s.db.WithTx(ctx, func(ctx context.Context) error {
		if err := s.db.LockWithWait(ctx, postgres.LockRequest{Key: unitLockKey(r.Kind(), id)}); err != nil {
			return err
		}
		previewStatuses := []types.JournalEntryStatus{types.JournalEntryStatusPreview}
		var err error
		generated, err = r.Recognize(ctx, id, asOf, RecognizeOptions{
			OpenMonth:       true,
			ExcludeStatuses: previewStatuses,
			Amortization:    amortization,
		})
		if errors.Is(err, errUnitSkipped) {
			return nil
		}
		if err != nil {
			return err
		}
		draftEntries, previewEntries := lo.FilterReject(generated, func(e *domainJournal.Entry, _ int) bool {
			return e.EntryStatus() == types.JournalEntryStatusDraft
		})
		if err := s.journalService.ReplaceNonFinalized(ctx, unitEntries(r.Kind(), id, previewStatuses), previewEntries); err != nil {
			return err
		}
		return s.journalService.PostBatch(ctx, draftEntries)
	})
	return generated, err
}

func (s *revenueRecognitionService) recalculateUnit(ctx context.Context, r Recognizer, id string, asOf time.Time, amortization types.AmortizationMethod) ([]*domainJournal.Entry, error) {
	var generated []*domainJournal.Entry
	err := s.db.WithTx(ctx, func(ctx context.Context) error {
		if err := s.db.LockWithWait(ctx, postgres.LockRequest{Key: unitLockKey(r.Kind(), id)}); err != nil {
			return err
		}
		nonFinalized := []types.JournalEntryStatus{types.JournalEntryStatusPreview, types.JournalEntryStatusDraft}
		filter := unitEntries(r.Kind(), id, nonFinalized)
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
			Amortization:    amortization,
		})
		if errors.Is(err, errUnitSkipped) {
			return nil
		}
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
	return fmt.Errorf("%s %s: %w: %w", kind, id, domainJournal.ErrUnitFailed, err)
}

// startRun starts the recognition workflow for the input's scope in the caller's environment; one runs at a time per scope.
func (s *revenueRecognitionService) startRun(ctx context.Context, in tmodels.RevenueRecognitionInput) (*dto.RevenueRecognitionRunResponse, error) {
	switch {
	case in.ContractID != "":
		if _, err := s.contractRepo.GetByID(ctx, in.ContractID); err != nil {
			return nil, err
		}
	case in.CustomerID != "":
		if _, err := s.customerRepo.Get(ctx, in.CustomerID); err != nil {
			return nil, err
		}
	}

	in.TenantID, in.EnvironmentID = types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	workflowID := in.RunWorkflowID()

	run, err := s.temporal.StartWorkflow(ctx, tmodels.StartWorkflowOptions{
		ID:                                       workflowID,
		TaskQueue:                                types.TemporalRevenueRecognitionWorkflow.TaskQueueName(),
		WorkflowExecutionErrorWhenAlreadyStarted: true,
	}, types.TemporalRevenueRecognitionWorkflow, in)
	if _, ok := errors.AsType[*serviceerror.WorkflowExecutionAlreadyStarted](err); ok {
		return nil, ierr.WithError(err).WithHint("A recognition run for this scope is already running; wait for it to finish").
			WithReportableDetails(map[string]any{"workflow_id": workflowID}).Mark(ierr.ErrAlreadyExists)
	}
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Could not start the recognition run").Mark(ierr.ErrInternal)
	}

	return &dto.RevenueRecognitionRunResponse{WorkflowID: workflowID, RunID: run.GetRunID(), Status: dto.RevenueRecognitionRunStatusQueued}, nil
}

func (s *revenueRecognitionService) GetRecognition(ctx context.Context, workflowID, runID string) (*dto.RevenueRecognitionRunResponse, error) {
	envPrefix := tmodels.RevenueRecognitionRunPrefix + types.GetEnvironmentID(ctx)
	if workflowID != envPrefix && !strings.HasPrefix(workflowID, envPrefix+"-") {
		return nil, runNotFound(workflowID)
	}

	resp, err := s.temporal.DescribeWorkflowExecution(ctx, workflowID, runID)
	if _, ok := errors.AsType[*serviceerror.NotFound](err); ok {
		return nil, runNotFound(workflowID)
	}
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Could not read the recognition run").Mark(ierr.ErrInternal)
	}
	desc, ok := resp.(*workflowservice.DescribeWorkflowExecutionResponse)
	if !ok {
		return nil, ierr.NewError("unexpected workflow description").Mark(ierr.ErrInternal)
	}
	return runResponse(workflowID, desc), nil
}

func (s *revenueRecognitionService) StartRecognition(ctx context.Context, req *dto.RecognizeRevenueRequest) (*dto.RevenueRecognitionRunResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if err := s.requireEnabled(ctx); err != nil {
		return nil, err
	}
	return s.startRun(ctx, tmodels.RevenueRecognitionInput{
		ContractID: req.ContractID, CustomerID: req.CustomerID, AsOf: req.AsOf, Recalculate: true,
	})
}

// requireEnabled refuses a run while revenue recognition is off for the environment.
func (s *revenueRecognitionService) requireEnabled(ctx context.Context) error {
	cfg, err := settings.GetRevenueRecognitionConfig(ctx, s.settingsRepo)
	if err != nil {
		return err
	}
	if cfg.Enabled {
		return nil
	}
	return ierr.NewError("revenue recognition is disabled for this environment").
		WithHint("Enable revenue recognition before running it").
		Mark(ierr.ErrValidation)
}

// runResponse reports a run: queued until a worker starts its activity, then running, completed or failed.
func runResponse(workflowID string, desc *workflowservice.DescribeWorkflowExecutionResponse) *dto.RevenueRecognitionRunResponse {
	info := desc.GetWorkflowExecutionInfo()
	resp := &dto.RevenueRecognitionRunResponse{WorkflowID: workflowID, RunID: info.GetExecution().GetRunId()}
	if info.GetStartTime() != nil {
		resp.StartedAt = lo.ToPtr(info.GetStartTime().AsTime())
	}
	if info.GetCloseTime() != nil {
		resp.ClosedAt = lo.ToPtr(info.GetCloseTime().AsTime())
	}

	started := false
	for _, activity := range desc.GetPendingActivities() {
		started = activity.GetState() == enums.PENDING_ACTIVITY_STATE_STARTED || activity.GetAttempt() > 1
		resp.LastError = activity.GetLastFailure().GetMessage()
	}

	switch info.GetStatus() {
	case enums.WORKFLOW_EXECUTION_STATUS_RUNNING:
		resp.Status = dto.RevenueRecognitionRunStatusQueued
		if started {
			resp.Status = dto.RevenueRecognitionRunStatusRunning
		}
	case enums.WORKFLOW_EXECUTION_STATUS_COMPLETED:
		resp.Status = dto.RevenueRecognitionRunStatusCompleted
	default:
		resp.Status = dto.RevenueRecognitionRunStatusFailed
	}
	return resp
}

func runNotFound(workflowID string) error {
	return ierr.NewError("recognition run not found").
		WithHint("No recognition run of this environment has this workflow ID").
		WithReportableDetails(map[string]any{"workflow_id": workflowID}).
		Mark(ierr.ErrNotFound)
}
