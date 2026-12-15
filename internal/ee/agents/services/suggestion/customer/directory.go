package customer

import (
	"context"
	"strings"
	"unicode"

	domainCustomer "github.com/flexprice/flexprice/internal/domain/customer"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

const (
	directoryPageSize = 50
	directoryMaxPages = 5
)

// directory gives the matching agent read-only access to the tenant's published customers.
// The customer service scopes every query to the tenant and environment in ctx.
type directory struct {
	customers interfaces.CustomerService
}

func (d *directory) searchByName(ctx context.Context, query string, limit int) ([]*CustomerRecord, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return []*CustomerRecord{}, nil
	}
	return d.scan(ctx, d.contains("name", query), limit, func(c *domainCustomer.Customer) bool {
		return strings.Contains(strings.ToLower(c.Name), strings.ToLower(query))
	})
}

func (d *directory) searchByEmail(ctx context.Context, emailOrDomain string, limit int) ([]*CustomerRecord, error) {
	value := strings.ToLower(strings.TrimSpace(emailOrDomain))
	if strings.Contains(value, "@") {
		return d.scan(ctx, d.contains("email", value), limit, func(c *domainCustomer.Customer) bool { return strings.EqualFold(c.Email, value) })
	}

	domain := strings.TrimPrefix(value, "@")
	if domain == "" || !strings.Contains(domain, ".") || isFreeMailDomain(domain) {
		return nil, ierr.NewError("unsupported email domain").
			WithHint("Search a company domain, not a free mail provider").
			Mark(ierr.ErrValidation)
	}
	return d.scan(ctx, d.contains("email", "@"+domain), limit, func(c *domainCustomer.Customer) bool { return CompanyDomain(c.Email) == domain })
}

func (d *directory) get(ctx context.Context, id string) (*CustomerRecord, error) {
	resp, err := d.customers.GetCustomer(ctx, id)
	if err != nil {
		return nil, err
	}
	c := resp.Customer
	if c == nil || !d.published(c) {
		return nil, ierr.NewError("customer not found").Mark(ierr.ErrNotFound)
	}
	return NewCustomerRecord(c), nil
}

// resolve keeps the names exactly one customer has once normalized. The lookup searches the name's longest word, so
// customers whose stored names differ only in punctuation ("Quill & Ink", "Quill Ink") are all counted; a scan cut
// short at its page limit resolves nothing.
func (d *directory) resolve(ctx context.Context, names []string) (map[string]*CustomerRecord, error) {
	out := map[string]*CustomerRecord{}
	for _, name := range names {
		want := NormalizeName(name)
		if want == "" {
			continue
		}
		longest := lo.MaxBy(strings.Fields(want), func(a, b string) bool { return len(a) > len(b) })
		records, complete, err := d.scanPages(ctx, d.contains("name", longest), 2, func(c *domainCustomer.Customer) bool { return NormalizeName(c.Name) == want })
		if err != nil {
			return nil, err
		}
		if complete && len(records) == 1 {
			out[name] = records[0]
		}
	}
	return out, nil
}

func (d *directory) list(ctx context.Context, filter *types.CustomerFilter) ([]*domainCustomer.Customer, error) {
	resp, err := d.customers.GetCustomers(ctx, filter)
	if err != nil {
		return nil, err
	}
	rows := make([]*domainCustomer.Customer, 0, len(resp.Items))
	for _, item := range resp.Items {
		if item != nil {
			rows = append(rows, item.Customer)
		}
	}
	return rows, nil
}

// scan pages through the substring matches and keeps those that pass the exact check, so rows
// that fail it cannot use up the limit. It reads at most directoryMaxPages pages.
func (d *directory) scan(ctx context.Context, cond *types.FilterCondition, limit int, keep func(*domainCustomer.Customer) bool) ([]*CustomerRecord, error) {
	out, _, err := d.scanPages(ctx, cond, limit, keep)
	return out, err
}

// scanPages is scan that also reports whether it saw every match: false when it stopped at directoryMaxPages with
// rows left to read.
func (d *directory) scanPages(ctx context.Context, cond *types.FilterCondition, limit int, keep func(*domainCustomer.Customer) bool) ([]*CustomerRecord, bool, error) {
	out := []*CustomerRecord{}
	for page := 0; page < directoryMaxPages; page++ {
		rows, err := d.list(ctx, &types.CustomerFilter{
			QueryFilter: d.pageQuery(page),
			Filters:     []*types.FilterCondition{cond},
		})
		if err != nil {
			return nil, false, err
		}
		for _, c := range rows {
			if c == nil || !d.published(c) || !keep(c) {
				continue
			}
			out = append(out, NewCustomerRecord(c))
			if len(out) == limit {
				return out, true, nil
			}
		}
		if len(rows) < directoryPageSize {
			return out, true, nil
		}
	}
	return out, false, nil
}

func (d *directory) published(c *domainCustomer.Customer) bool {
	return c.Status == "" || c.Status == types.StatusPublished
}

func (d *directory) pageQuery(page int) *types.QueryFilter {
	q := types.NewDefaultQueryFilter()
	q.Limit = lo.ToPtr(directoryPageSize)
	q.Offset = lo.ToPtr(page * directoryPageSize)
	q.Status = lo.ToPtr(types.StatusPublished)
	return q
}

func (d *directory) contains(field, value string) *types.FilterCondition {
	return &types.FilterCondition{
		Field:    lo.ToPtr(field),
		Operator: lo.ToPtr(types.CONTAINS),
		DataType: lo.ToPtr(types.DataTypeString),
		Value:    &types.Value{String: lo.ToPtr(value)},
	}
}

// NewCustomerRecord is the matching view of a customer.
func NewCustomerRecord(c *domainCustomer.Customer) *CustomerRecord {
	return &CustomerRecord{
		ID:         c.ID,
		Name:       c.Name,
		Email:      c.Email,
		ExternalID: c.ExternalID,
		Contact:    contactName(c),
		City:       c.AddressCity,
		Country:    c.AddressCountry,
		Currency:   lo.FromPtr(c.BillingCurrency),
		CreatedAt:  c.CreatedAt,
	}
}

func contactName(c *domainCustomer.Customer) string {
	for _, p := range c.ContactPersons {
		if p != nil && p.IsPrimary {
			return strings.TrimSpace(p.FirstName + " " + p.LastName)
		}
	}
	if len(c.ContactPersons) > 0 && c.ContactPersons[0] != nil {
		return strings.TrimSpace(c.ContactPersons[0].FirstName + " " + c.ContactPersons[0].LastName)
	}
	return ""
}

// NormalizeName lowercases a name, drops periods, turns other punctuation into spaces and strips
// trailing legal suffixes. Letters and digits of every script are kept.
func NormalizeName(name string) string {
	n := strings.Map(func(r rune) rune {
		switch {
		case r == '.':
			return -1
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			return r
		default:
			return ' '
		}
	}, strings.ToLower(name))
	words := strings.Fields(n)
	for len(words) > 1 && isLegalSuffix(words[len(words)-1]) {
		words = words[:len(words)-1]
	}
	return strings.Join(words, " ")
}

// AliasKey is the key a name is learned and looked up under as an alias: its normalized form, without leading
// payment-rail prefixes on a bank payment.
func AliasKey(name string, subject types.SuggestionSubject) string {
	words := strings.Fields(NormalizeName(name))
	for subject == types.SuggestionSubjectBankPayment && len(words) > 1 && lo.Contains(bankPrefixes, strings.ToUpper(words[0])) {
		words = words[1:]
	}
	return strings.Join(words, " ")
}

// CompanyDomain is an email's domain, or "" for a free mail provider.
func CompanyDomain(email string) string {
	_, domain, ok := strings.Cut(strings.ToLower(strings.TrimSpace(email)), "@")
	if !ok || domain == "" || isFreeMailDomain(domain) {
		return ""
	}
	return domain
}

func isFreeMailDomain(domain string) bool {
	switch domain {
	case "gmail.com", "googlemail.com", "outlook.com", "hotmail.com", "yahoo.com", "icloud.com",
		"proton.me", "protonmail.com", "aol.com":
		return true
	}
	return false
}

func isLegalSuffix(word string) bool {
	switch word {
	case "incorporated", "inc", "llc", "ltd", "limited", "corp", "corporation", "co", "company",
		"plc", "gmbh", "pvt", "private", "llp", "lp", "sa", "ag", "bv", "pty":
		return true
	}
	return false
}
