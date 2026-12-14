package banktransaction

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/ee/agents/services/customermatch"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/serviceerror"
)

// gatedMatcher holds every AI call until released, then answers with no customer.
type gatedMatcher struct {
	release chan struct{}
	mu      sync.Mutex
	calls   int
}

func (g *gatedMatcher) IsConfigured() bool { return true }

func (g *gatedMatcher) Match(ctx context.Context, _ *customermatch.MatchRequest, _ customermatch.CustomerDirectory) (*customermatch.MatchResult, error) {
	g.mu.Lock()
	g.calls++
	g.mu.Unlock()
	select {
	case <-g.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return &customermatch.MatchResult{Candidates: []customermatch.Candidate{}}, nil
}

// panickingMatcher panics on every AI call.
type panickingMatcher struct{}

func (panickingMatcher) IsConfigured() bool { return true }

func (panickingMatcher) Match(context.Context, *customermatch.MatchRequest, customermatch.CustomerDirectory) (*customermatch.MatchResult, error) {
	panic("matcher bug")
}

// A line whose AI call panics gets a failed customer stage, so the next identify batch is empty and the workflow's
// loop ends.
func (s *PaymentMatchingSuite) TestIdentifyEndsWhenTheAIPanics() {
	ctx := s.GetContext()
	cfg := *s.GetConfig()
	cfg.CustomerMatch = config.CustomerMatchConfig{Enabled: true, PaymentAIConcurrency: 2}
	params := s.serviceParams
	params.Config = &cfg
	matching := NewPaymentMatchingService(params, panickingMatcher{})
	imports := NewPaymentImportService(params, matching)
	newFakeTemporal().on(imports, matching)
	csv := "Date,Narration,Payer,Credit,Currency\n2026-11-21,NEFT CR 2,NOBODY WE KNOW,70.00,USD\n"
	committed, err := imports.Commit(ctx, upload("panic.csv", []byte(csv), dto.PaymentImportRequest{BankAccountLabel: "Panic Bank"}))
	s.Require().NoError(err)

	identified, err := matching.IdentifyStatementLines(ctx, committed.ContentSHA256)
	s.Require().NoError(err)
	s.Equal(1, identified)
	identified, err = matching.IdentifyStatementLines(ctx, committed.ContentSHA256)
	s.Require().NoError(err)
	s.Zero(identified, "the failed line is not asked about again")
	s.Equal(types.AIStatusFailed, s.line(ctx, committed.Rows[0].BankTransactionID).MatchEvidence.AIStatus)
}

// staleVersionLines lists lines as an older rules version classified them, as a read taken before a newer run saved.
type staleVersionLines struct{ bankline.Repository }

func (r staleVersionLines) List(ctx context.Context, filter *types.BankTransactionFilter) ([]*bankline.BankTransaction, error) {
	lines, err := r.Repository.List(ctx, filter)
	for _, line := range lines {
		if line.ClassifiedAt != nil {
			line.ClassificationVersion = lo.ToPtr("v3")
		}
	}
	return lines, err
}

// readyProgress runs the open classification workflows to the end, then reads the file's progress, which must be ready.
func (s *PaymentMatchingSuite) readyProgress(temporal *fakeTemporal, matching PaymentMatchingService, imports PaymentImportService, sha string) *dto.PaymentImportProgressResponse {
	s.Require().NoError(temporal.finish(s.GetContext(), matching))
	progress, err := imports.Progress(s.GetContext(), sha)
	s.Require().NoError(err)
	s.Require().Equal(types.PaymentImportRunStateReady, progress.State, "%+v", progress.Steps)
	return progress
}

func processingLines(list *dto.ListTransactionsResponse) []*dto.TransactionResponse {
	return lo.Filter(list.Items, func(t *dto.TransactionResponse, _ int) bool {
		return t.BankTransaction != nil && t.BankTransaction.Processing
	})
}

func stepStates(progress *dto.PaymentImportProgressResponse) map[types.PaymentImportStep]types.PaymentImportStepState {
	return lo.SliceToMap(progress.Steps, func(st dto.PaymentImportProgressStep) (types.PaymentImportStep, types.PaymentImportStepState) {
		return st.Key, st.State
	})
}

// A commit classifies in a workflow; progress, the processing flag and the tab counts follow the run, and an
// interrupted file resumes.
func (s *PaymentMatchingSuite) TestImportClassifiesInTheBackgroundWithProgress() { //lint:ignore CL003 one workflow run followed from start through interruption, resume and confirm
	ctx := s.GetContext()
	temporal := newFakeTemporal().use(s)
	gate := &gatedMatcher{release: make(chan struct{})}
	cfg := *s.GetConfig()
	cfg.CustomerMatch = config.CustomerMatchConfig{Enabled: true, PaymentAIConcurrency: 2}
	params := s.serviceParams
	params.Config = &cfg
	matching := NewPaymentMatchingService(params, gate)
	imports := NewPaymentImportService(params, matching)
	temporal.on(imports, matching)
	var once sync.Once
	release := func() { once.Do(func() { close(gate.release) }) }
	s.T().Cleanup(release)

	csv := "Date,Narration,Payer,Credit,Currency\n" +
		"2026-11-20,NEFT CR MOCK-ND-45,EMBER FOODS,9065.00,USD\n" +
		"2026-11-21,NEFT CR 2,NOBODY WE KNOW,70.00,USD\n" +
		"2026-11-22,STRIPE PAYOUT po_1QxR8kLmN2,STRIPE,12450.37,USD\n"
	committed, err := imports.Commit(ctx, upload("progress.csv", []byte(csv), dto.PaymentImportRequest{BankAccountLabel: "Progress Bank"}))
	s.Require().NoError(err)
	s.True(committed.ClassificationPending)
	s.Require().NotNil(committed.Progress)
	sha := committed.ContentSHA256

	s.Run("while the AI reads, the rows are processing and stay out of the review tabs", func() {
		progress := committed.Progress
		s.Equal(types.PaymentImportRunStateRunning, progress.State)
		s.Equal(3, progress.Total)
		s.Equal(types.PaymentImportStepStateDone, stepStates(progress)[types.PaymentImportStepReadingFile])
		s.Equal(types.PaymentImportStepStateDone, stepStates(progress)[types.PaymentImportStepSavingTransactions])
		s.Equal(types.PaymentImportStepStateWorking, stepStates(progress)[types.PaymentImportStepIdentifyingCustomers])
		s.Equal(types.PaymentImportStepStateQueued, stepStates(progress)[types.PaymentImportStepMatchingInvoices])
		identifying := progress.Steps[2]
		s.Equal(3, identifying.Total, "a payout is a line like any other")
		s.Equal(0, identifying.Done)

		list, err := matching.ListTransactions(ctx, &types.TransactionFilter{QueryFilter: types.NewNoLimitQueryFilter(), Include: types.TransactionListIncludeSummary})
		s.Require().NoError(err)
		s.Len(processingLines(list), 3)
		s.Equal(3, list.Summary.Counts[types.PaymentViewAll], "processing lines still count in all")
		s.Equal(0, list.Summary.Counts[types.PaymentViewNeedsReview], "lines still being classified join the queue once classified")
	})

	s.Run("a run Temporal cannot describe is shown as not running, and every answer still comes back", func() {
		temporal.describeErr = serviceerror.NewUnavailable("temporal is down")
		s.T().Cleanup(func() { temporal.describeErr = nil })
		list, err := matching.ListTransactions(ctx, &types.TransactionFilter{QueryFilter: types.NewNoLimitQueryFilter()})
		s.Require().NoError(err)
		s.Empty(processingLines(list))
		progress, err := imports.Progress(ctx, sha)
		s.Require().NoError(err)
		s.NotEqual(types.PaymentImportRunStateRunning, progress.State)
		temporal.describeErr = nil
	})

	release()
	ready := s.readyProgress(temporal, matching, imports, sha)

	s.Run("once the run finishes every step is done and the rows are classified", func() {
		for key, state := range stepStates(ready) {
			s.Equal(types.PaymentImportStepStateDone, state, key)
		}
		s.Nil(ready.ETASeconds)
		s.Equal(map[types.MatchClassification]int{types.MatchClassificationExactMatch: 1, types.MatchClassificationUnknownCustomer: 2}, ready.Counts)
		s.Equal(dto.PaymentImportAIProgress{OK: 3}, ready.AI)
		s.Equal(3, gate.calls)

		list, err := matching.ListTransactions(ctx, &types.TransactionFilter{QueryFilter: types.NewNoLimitQueryFilter(), Include: types.TransactionListIncludeSummary})
		s.Require().NoError(err)
		s.Empty(processingLines(list))
		s.Equal(3, list.Summary.Counts[types.PaymentViewNeedsReview], "the exact match, the unknown payer and the payout")
		_, hasUnmatched := list.Summary.Counts["unmatched"]
		s.False(hasUnmatched, "there is no unmatched tab")
	})

	s.Run("a file left half classified reads as interrupted and resumes", func() {
		unknown := committed.Rows[1].BankTransactionID
		s.Require().NoError(s.GetStores().BankTransactionRepo.SaveSuggestion(ctx, &bankline.BankTransaction{
			ID: unknown, BaseModel: types.BaseModel{UpdatedAt: time.Now()},
		}))
		interrupted, err := imports.Progress(ctx, sha)
		s.Require().NoError(err)
		s.Equal(types.PaymentImportRunStateInterrupted, interrupted.State)
		s.Equal(2, interrupted.Steps[3].Done)
		s.Equal(types.PaymentImportStepStateQueued, interrupted.Steps[3].State, "nothing is running")
		s.Equal(0, interrupted.Steps[3].Percent, "a queued step never shows a filled bar")
		s.Equal(3, interrupted.Steps[3].Total)

		_, err = imports.Resume(ctx, sha)
		s.Require().NoError(err)
		s.readyProgress(temporal, matching, imports, sha)
		rec, err := s.GetStores().BankTransactionRepo.Get(ctx, unknown)
		s.Require().NoError(err)
		s.Equal(types.MatchClassificationUnknownCustomer, *rec.Classification)
	})

	s.Run("resume reruns lines classified by older rules, leaving lines a person touched alone", func() {
		exact, unknown := committed.Rows[0].BankTransactionID, committed.Rows[1].BankTransactionID
		old := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
		s.Require().NoError(s.GetStores().BankTransactionRepo.SaveSuggestion(ctx, &bankline.BankTransaction{
			ID: unknown, Classification: lo.ToPtr(types.MatchClassificationAmbiguousMatch), ClassificationVersion: lo.ToPtr("v3"),
			ClassifiedAt: &old, BaseModel: types.BaseModel{UpdatedAt: old},
		}))
		touched, err := s.GetStores().BankTransactionRepo.Get(ctx, exact)
		s.Require().NoError(err)
		touched.ClassificationVersion, touched.ClassifiedAt = lo.ToPtr("v3"), &old
		s.Require().NoError(s.GetStores().BankTransactionRepo.SaveSuggestion(ctx, touched))
		touched.CustomerID = lo.ToPtr("cust_ember")
		s.Require().NoError(s.GetStores().BankTransactionRepo.Update(ctx, touched))
		calls := gate.calls

		_, err = imports.Resume(ctx, sha)
		s.Require().NoError(err)
		s.readyProgress(temporal, matching, imports, sha)

		rec, err := s.GetStores().BankTransactionRepo.Get(ctx, unknown)
		s.Require().NoError(err)
		s.Equal(paymentClassifierVersion, lo.FromPtr(rec.ClassificationVersion), "the old line runs again under the current rules")
		s.Equal(types.MatchClassificationUnknownCustomer, *rec.Classification)
		s.Equal(types.AIStatusOK, rec.MatchEvidence.AIStatus, "with the AI reading it")
		s.Equal(calls, gate.calls, "the same question is answered from the AI cache, not asked again")

		rec, err = s.GetStores().BankTransactionRepo.Get(ctx, exact)
		s.Require().NoError(err)
		s.Equal("v3", lo.FromPtr(rec.ClassificationVersion), "a line whose customer a person chose is left alone")
		s.True(old.Equal(*rec.ClassifiedAt))
	})

	s.Run("a suggestion saved after resume read the line is kept", func() {
		unknown := committed.Rows[1].BankTransactionID
		before, err := s.GetStores().BankTransactionRepo.Get(ctx, unknown)
		s.Require().NoError(err)
		staleParams := params
		staleParams.BankTransactionRepo = staleVersionLines{s.GetStores().BankTransactionRepo}
		stale := NewPaymentImportService(staleParams, matching)
		temporal.on(stale)
		_, err = stale.Resume(ctx, sha)
		s.Require().NoError(err)
		s.Require().NoError(temporal.finish(ctx, matching))

		after, err := s.GetStores().BankTransactionRepo.Get(ctx, unknown)
		s.Require().NoError(err)
		s.Equal(paymentClassifierVersion, lo.FromPtr(after.ClassificationVersion))
		s.True(before.ClassifiedAt.Equal(*after.ClassifiedAt), "the newer suggestion is not reset")
	})

	s.Run("resume asks the AI again where it failed, timed out or was over the allowance", func() {
		unknown, payout := committed.Rows[1].BankTransactionID, committed.Rows[2].BankTransactionID
		now := time.Now()
		for id, status := range map[string]types.AIStatus{unknown: types.AIStatusFailed, payout: types.AIStatusNotConfigured} {
			line, err := s.GetStores().BankTransactionRepo.Get(ctx, id)
			s.Require().NoError(err)
			line.MatchEvidence = &types.MatchEvidence{AIStatus: status, CustomerSignals: []types.CustomerSignal{}}
			line.ClassifiedAt, line.UpdatedAt = &now, now
			s.Require().NoError(s.GetStores().BankTransactionRepo.SaveSuggestion(ctx, line))
		}
		progress, err := imports.Progress(ctx, sha)
		s.Require().NoError(err)
		s.Equal(1, progress.AI.Retryable, "the failed line; NOT_CONFIGURED is never retried")

		offParams := params
		offParams.Config = &config.Configuration{}
		offImports := NewPaymentImportService(offParams, NewPaymentMatchingService(offParams, gate))
		temporal.on(offImports)
		offProgress, err := offImports.Progress(ctx, sha)
		s.Require().NoError(err)
		s.Zero(offProgress.AI.Retryable, "nothing is retryable while the AI is not configured")
		off, err := offImports.Resume(ctx, sha)
		s.Require().NoError(err)
		s.Zero(off.AIRetried, "nothing is retried while the AI is not configured")

		resumed, err := imports.Resume(ctx, sha)
		s.Require().NoError(err)
		s.Equal(1, resumed.AIRetried)
		s.readyProgress(temporal, matching, imports, sha)
		rec, err := s.GetStores().BankTransactionRepo.Get(ctx, unknown)
		s.Require().NoError(err)
		s.Equal(types.AIStatusOK, rec.MatchEvidence.AIStatus, "asked again, answered from the cache")
		rec, err = s.GetStores().BankTransactionRepo.Get(ctx, payout)
		s.Require().NoError(err)
		s.Equal(types.AIStatusNotConfigured, rec.MatchEvidence.AIStatus, "left as it was")
	})

	s.Run("a confirmed line counts as done", func() {
		exact := committed.Rows[0].BankTransactionID
		_, err := matching.Confirm(ctx, exact, dto.ConfirmBankTransactionRequest{CustomerID: lo.ToPtr("cust_ember"), Split: split(0, pays("inv_MOCK-ND-45", 9065))})
		s.Require().NoError(err)
		progress := s.readyProgress(temporal, matching, imports, sha)
		s.Equal(3, progress.Steps[3].Done)
		s.Equal(0, progress.Counts[types.MatchClassificationExactMatch], "counts are of the lines still pending")
	})

	s.Run("a file that created nothing has no progress", func() {
		_, err := imports.Progress(ctx, "no-such-file")
		s.Error(err)
	})
}

func TestImportProgressStepPercent(t *testing.T) {
	s := &paymentImportService{matching: &paymentMatchingService{}}
	for name, tc := range map[string]struct {
		done, total int
		working     bool
		state       types.PaymentImportStepState
		percent     int
	}{
		"queued with lines an interrupted run finished": {7, 9, false, types.PaymentImportStepStateQueued, 0},
		"queued with nothing done":                      {0, 9, false, types.PaymentImportStepStateQueued, 0},
		"working":                                       {7, 9, true, types.PaymentImportStepStateWorking, 77},
		"done":                                          {9, 9, false, types.PaymentImportStepStateDone, 100},
		"nothing to do":                                 {0, 0, false, types.PaymentImportStepStateDone, 100},
	} {
		step := s.step(types.PaymentImportStepMatchingInvoices, tc.done, tc.total, tc.working)
		require.Equal(t, tc.state, step.State, name)
		require.Equal(t, tc.percent, step.Percent, name)
		require.Equal(t, tc.done, step.Done, name)
	}
}

// The ETA comes from the running run's own lines: lines an earlier run finished never make it look nearly done.
func TestImportProgressETACountsOnlyTheRunsWork(t *testing.T) {
	s := &paymentImportService{matching: &paymentMatchingService{}}
	started := time.Now().Add(-10 * time.Second)
	counts := &bankline.ImportProgress{Total: 9, Identified: 8, Matched: 8}

	resp := s.progressResponse(counts, &importRun{startedAt: started, lines: 1})
	require.Nil(t, resp.ETASeconds, "the run has done nothing of its own yet")

	counts.Identified = 9
	resp = s.progressResponse(counts, &importRun{startedAt: started, lines: 1})
	require.NotNil(t, resp.ETASeconds)
	require.InDelta(t, 10, *resp.ETASeconds, 1, "half of the run's work took 10s")
}

// A second start of a file's classification, from a double click, Resume or another server, joins the running
// workflow: one workflow ID per tenant, environment and file, and Resume starts nothing while it runs.
func (s *PaymentMatchingSuite) TestADuplicateImportStartJoinsTheRunningWorkflow() {
	ctx := s.GetContext()
	temporal := newFakeTemporal().use(s)
	imports := NewPaymentImportService(s.serviceParams, NewPaymentMatchingService(s.serviceParams, nil))
	temporal.on(imports)
	csv := []byte("Date,Narration,Payer,Credit,Currency\n2026-11-20,NEFT CR MOCK-ND-45,EMBER FOODS,9065.00,USD\n")
	sum := sha256.Sum256(csv)
	sha := hex.EncodeToString(sum[:])

	committed, err := imports.Commit(ctx, upload("twice.csv", csv, dto.PaymentImportRequest{BankAccountLabel: "Twice Bank"}))
	s.Require().NoError(err)
	s.Nil(s.line(ctx, committed.Rows[0].BankTransactionID).ClassifiedAt, "classified by the workflow, not the request")
	s.Require().Len(temporal.starts, 1)
	start := temporal.starts[0]
	s.Equal(models.BankStatementClassificationWorkflowID(types.GetTenantID(ctx), types.GetEnvironmentID(ctx), sha), start.ID)
	s.False(start.WorkflowExecutionErrorWhenAlreadyStarted, "a start while it runs is handed the running workflow")
	s.Equal(types.TemporalBankStatementClassificationWorkflow.TaskQueueName(), start.TaskQueue)

	imports.(*paymentImportService).classifyImported(ctx, sha, []string{committed.Rows[0].BankTransactionID})
	s.Len(temporal.running, 1, "the second start joined the first run")
	s.Equal(start.ID, temporal.starts[1].ID)

	progress, err := imports.Resume(ctx, sha)
	s.Require().NoError(err)
	s.Equal(types.PaymentImportRunStateRunning, progress.State)
	s.Equal(1, progress.Total)
	s.Len(temporal.starts, 2, "Resume starts nothing while the run is open")

	s.readyProgress(temporal, NewPaymentMatchingService(s.serviceParams, nil), imports, sha)
	s.NotNil(s.line(ctx, committed.Rows[0].BankTransactionID).ClassifiedAt)
}

// While Temporal is off, an import is classified before the commit answers.
func (s *PaymentMatchingSuite) TestImportWithTemporalOffClassifiesBeforeAnswering() {
	ctx := s.GetContext()
	s.Require().Nil(s.imports.(*paymentImportService).temporal())
	csv := "Date,Narration,Payer,Credit,Currency\n2026-11-20,NEFT CR MOCK-ND-45,EMBER FOODS,9065.00,USD\n"
	committed, err := s.imports.Commit(ctx, upload("off.csv", []byte(csv), dto.PaymentImportRequest{BankAccountLabel: "Off Bank"}))
	s.Require().NoError(err)
	s.False(committed.ClassificationPending)
	s.Equal(types.PaymentImportRunStateReady, committed.Progress.State)
	s.Equal(types.MatchClassificationExactMatch, lo.FromPtr(s.line(ctx, committed.Rows[0].BankTransactionID).Classification))
}
