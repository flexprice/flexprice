package banktransaction

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

func (s *paymentImportService) Progress(ctx context.Context, fileSHA256 string) (*dto.PaymentImportProgressResponse, error) {
	// Counts come from the writer: a poll right after the import commits must not read a lagging replica.
	ctx = types.WithForceWriter(ctx)
	// The run is read before the counts: a run that ends in between then still has its final counts read.
	run := s.runningImport(ctx, s.Logger, fileSHA256)
	counts, err := s.BankTransactionRepo.ImportProgress(ctx, fileSHA256)
	if err != nil {
		return nil, err
	}
	if counts.Total == 0 {
		return nil, ierr.NewError("no bank transactions from this file").
			WithHint("No bank transaction was imported from a file with this content hash").
			WithReportableDetails(map[string]any{"content_sha256": fileSHA256}).
			Mark(ierr.ErrNotFound)
	}
	return s.progressResponse(counts, run), nil
}

// Resume classifies the file's unclassified PENDING lines, and re-runs those no person chose for that an older rules
// version classified or whose AI call is retryable; their suggestion is cleared first, while unchanged.
func (s *paymentImportService) Resume(ctx context.Context, fileSHA256 string) (*dto.PaymentImportProgressResponse, error) {
	progress, err := s.Progress(ctx, fileSHA256)
	if err != nil || progress.State == types.PaymentImportRunStateRunning {
		return progress, err
	}

	filter := types.NewNoLimitBankTransactionFilter()
	filter.FileSHA256 = &fileSHA256
	filter.ReconciliationStatuses = []types.BankTransactionStatus{types.BankTransactionStatusPending}
	lines, err := s.BankTransactionRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	var pending []string
	retried := 0
	for _, line := range lines {
		retryAI := s.aiRetryable(line)
		switch {
		case line.ClassifiedAt == nil:
			pending = append(pending, line.ID)
		case retryAI || s.classifiedByOlderRules(line):
			// Reset only the suggestion read above: a run or a person may have changed the line since.
			reset, err := s.BankTransactionRepo.ResetSuggestion(ctx, &bankline.BankTransaction{
				ID: line.ID, MatchEvidence: &types.MatchEvidence{PayerGuessed: line.Evidence().PayerGuessed},
				BaseModel: types.BaseModel{UpdatedAt: clock.Now()},
			}, lo.FromPtr(line.ClassificationVersion))
			if err != nil {
				return nil, err
			}
			if reset {
				pending = append(pending, line.ID)
				retried += lo.Ternary(retryAI, 1, 0)
			}
		}
	}
	if len(pending) == 0 {
		return progress, nil
	}
	s.classifyImported(ctx, fileSHA256, pending)
	resumed, err := s.Progress(ctx, fileSHA256)
	if err != nil {
		return nil, err
	}
	resumed.AIRetried = retried
	return resumed, nil
}

// aiRetryable reports a classified line no person chose for whose AI call is retryable, while the AI is configured.
func (s *paymentImportService) aiRetryable(line *bankline.BankTransaction) bool {
	if line.ClassifiedAt == nil || line.HasPersonChoice() || !s.matching.matcher.available() {
		return false
	}
	return line.Evidence().AIStatus.Retryable()
}

// classifiedByOlderRules reports a classified line no person chose for that an earlier rules version classified.
func (s *paymentImportService) classifiedByOlderRules(line *bankline.BankTransaction) bool {
	if line.ClassifiedAt == nil || line.HasPersonChoice() {
		return false
	}
	return lo.FromPtr(line.ClassificationVersion) != paymentClassifierVersion
}

// progressResponse builds the progress screen from the stored counts and the run in flight, if any. Lines a person
// already decided count as done in every step.
func (s *paymentImportService) progressResponse(counts *bankline.ImportProgress, run *importRun) *dto.PaymentImportProgressResponse {
	classified, identified, matched := counts.Total, counts.Identified, counts.Matched

	state := types.PaymentImportRunStateInterrupted
	switch {
	case run != nil:
		state = types.PaymentImportRunStateRunning
	case matched >= classified:
		state = types.PaymentImportRunStateReady
	}
	running := state == types.PaymentImportRunStateRunning

	resp := &dto.PaymentImportProgressResponse{
		ContentSHA256: counts.FileSHA256,
		FileName:      counts.FileName,
		State:         state,
		Total:         counts.Total,
		StartedAt:     lo.ToPtr(counts.CreatedAt),
		Counts:        counts.Classifications,
		AI: dto.PaymentImportAIProgress{
			OK:        counts.AIStatuses[types.AIStatusOK],
			Failed:    counts.AIStatuses[types.AIStatusFailed] + counts.AIStatuses[types.AIStatusTimedOut],
			Skipped:   counts.AIStatuses[types.AIStatusSkippedBudget] + counts.AIStatuses[types.AIStatusNotConfigured],
			Retryable: lo.Ternary(s.matching.matcher.available(), counts.AIRetryable, 0),
		},
		Steps: []dto.PaymentImportProgressStep{
			s.step(types.PaymentImportStepReadingFile, counts.Total, counts.Total, false),
			s.step(types.PaymentImportStepSavingTransactions, counts.Total, counts.Total, false),
			s.step(types.PaymentImportStepIdentifyingCustomers, identified, classified, running),
			s.step(types.PaymentImportStepMatchingInvoices, matched, classified, running && identified >= classified),
			s.step(types.PaymentImportStepReadyForReview, lo.Ternary(state == types.PaymentImportRunStateReady, 1, 0), 1, false),
		},
	}
	if run != nil && !run.startedAt.IsZero() {
		resp.StartedAt = lo.ToPtr(run.startedAt)
		// The rate counts only this run's work: each of its lines is identified, then matched.
		left := 2*classified - identified - matched
		resp.ETASeconds = s.eta(run.startedAt, 2*run.lines-left, 2*run.lines)
	}
	return resp
}

// step is a progress step: done when everything is, working while its work is under way, else queued. A queued step
// reports 0 percent, so a bar never fills for work that is not running; done and total still count what an earlier,
// interrupted run finished.
func (s *paymentImportService) step(key types.PaymentImportStep, done, total int, working bool) dto.PaymentImportProgressStep {
	state := types.PaymentImportStepStateQueued
	switch {
	case done >= total:
		state = types.PaymentImportStepStateDone
	case working:
		state = types.PaymentImportStepStateWorking
	}
	percent := 0
	switch {
	case state == types.PaymentImportStepStateDone:
		percent = 100
	case state == types.PaymentImportStepStateWorking && total > 0:
		percent = min(done*100/total, 100)
	}
	return dto.PaymentImportProgressStep{Key: key, State: state, Done: done, Total: total, Percent: percent}
}

// eta extrapolates the time left from the run's rate so far; nil before anything is done.
func (s *paymentImportService) eta(startedAt time.Time, done, total int) *int {
	if done <= 0 || done >= total {
		return nil
	}
	elapsed := clock.Now().Sub(startedAt)
	left := time.Duration(float64(elapsed) * float64(total-done) / float64(done))
	return lo.ToPtr(int(left.Round(time.Second).Seconds()))
}
