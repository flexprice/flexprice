package banktransaction

import (
	"context"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/paymentmatching"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

func (s *paymentMatchingService) ConfirmBatch(ctx context.Context, req dto.ConfirmBatchRequest) (*dto.ConfirmBatchResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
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
	result, err := s.confirm(ctx, id, dto.ConfirmBankTransactionRequest{}, &exactSuggestion{currency: currency})
	if err != nil {
		item.Result, item.Error = batchFailed, err.Error()
		return item
	}
	item.Result = result
	return item
}
