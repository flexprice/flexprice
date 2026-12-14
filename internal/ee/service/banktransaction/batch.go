package banktransaction

import (
	"context"
	"sort"
	"strings"

	cerrors "github.com/cockroachdb/errors"

	"github.com/flexprice/flexprice/internal/api/dto"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

func (s *paymentMatchingService) ConfirmBatch(ctx context.Context, req dto.ConfirmBatchRequest) (*dto.ConfirmBatchResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if req.AutoApply {
		return s.confirmAutoApplicable(ctx, req)
	}
	if req.DryRun {
		return s.dryRunExact(ctx, req)
	}

	ids := lo.Uniq(req.IDs)
	hasMore := false
	if len(ids) == 0 {
		lines, err := s.exactSuggestions(ctx, req)
		if err != nil {
			return nil, err
		}
		ids = lo.Map(lines, func(line *bankline.BankTransaction, _ int) string { return line.ID })
		if len(ids) > confirmBatchMax {
			ids, hasMore = ids[:confirmBatchMax], true
		}
	}
	resp := newBatchResponse(len(ids))
	resp.HasMore = hasMore
	for _, id := range ids {
		item := s.confirmSuggestion(ctx, id, req.Currency)
		switch item.Result {
		case batchConfirmed:
			resp.Confirmed++
		case batchAlreadyConfirmed:
			resp.AlreadyConfirmed++
		case batchSkipped:
			resp.Skipped++
		default:
			resp.Failed++
		}
		resp.Items = append(resp.Items, item)
	}
	return resp, nil
}

func newBatchResponse(capacity int) *dto.ConfirmBatchResponse {
	return &dto.ConfirmBatchResponse{Items: make([]*dto.ConfirmBatchItem, 0, capacity), ByCurrency: []dto.ConfirmBatchCurrencyTotal{}}
}

// dryRunExact counts the exact suggestions a batch would confirm, the request's ids or the range's, writing nothing.
func (s *paymentMatchingService) dryRunExact(ctx context.Context, req dto.ConfirmBatchRequest) (*dto.ConfirmBatchResponse, error) {
	var lines []*bankline.BankTransaction
	var err error
	if len(req.IDs) > 0 {
		filter := types.NewNoLimitBankTransactionFilter()
		filter.IDs = lo.Uniq(req.IDs)
		lines, err = s.BankTransactionRepo.List(ctx, filter)
	} else {
		lines, err = s.exactSuggestions(ctx, req)
	}
	if err != nil {
		return nil, err
	}
	return s.countQualifying(ctx, lines, s.exactGuard(req.Currency))
}

// countQualifying is a dry run's answer: the lines the guard accepts, at most confirmBatchMax of them, with has_more
// set when more qualify, and their count and amount per currency.
func (s *paymentMatchingService) countQualifying(ctx context.Context, lines []*bankline.BankTransaction, guard confirmGuard) (*dto.ConfirmBatchResponse, error) {
	resp := newBatchResponse(len(lines))
	byCurrency := map[string]int{}
	for _, line := range lines {
		ok, err := guard(ctx, line)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if resp.WouldConfirm == confirmBatchMax {
			resp.HasMore = true
			break
		}
		resp.WouldConfirm++
		resp.Items = append(resp.Items, &dto.ConfirmBatchItem{ID: line.ID, Result: batchWouldConfirm})
		index, seen := byCurrency[line.Currency]
		if !seen {
			index = len(resp.ByCurrency)
			byCurrency[line.Currency] = index
			resp.ByCurrency = append(resp.ByCurrency, dto.ConfirmBatchCurrencyTotal{Currency: line.Currency})
		}
		resp.ByCurrency[index].Count++
		resp.ByCurrency[index].Amount = resp.ByCurrency[index].Amount.Add(line.Amount)
	}
	sort.Slice(resp.ByCurrency, func(i, j int) bool { return resp.ByCurrency[i].Currency < resp.ByCurrency[j].Currency })
	return resp, nil
}

// exactSuggestions are the PENDING EXACT_MATCH lines received in the request's range, one more than a batch confirms at
// most.
func (s *paymentMatchingService) exactSuggestions(ctx context.Context, req dto.ConfirmBatchRequest) ([]*bankline.BankTransaction, error) {
	var found []*bankline.BankTransaction
	for offset := 0; ; offset += confirmBatchPageSize {
		filter := &types.TransactionFilter{
			QueryFilter:     types.NewDefaultQueryFilter(),
			View:            types.PaymentViewNeedsReview,
			Classifications: []types.MatchClassification{types.MatchClassificationExactMatch},
			ReceivedFrom:    req.ReceivedFrom,
			ReceivedTo:      req.ReceivedTo,
			Currency:        req.Currency,
		}
		filter.Limit, filter.Offset = lo.ToPtr(confirmBatchPageSize), lo.ToPtr(offset)
		lines, _, err := s.BankTransactionRepo.ListPage(ctx, filter)
		if err != nil {
			return nil, err
		}
		found = append(found, lines...)
		if len(lines) < confirmBatchPageSize || len(found) > confirmBatchMax {
			return found, nil
		}
	}
}

// confirmSuggestion confirms one line as it stands, only when it is still an exact suggestion under its lock.
func (s *paymentMatchingService) confirmSuggestion(ctx context.Context, id, currency string) *dto.ConfirmBatchItem {
	item := &dto.ConfirmBatchItem{ID: id}
	result, _, err := s.confirm(ctx, id, dto.ConfirmBankTransactionRequest{}, s.exactGuard(currency))
	if err != nil {
		item.Result, item.Error = batchFailed, s.batchError(ctx, id, err)
		return item
	}
	item.Result = result
	return item
}

// batchError is what a batch item says about its failed line: the error's customer-facing hint, as the API answers a
// single confirm, never its internal text, which is logged.
func (s *paymentMatchingService) batchError(ctx context.Context, id string, err error) string {
	s.Logger.Info(ctx, "a batch could not confirm a bank transaction", "error", err, "bank_transaction_id", id)
	for _, hint := range cerrors.GetAllHints(err) {
		if hint = strings.TrimSpace(hint); hint != "" {
			return hint
		}
	}
	return "Could not confirm this line"
}

// confirmAutoApplicable confirms, as the person asking, the PENDING lines the auto-apply rule would confirm at the
// setting's min_confidence (the given ids, else every pending line in the range and currency), oldest first; each is
// checked again under its lock. A dry run only counts them.
func (s *paymentMatchingService) confirmAutoApplicable(ctx context.Context, req dto.ConfirmBatchRequest) (*dto.ConfirmBatchResponse, error) {
	cfg, err := service.BankTransactionAutoApply(ctx, s.ServiceParams)
	if err != nil {
		return nil, err
	}
	minConfidence := cfg.MinConfidence
	if minConfidence.IsZero() {
		minConfidence = types.BankTransactionAutoApplyMinConfidence
	}
	lines, err := s.autoApplyCandidates(ctx, req)
	if err != nil {
		return nil, err
	}

	guard := func(ctx context.Context, line *bankline.BankTransaction) (bool, error) {
		return s.qualifiesForAutoApply(ctx, line, minConfidence)
	}
	if req.DryRun {
		return s.countQualifying(ctx, lines, guard)
	}

	resp := newBatchResponse(len(lines))
	// Without ids the batch confirms at most confirmBatchMax qualifying lines; the guard runs again under each lock.
	qualifying := lines
	if len(req.IDs) == 0 {
		qualifying = nil
		for _, line := range lines {
			ok, err := guard(ctx, line)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			if len(qualifying) == confirmBatchMax {
				resp.HasMore = true
				break
			}
			qualifying = append(qualifying, line)
		}
	}
	for _, line := range qualifying {
		item := &dto.ConfirmBatchItem{ID: line.ID}
		result, _, err := s.confirm(ctx, line.ID, dto.ConfirmBankTransactionRequest{}, guard)
		switch {
		case err != nil:
			item.Result, item.Error = batchFailed, s.batchError(ctx, line.ID, err)
			resp.Failed++
		case result == batchConfirmed:
			item.Result = result
			resp.Confirmed++
		case result == batchAlreadyConfirmed:
			item.Result = result
			resp.AlreadyConfirmed++
		default:
			item.Result = result
			resp.Skipped++
		}
		resp.Items = append(resp.Items, item)
	}
	return resp, nil
}

// autoApplyCandidates are the PENDING lines a batch by the auto-apply rule looks at, oldest value date first: the
// request's ids, else every pending line in its received range and currency.
func (s *paymentMatchingService) autoApplyCandidates(ctx context.Context, req dto.ConfirmBatchRequest) ([]*bankline.BankTransaction, error) {
	filter := types.NewNoLimitBankTransactionFilter()
	filter.ReconciliationStatuses = []types.BankTransactionStatus{types.BankTransactionStatusPending}
	filter.IDs = lo.Uniq(req.IDs)
	lines, err := s.BankTransactionRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	var kept []*bankline.BankTransaction
	for _, line := range lines {
		if req.Currency != "" && !types.IsMatchingCurrency(line.Currency, req.Currency) {
			continue
		}
		if req.ReceivedFrom != nil && line.ValueDate.Before(*req.ReceivedFrom) {
			continue
		}
		// received_to is exclusive, as in the transactions grid.
		if req.ReceivedTo != nil && !line.ValueDate.Before(*req.ReceivedTo) {
			continue
		}
		kept = append(kept, line)
	}
	sort.SliceStable(kept, func(i, j int) bool { return kept[i].ValueDate.Before(kept[j].ValueDate) })
	return kept, nil
}
