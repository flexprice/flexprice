package banktransaction

import (
	"context"
	"strings"

	"github.com/flexprice/flexprice/internal/api/dto"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/domain/paymentmatching"
	"github.com/flexprice/flexprice/internal/ee/service/customerdirectory"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

func (s *paymentMatchingService) ListCustomerAliases(ctx context.Context, customerID string, filter *types.QueryFilter) (*dto.ListCustomerAliasesResponse, error) {
	if filter == nil {
		filter = types.NewDefaultQueryFilter()
	}
	if filter.Limit == nil {
		filter.Limit = lo.ToPtr(types.GetDefaultFilter().Limit)
	}
	aliases, total, err := s.CustomerAliasRepo.List(ctx, customerID, filter.GetLimit(), filter.GetOffset())
	if err != nil {
		return nil, err
	}
	names, err := s.customerNames(ctx, lo.Uniq(lo.Map(aliases, func(a *paymentmatching.CustomerAlias, _ int) string { return a.CustomerID })))
	if err != nil {
		return nil, err
	}
	resp := &dto.ListCustomerAliasesResponse{
		Items:      make([]*dto.CustomerAliasResponse, 0, len(aliases)),
		Pagination: types.NewPaginationResponse(total, filter.GetLimit(), filter.GetOffset()),
	}
	for _, a := range aliases {
		resp.Items = append(resp.Items, &dto.CustomerAliasResponse{
			ID:         a.ID,
			Customer:   s.customerRef(&a.CustomerID, names),
			Kind:       a.Kind,
			Value:      a.ValueNormalized,
			SourceType: a.SourceType,
			SourceID:   a.SourceID,
			CreatedBy:  a.CreatedBy,
			CreatedAt:  a.CreatedAt,
		})
	}
	return resp, nil
}

func (s *paymentMatchingService) DeleteCustomerAlias(ctx context.Context, aliasID string) error {
	return s.CustomerAliasRepo.Delete(ctx, aliasID)
}

// learnPayer remembers the payer details of a line a person confirmed for a customer, so the next line from that payer
// resolves to the customer: the payer's account, and its name only when it came from a payer column rather than a guess
// from the narration, and never a generic one. A failure is logged: the money is placed.
func (s *paymentMatchingService) learnPayer(ctx context.Context, line *bankline.BankTransaction, customerID string) {
	if customerID == "" {
		return
	}
	values := map[types.CustomerAliasKind]string{
		types.CustomerAliasKindAccount: strings.ToUpper(strings.TrimSpace(lo.FromPtr(line.PayerAccount))),
	}
	if name := customerdirectory.NormalizeName(lo.FromPtr(line.PayerName)); !s.payerNameGuessed(line) && s.isSpecificName(name) {
		values[types.CustomerAliasKindName] = name
	}
	for kind, value := range values {
		if value == "" {
			continue
		}
		alias := &paymentmatching.CustomerAlias{
			ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER_ALIAS),
			CustomerID:      customerID,
			Kind:            kind,
			ValueNormalized: value,
			SourceType:      lo.ToPtr(types.CustomerAliasSourceBankTransaction),
			SourceID:        &line.ID,
			BaseModel:       types.GetDefaultBaseModel(ctx),
		}
		if err := s.CustomerAliasRepo.Create(ctx, alias); err != nil {
			s.Logger.Error(ctx, "failed to learn the payer alias", "error", err, "bank_transaction_id", line.ID, "kind", kind)
		}
	}
}

// forgetPayer drops the aliases a line taught for a customer when its confirmation is undone; best effort.
func (s *paymentMatchingService) forgetPayer(ctx context.Context, lineID, customerID string) {
	if customerID == "" {
		return
	}
	if err := s.CustomerAliasRepo.DeactivateLearned(ctx, lineID, customerID); err != nil {
		s.Logger.Error(ctx, "failed to forget the payer aliases", "error", err, "bank_transaction_id", lineID)
	}
}

// payerNameGuessed reports a payer name the statement import read out of the narration.
func (s *paymentMatchingService) payerNameGuessed(line *bankline.BankTransaction) bool {
	return line.Evidence().PayerGuessed
}

// isSpecificName is a name of at least three letters with a word that is not generic banking text.
func (s *paymentMatchingService) isSpecificName(name string) bool {
	if len(strings.ReplaceAll(name, " ", "")) < 3 {
		return false
	}
	return lo.SomeBy(strings.Fields(name), func(word string) bool { return !genericPayerWords[word] })
}
