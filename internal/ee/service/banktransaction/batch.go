package banktransaction

import (
	"context"
	"sort"

	"github.com/flexprice/flexprice/internal/api/dto"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/domain/paymentmatching"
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
	ids := lo.Uniq(req.IDs)
	if len(ids) == 0 {
		var err error
		if ids, err = s.exactSuggestions(ctx, req); err != nil {
			return nil, err
		}
	}
	resp := &dto.ConfirmBatchResponse{Items: make([]*dto.ConfirmBatchItem, 0, len(ids))}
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

// exactSuggestions are the PENDING EXACT_MATCH lines received in the request's range.
func (s *paymentMatchingService) exactSuggestions(ctx context.Context, req dto.ConfirmBatchRequest) ([]string, error) {
	var ids []string
	for offset := 0; ; offset += confirmBatchPageSize {
		filter := &types.TransactionFilter{
			QueryFilter:     types.NewDefaultQueryFilter(),
			View:            types.PaymentViewNeedsReview,
			Kind:            types.TransactionKindBankTransaction,
			Classifications: []types.MatchClassification{types.MatchClassificationExactMatch},
			ReceivedFrom:    req.ReceivedFrom,
			ReceivedTo:      req.ReceivedTo,
			Currency:        req.Currency,
		}
		filter.Limit, filter.Offset = lo.ToPtr(confirmBatchPageSize), lo.ToPtr(offset)
		page, err := s.TransactionRepo.List(ctx, filter)
		if err != nil {
			return nil, err
		}
		ids = append(ids, lo.Map(page.Items, func(ref paymentmatching.TransactionRef, _ int) string { return ref.ID })...)
		if len(page.Items) < confirmBatchPageSize {
			return ids, nil
		}
	}
}

// confirmSuggestion confirms one line as it stands, only when it is still an exact suggestion under its lock.
func (s *paymentMatchingService) confirmSuggestion(ctx context.Context, id, currency string) *dto.ConfirmBatchItem {
	item := &dto.ConfirmBatchItem{ID: id}
	result, err := s.confirm(ctx, id, dto.ConfirmBankTransactionRequest{}, s.exactGuard(currency))
	if err != nil {
		item.Result, item.Error = batchFailed, err.Error()
		return item
	}
	item.Result = result
	return item
}

// confirmAutoApplicable confirms, as the person asking, the PENDING lines the auto-apply rule would confirm at the
// setting's min_confidence (the given ids, else every pending line in the range and currency), oldest first; each is
// checked again under its lock. A dry run only counts them.
func (s *paymentMatchingService) confirmAutoApplicable(ctx context.Context, req dto.ConfirmBatchRequest) (*dto.ConfirmBatchResponse, error) {
	cfg, err := s.hooks.autoApplySetting(ctx)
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

	resp := &dto.ConfirmBatchResponse{Items: make([]*dto.ConfirmBatchItem, 0, len(lines))}
	guard := func(ctx context.Context, line *bankline.BankTransaction) (bool, error) {
		return s.qualifiesForAutoApply(ctx, line, minConfidence)
	}
	if req.DryRun {
		byCurrency := map[string]int{}
		for _, line := range lines {
			ok, err := guard(ctx, line)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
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

	for _, line := range lines {
		item := &dto.ConfirmBatchItem{ID: line.ID}
		result, err := s.confirm(ctx, line.ID, dto.ConfirmBankTransactionRequest{}, guard)
		switch {
		case err != nil:
			item.Result, item.Error = batchFailed, err.Error()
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
		if req.ReceivedTo != nil && line.ValueDate.After(*req.ReceivedTo) {
			continue
		}
		kept = append(kept, line)
	}
	sort.SliceStable(kept, func(i, j int) bool { return kept[i].ValueDate.Before(kept[j].ValueDate) })
	return kept, nil
}
