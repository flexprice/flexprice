package banktransaction

import (
	"context"
	"strings"

	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
	"github.com/samber/lo"
)

// searchResolveLimit is how many customers, and how many invoices, a search term resolves to.
const searchResolveLimit = 100

func (s *bankTransactionService) Get(ctx context.Context, id string) (*bankline.BankTransaction, error) {
	return s.BankTransactionRepo.Get(ctx, id)
}

func (s *bankTransactionService) List(ctx context.Context, filter *types.BankTransactionFilter) ([]*bankline.BankTransaction, int, error) {
	filter.SplitLists()
	if err := validator.ValidateRequest(filter); err != nil {
		return nil, 0, err
	}
	if err := s.resolveSearch(ctx, filter); err != nil {
		return nil, 0, err
	}
	lines, err := s.BankTransactionRepo.List(ctx, filter)
	if err != nil {
		return nil, 0, err
	}
	total, err := s.BankTransactionRepo.Count(ctx, filter)
	if err != nil {
		return nil, 0, err
	}
	return lines, total, nil
}

func (s *bankTransactionService) Summary(ctx context.Context, filter *types.BankTransactionFilter) (*bankline.Summary, error) {
	filter.SplitLists()
	if err := validator.ValidateRequest(filter); err != nil {
		return nil, err
	}
	if err := s.resolveSearch(ctx, filter); err != nil {
		return nil, err
	}
	return s.BankTransactionRepo.Summary(ctx, filter)
}

// resolveSearch sets the customers whose name or external id contains Q and the invoices whose number contains it, at
// most searchResolveLimit of each kind, so Q also finds the lines linked to them.
func (s *bankTransactionService) resolveSearch(ctx context.Context, filter *types.BankTransactionFilter) error {
	q := strings.TrimSpace(filter.Q)
	if q == "" {
		return nil
	}
	contains := func(field string) []*types.FilterCondition {
		return []*types.FilterCondition{{
			Field:    lo.ToPtr(field),
			Operator: lo.ToPtr(types.CONTAINS),
			DataType: lo.ToPtr(types.DataTypeString),
			Value:    &types.Value{String: lo.ToPtr(q)},
		}}
	}
	page := func() *types.QueryFilter {
		f := types.NewDefaultQueryFilter()
		f.Limit = lo.ToPtr(searchResolveLimit)
		return f
	}
	var customerIDs []string
	for _, field := range []string{"name", "external_id"} {
		customers, err := s.CustomerRepo.List(ctx, &types.CustomerFilter{QueryFilter: page(), Filters: contains(field)})
		if err != nil {
			return err
		}
		customerIDs = append(customerIDs, lo.Map(customers, func(c *customer.Customer, _ int) string { return c.ID })...)
	}
	invoices, err := s.InvoiceRepo.List(ctx, &types.InvoiceFilter{QueryFilter: page(), Filters: contains("invoice_number"), SkipLineItems: true})
	if err != nil {
		return err
	}
	filter.SearchCustomerIDs = lo.Uniq(customerIDs)
	filter.SearchInvoiceIDs = lo.Map(invoices, func(inv *invoice.Invoice, _ int) string { return inv.ID })
	return nil
}

func (s *bankTransactionService) ListImports(ctx context.Context, filter *types.QueryFilter) ([]*bankline.StatementFile, int, error) {
	if err := validator.ValidateRequest(filter); err != nil {
		return nil, 0, err
	}
	return s.BankTransactionRepo.ListImports(ctx, filter)
}

func (s *bankTransactionService) ImportProgress(ctx context.Context, fileSHA256 string) (*bankline.ImportProgress, error) {
	progress, err := s.BankTransactionRepo.ImportProgress(ctx, fileSHA256)
	if err != nil {
		return nil, err
	}
	if progress.Total == 0 {
		return nil, ierr.NewErrorf("no statement file %s", fileSHA256).
			WithHint("No bank transactions came from this statement file").
			WithReportableDetails(map[string]any{"file_sha256": fileSHA256}).
			Mark(ierr.ErrNotFound)
	}
	return progress, nil
}
