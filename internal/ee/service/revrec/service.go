package revrec

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/samber/lo"
	"github.com/sourcegraph/conc/pool"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/config"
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
	// InvoiceIDs names standalone invoices directly; nothing else is looked up.
	InvoiceIDs []string
	// ReplacesDrafts: a run replaces what it finds, so an invoice that has earned everything is still a unit; a forecast skips it.
	ReplacesDrafts bool
}

type RecognizeOptions struct {
	ExcludeStatuses []types.JournalEntryStatus
	// Amortization is the environment's setting for standalone invoices, read once per run; contracts' POBs carry their
	// own. Empty is the default, period_even_prorated.
	Amortization types.AmortizationMethod
}

// Recognizer computes one kind of unit's recognition entries; it never posts them.
type Recognizer interface {
	Kind() RecognizerKind
	Units(ctx context.Context, filter UnitFilter) ([]string, error)
	Recognize(ctx context.Context, id string, asOf time.Time, opts RecognizeOptions) ([]*domainJournal.Entry, error)
}

func unitEntries(kind RecognizerKind, id string) *journalRepo.Filter {
	if kind == RecognizerKindInvoice {
		return &journalRepo.Filter{
			SourceEntityType: types.RevRecEntityTypeInvoice,
			SourceEntityIDs:  []string{id},
			EventTypes:       []types.JournalEventType{types.JournalEventRevenueEarned},
		}
	}
	return &journalRepo.Filter{
		ContractIDs: []string{id},
		EventTypes:  []types.JournalEventType{types.JournalEventRevenueEarned, types.JournalEventRevenueOffset},
	}
}

// RecognitionRunRequest is one scope in the caller's environment; an empty scope is refused.
type RecognitionRunRequest struct {
	Since time.Time
	AsOf  time.Time
	Scope domainJournal.Scope
}

type ForecastRequest struct {
	Filter UnitFilter
	AsOf   time.Time
}

type RevenueRecognitionService interface {
	// RunRecognition recalculates the scope's contracts and invoices as of AsOf and replaces their entries.
	RunRecognition(ctx context.Context, req RecognitionRunRequest) error
	Backfill(ctx context.Context) error
	Forecast(ctx context.Context, req ForecastRequest) ([]*domainJournal.Entry, error)
	StartRecognition(ctx context.Context, req *dto.RecognizeRevenueRequest) (*dto.RevenueRecognitionRunResponse, error)
	GetRecognition(ctx context.Context, workflowID, runID string) (*dto.RevenueRecognitionRunResponse, error)
}

func localMidnight(monthEnd time.Time, loc *time.Location) time.Time {
	return time.Date(monthEnd.Year(), monthEnd.Month(), monthEnd.Day(), 0, 0, 0, 0, loc)
}

type timezones struct {
	subRepo      subscription.Repository
	customerRepo customer.Repository
}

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
	config          *config.Configuration
}

func NewRevenueRecognitionService(
	db postgres.IClient,
	journalService journalsvc.JournalService,
	contractService contractsvc.ContractService,
	pobService pobsvc.PerformanceObligationService,
	periodService accountingperiodsvc.AccountingPeriodService,
	contractRepo contractRepo.Repository,
	invoiceRepo invoice.Repository,
	creditNoteRepo creditnote.Repository,
	taxAppliedRepo taxapplied.Repository,
	subRepo subscription.Repository,
	customerRepo customer.Repository,
	settingsRepo settings.Repository,
	temporal temporalservice.TemporalService,
	cfg *config.Configuration,
) RevenueRecognitionService {
	return &revenueRecognitionService{
		db: db,
		recognizers: []Recognizer{
			NewContractRecognizer(contractRepo, pobService, periodService, journalService, subRepo, customerRepo),
			NewInvoiceRecognizer(invoiceRepo, creditNoteRepo, taxAppliedRepo, contractRepo, journalService, periodService, subRepo, customerRepo),
		},
		journalService:  journalService,
		contractService: contractService,
		pobService:      pobService,
		contractRepo:    contractRepo,
		customerRepo:    customerRepo,
		subRepo:         subRepo,
		settingsRepo:    settingsRepo,
		temporal:        temporal,
		config:          cfg,
	}
}

// unitsAtOnce leaves half of the default pool of 10 connections to other work.
const unitsAtOnce = 5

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
		p := pool.NewWithResults[[]*domainJournal.Entry]().WithContext(ctx).WithMaxGoroutines(unitsAtOnce).WithCancelOnError().WithFirstError()
		for _, id := range ids {
			p.Go(func(ctx context.Context) ([]*domainJournal.Entry, error) {
				entries, err := rec.Recognize(ctx, id, req.AsOf, RecognizeOptions{
					ExcludeStatuses: []types.JournalEntryStatus{types.JournalEntryStatusPreview},
					Amortization:    cfg.EffectiveAmortizationMethod(),
				})
				if errors.Is(err, errBillingPending) {
					return nil, nil
				}
				return entries, err
			})
		}
		ofUnits, err := p.Wait()
		if err != nil {
			return nil, err
		}
		all = append(all, slices.Concat(ofUnits...)...)
	}
	return all, nil
}

func (s *revenueRecognitionService) RunRecognition(ctx context.Context, req RecognitionRunRequest) error {
	if req.Scope.IsEmpty() {
		return ierr.NewError("a recognition run needs a scope").
			WithHint("Name the environment, contract, customer or invoice to recalculate").
			Mark(ierr.ErrValidation)
	}
	cfg, err := settings.GetRevenueRecognitionConfig(ctx, s.settingsRepo)
	if err != nil {
		return err
	}
	asOf := req.AsOf
	if asOf.IsZero() {
		asOf = clock.Now()
	}

	var errs []error
	for _, rec := range s.recognizers {
		ids, err := rec.Units(ctx, scopeFilter(req.Scope, req.Since, asOf))
		if err != nil {
			errs = append(errs, fmt.Errorf("%s units: %w", rec.Kind(), err))
			continue
		}
		p := pool.New().WithErrors().WithMaxGoroutines(unitsAtOnce)
		for _, id := range ids {
			p.Go(func() error {
				err := s.recognize(ctx, rec, id, asOf, cfg.EffectiveAmortizationMethod())
				return unitError(string(rec.Kind()), id, err)
			})
		}
		errs = append(errs, p.Wait())
	}

	return errors.Join(errs...)
}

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

// e.g. an environment: what may have changed since `since`; a contract, customer or invoice: all of its own.
func scopeFilter(scope domainJournal.Scope, since, asOf time.Time) UnitFilter {
	filter := UnitFilter{Since: since, AsOf: asOf, ReplacesDrafts: true}
	if scope.ContractID != "" {
		filter.ContractIDs = []string{scope.ContractID}
	}
	if scope.CustomerID != "" {
		filter.CustomerIDs = []string{scope.CustomerID}
	}
	if scope.InvoiceID != "" {
		filter.InvoiceIDs = []string{scope.InvoiceID}
	}
	return filter
}

func (s *revenueRecognitionService) recognize(ctx context.Context, r Recognizer, id string, asOf time.Time, amortization types.AmortizationMethod) error {
	return s.db.WithTx(ctx, func(ctx context.Context) error {
		// One run per unit at a time, so the last run of a burst sees every posted document.
		lockKey := domainJournal.ContractLockKey(id)
		if r.Kind() == RecognizerKindInvoice {
			lockKey = domainJournal.InvoiceLockKey(id)
		}
		if err := s.db.LockWithWait(ctx, postgres.LockRequest{Key: lockKey}); err != nil {
			return err
		}
		entries, err := r.Recognize(ctx, id, asOf, RecognizeOptions{
			ExcludeStatuses: []types.JournalEntryStatus{types.JournalEntryStatusPreview, types.JournalEntryStatusDraft},
			Amortization:    amortization,
		})
		if err != nil {
			return err
		}
		return s.journalService.Post(ctx, unitEntries(r.Kind(), id), entries)
	})
}

func forEachPage[T any](list func(page *types.QueryFilter) ([]T, error), fn func(T) error) error {
	const pageSize = 500
	var errs []error
	for offset := 0; ; offset += pageSize {
		page := types.NewDefaultQueryFilter()
		page.Limit, page.Offset = lo.ToPtr(pageSize), lo.ToPtr(offset)
		page.Sort, page.Order = lo.ToPtr("id"), lo.ToPtr("asc")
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
	cfg, err := settings.GetRevenueRecognitionConfig(ctx, s.settingsRepo)
	if err != nil {
		return nil, err
	}
	enabled := s.config != nil && s.config.FeatureConfigs.IsEnabled(types.FeatureFlagRevRec)
	if cfg.Enabled != nil {
		enabled = *cfg.Enabled
	}
	if !enabled {
		return nil, ierr.NewError("revenue recognition is disabled for this environment").
			WithHint("Enable revenue recognition before running it").
			Mark(ierr.ErrValidation)
	}

	in := tmodels.RevenueRecognitionInput{ContractID: req.ContractID, CustomerID: req.CustomerID}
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
