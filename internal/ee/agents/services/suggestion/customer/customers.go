package customer

import (
	"context"
	"strings"

	domainCustomer "github.com/flexprice/flexprice/internal/domain/customer"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// resolveLimit is how many customers one exact-name lookup reads; a full page resolves nothing.
const resolveLimit = 50

// The customer service scopes every read to the tenant and environment in ctx.

func (s *CustomerSuggestionService) searchByName(ctx context.Context, query string, limit int) ([]*CustomerRecord, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return []*CustomerRecord{}, nil
	}
	rows, err := s.listCustomers(ctx, "name", query, limit)
	if err != nil {
		return nil, err
	}
	return lo.Map(rows, func(c *domainCustomer.Customer, _ int) *CustomerRecord { return NewCustomerRecord(c) }), nil
}

// searchByEmail finds the customers with an exact email, or with an email at a company domain.
func (s *CustomerSuggestionService) searchByEmail(ctx context.Context, emailOrDomain string, limit int) ([]*CustomerRecord, error) {
	value := strings.ToLower(strings.TrimSpace(emailOrDomain))
	keep := func(c *domainCustomer.Customer) bool { return strings.EqualFold(c.Email, value) }
	if !strings.Contains(value, "@") {
		domain := value
		if domain == "" || !strings.Contains(domain, ".") || isFreeMailDomain(domain) {
			return nil, ierr.NewError("unsupported email domain").
				WithHint("Search a company domain, not a free mail provider").
				Mark(ierr.ErrValidation)
		}
		value = "@" + domain
		keep = func(c *domainCustomer.Customer) bool { return CompanyDomain(c.Email) == domain }
	}
	rows, err := s.listCustomers(ctx, "email", value, limit)
	if err != nil {
		return nil, err
	}
	out := []*CustomerRecord{}
	for _, c := range rows {
		if keep(c) {
			out = append(out, NewCustomerRecord(c))
		}
	}
	return out, nil
}

// getCustomer reads a published customer.
func (s *CustomerSuggestionService) getCustomer(ctx context.Context, id string) (*CustomerRecord, error) {
	resp, err := s.customers.GetCustomer(ctx, id)
	if err != nil {
		return nil, err
	}
	if resp == nil || resp.Customer == nil || !isPublished(resp.Customer) {
		return nil, ierr.NewError("customer not found").Mark(ierr.ErrNotFound)
	}
	return NewCustomerRecord(resp.Customer), nil
}

// resolve keeps the names exactly one customer has once normalized. The lookup searches the name's longest word, so
// customers whose stored names differ only in punctuation ("Quill & Ink", "Quill Ink") are all counted; a full page
// may hide another, so it resolves nothing. Customer names lose a leading rail word as payer names do, so a customer
// named "Card Factory" still matches the payer "CARD FACTORY".
func (s *CustomerSuggestionService) resolve(ctx context.Context, names []string) (map[string]*CustomerRecord, error) {
	out := map[string]*CustomerRecord{}
	for _, name := range names {
		want := NormalizeName(name)
		if want == "" {
			continue
		}
		longest := lo.MaxBy(strings.Fields(want), func(a, b string) bool { return len(a) > len(b) })
		rows, err := s.listCustomers(ctx, "name", longest, resolveLimit)
		if err != nil {
			return nil, err
		}
		same := lo.Filter(rows, func(c *domainCustomer.Customer, _ int) bool {
			return AliasKey(c.Name, types.SuggestionSubjectBankPayment) == want
		})
		if len(rows) < resolveLimit && len(same) == 1 {
			out[name] = NewCustomerRecord(same[0])
		}
	}
	return out, nil
}

// listCustomers reads one page of the published customers whose field contains value.
func (s *CustomerSuggestionService) listCustomers(ctx context.Context, field, value string, limit int) ([]*domainCustomer.Customer, error) {
	q := types.NewDefaultQueryFilter()
	q.Limit = lo.ToPtr(limit)
	q.Status = lo.ToPtr(types.StatusPublished)
	resp, err := s.customers.GetCustomers(ctx, &types.CustomerFilter{
		QueryFilter: q,
		Filters: []*types.FilterCondition{{
			Field:    lo.ToPtr(field),
			Operator: lo.ToPtr(types.CONTAINS),
			DataType: lo.ToPtr(types.DataTypeString),
			Value:    &types.Value{String: lo.ToPtr(value)},
		}},
	})
	if err != nil {
		return nil, err
	}
	rows := make([]*domainCustomer.Customer, 0, len(resp.Items))
	for _, item := range resp.Items {
		if item != nil && item.Customer != nil && isPublished(item.Customer) {
			rows = append(rows, item.Customer)
		}
	}
	return rows, nil
}

func isPublished(c *domainCustomer.Customer) bool {
	return c.Status == "" || c.Status == types.StatusPublished
}
