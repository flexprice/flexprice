package testutil

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"sync"

	"github.com/flexprice/flexprice/internal/domain/banktransaction"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// InMemoryBankTransactionStore implements banktransaction.Repository, scoped by tenant and environment like the SQL.
// The grid's search reads customer names and invoice numbers from the given stores.
type InMemoryBankTransactionStore struct {
	mu        sync.Mutex
	rows      map[string]*banktransaction.BankTransaction
	customers *InMemoryCustomerStore
	invoices  *InMemoryInvoiceStore
}

func NewInMemoryBankTransactionStore(customers *InMemoryCustomerStore, invoices *InMemoryInvoiceStore) *InMemoryBankTransactionStore {
	return &InMemoryBankTransactionStore{rows: map[string]*banktransaction.BankTransaction{}, customers: customers, invoices: invoices}
}

func (s *InMemoryBankTransactionStore) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows = map[string]*banktransaction.BankTransaction{}
}

func (s *InMemoryBankTransactionStore) visible(ctx context.Context, b *banktransaction.BankTransaction) bool {
	return b.TenantID == types.GetTenantID(ctx) && b.EnvironmentID == types.GetEnvironmentID(ctx) && b.Status == types.StatusPublished
}

// copyOf returns a deep copy, pointers and JSON fields included, as reading or writing a database row would.
func copyOf(b *banktransaction.BankTransaction) *banktransaction.BankTransaction {
	raw, err := json.Marshal(b)
	if err != nil {
		panic(err)
	}
	var c banktransaction.BankTransaction
	if err := json.Unmarshal(raw, &c); err != nil {
		panic(err)
	}
	return &c
}

// CreateBulk refuses the whole batch when a published line, stored or earlier in the batch, holds the same idempotency key,
// as the unique index does.
func (s *InMemoryBankTransactionStore) CreateBulk(ctx context.Context, lines []*banktransaction.BankTransaction) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Like the SQL: the id is unique across every row, the idempotency key within the scope. Nothing is written unless the
	// whole batch passes.
	ids, keys := map[string]bool{}, map[string]bool{}
	for id, existing := range s.rows {
		ids[id] = true
		if s.visible(ctx, existing) {
			keys[existing.IdempotencyKey] = true
		}
	}
	for _, line := range lines {
		// The unique index on the idempotency key covers published rows only.
		published := line.Status == types.StatusPublished
		if ids[line.ID] || (published && keys[line.IdempotencyKey]) {
			return ierr.NewError("bank transaction already exists").WithHint("This statement line was imported before").Mark(ierr.ErrAlreadyExists)
		}
		ids[line.ID] = true
		if published {
			keys[line.IdempotencyKey] = true
		}
	}
	for _, line := range lines {
		row := copyOf(line)
		row.TenantID, row.EnvironmentID = types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
		// Like the column's default.
		row.Source = lo.CoalesceOrEmpty(row.Source, types.BankTransactionSourceStatementUpload)
		s.rows[line.ID] = row
	}
	return nil
}

func (s *InMemoryBankTransactionStore) Get(ctx context.Context, id string) (*banktransaction.BankTransaction, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.rows[id]
	if !ok || !s.visible(ctx, b) {
		return nil, ierr.NewError("bank transaction not found").WithHint("Bank transaction not found").Mark(ierr.ErrNotFound)
	}
	return copyOf(b), nil
}

func (s *InMemoryBankTransactionStore) GetForUpdate(ctx context.Context, id string) (*banktransaction.BankTransaction, error) {
	return s.Get(ctx, id)
}

// List pages the lines Count counts, sorted like the SQL: amount by amount, any other sort by value date, the id
// breaking ties, newest first unless asc.
func (s *InMemoryBankTransactionStore) List(ctx context.Context, filter *types.BankTransactionFilter) ([]*banktransaction.BankTransaction, error) {
	filter = withNoLimit(filter)
	rows := lo.Filter(s.filtered(ctx, filter), func(r gridRow, _ int) bool { return inView(r, filter.View) })
	asc := filter.GetOrder() == "asc"
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if filter.GetSort() == "amount" && !a.line.Amount.Equal(b.line.Amount) {
			return a.line.Amount.LessThan(b.line.Amount) == asc
		}
		if filter.GetSort() != "amount" && !a.line.ValueDate.Equal(b.line.ValueDate) {
			return a.line.ValueDate.Before(b.line.ValueDate) == asc
		}
		return (a.line.ID < b.line.ID) == asc
	})
	if !filter.IsUnlimited() {
		rows = lo.Subset(rows, filter.GetOffset(), uint(filter.GetLimit()))
	}
	return lo.Map(rows, func(r gridRow, _ int) *banktransaction.BankTransaction { return r.line }), nil
}

func (s *InMemoryBankTransactionStore) Count(ctx context.Context, filter *types.BankTransactionFilter) (int, error) {
	filter = withNoLimit(filter)
	return lo.CountBy(s.filtered(ctx, filter), func(r gridRow) bool { return inView(r, filter.View) }), nil
}

func withNoLimit(filter *types.BankTransactionFilter) *types.BankTransactionFilter {
	if filter == nil {
		return types.NewNoLimitBankTransactionFilter()
	}
	if filter.QueryFilter == nil {
		copied := *filter
		copied.QueryFilter = types.NewNoLimitQueryFilter()
		return &copied
	}
	return filter
}

func (s *InMemoryBankTransactionStore) Update(ctx context.Context, line *banktransaction.BankTransaction) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.rows[line.ID]
	if !ok || !s.visible(ctx, b) {
		return ierr.NewError("bank transaction not found").WithHint("Bank transaction not found").Mark(ierr.ErrNotFound)
	}
	b.ReconciliationStatus = line.ReconciliationStatus
	b.ReconciliationReason = line.ReconciliationReason
	b.Classification, b.ClassifiedAt, b.Suggestions = line.Classification, line.ClassifiedAt, line.Suggestions
	b.CustomerID, b.Split = line.CustomerID, line.Split
	b.ConfirmedBy, b.ConfirmedAt = line.ConfirmedBy, line.ConfirmedAt
	b.UpdatedAt, b.UpdatedBy = line.UpdatedAt, types.GetUserID(ctx)
	s.rows[b.ID] = copyOf(b)
	return nil
}

// gridRow is a copy of one line the filter keeps, with what the SQL reads from it and the tabs it belongs to.
type gridRow struct {
	line       *banktransaction.BankTransaction
	unapplied  decimal.Decimal
	currency   string
	invoiceIDs []string
	views      map[types.PaymentView]bool
}

func inView(r gridRow, view types.PaymentView) bool {
	return view == "" || view == types.PaymentViewAll || r.views[view]
}

func (s *InMemoryBankTransactionStore) Summary(ctx context.Context, filter *types.BankTransactionFilter) (*banktransaction.Summary, error) {
	filter = withNoLimit(filter)
	rows := s.filtered(ctx, filter)
	summary := &banktransaction.Summary{
		Counts:            map[types.PaymentView]int{},
		NeedsReviewAmount: map[string]decimal.Decimal{},
		UnmatchedCash:     map[string]decimal.Decimal{},
		MatchedInRange:    map[string]decimal.Decimal{},
		AutoMatch:         map[string]*banktransaction.AutoMatch{},
	}
	for _, r := range rows {
		summary.Counts[types.PaymentViewAll]++
		tallyAutoMatch(summary, r)
		for _, view := range []types.PaymentView{types.PaymentViewNeedsReview, types.PaymentViewMatched, types.PaymentViewExcluded} {
			if r.views[view] {
				summary.Counts[view]++
			}
		}
		for _, m := range []map[string]decimal.Decimal{summary.NeedsReviewAmount, summary.UnmatchedCash, summary.MatchedInRange} {
			if _, ok := m[r.currency]; !ok {
				m[r.currency] = decimal.Zero
			}
		}
		if r.views[types.PaymentViewNeedsReview] {
			summary.NeedsReviewAmount[r.currency] = summary.NeedsReviewAmount[r.currency].Add(r.line.Amount)
		}
		if r.line.ReconciliationStatus == types.BankTransactionStatusPending {
			summary.UnmatchedCash[r.currency] = summary.UnmatchedCash[r.currency].Add(r.line.Amount)
		}
		if r.views[types.PaymentViewMatched] {
			summary.MatchedInRange[r.currency] = summary.MatchedInRange[r.currency].Add(r.line.Amount.Sub(r.unapplied))
		}
	}

	// Without a currency filter the tallied rows already hold every currency.
	all := rows
	if filter.Currency != "" {
		all = s.filtered(ctx, filter.WithoutCurrency())
	}
	summary.AvailableCurrencies = lo.Uniq(lo.Map(all, func(r gridRow, _ int) string { return r.currency }))
	sort.Strings(summary.AvailableCurrencies)
	return summary, nil
}

// tallyAutoMatch counts a line in its currency's auto-match numbers, as the SQL's FILTER clauses do; every currency in
// the summary gets an entry.
func tallyAutoMatch(summary *banktransaction.Summary, r gridRow) {
	auto, ok := summary.AutoMatch[r.currency]
	if !ok {
		auto = &banktransaction.AutoMatch{}
		summary.AutoMatch[r.currency] = auto
	}
	excluded := r.line.ReconciliationStatus == types.BankTransactionStatusIgnored
	if excluded || r.line.Classification == types.MatchClassificationNotCustomerPayment {
		return
	}
	auto.CustomerPayments.Add(r.line.Amount)
	switch {
	case r.line.ReconciliationStatus == types.BankTransactionStatusConfirmed:
		auto.Confirmed.Add(r.line.Amount)
	case r.line.ReconciliationStatus == types.BankTransactionStatusPending:
		auto.Pending.Add(r.line.Amount)
	}
}

// filtered copies the lines of the scope and status the filter keeps, each with the tabs it belongs to; the view is left
// to the caller.
func (s *InMemoryBankTransactionStore) filtered(ctx context.Context, filter *types.BankTransactionFilter) []gridRow {
	searched := s.searched(ctx, filter)
	s.mu.Lock()
	defer s.mu.Unlock()
	status := lo.CoalesceOrEmpty(types.Status(filter.GetStatus()), types.StatusPublished)
	var rows []gridRow
	for _, b := range s.rows {
		if b.TenantID != types.GetTenantID(ctx) || b.EnvironmentID != types.GetEnvironmentID(ctx) || b.Status != status {
			continue
		}
		r := newGridRow(copyOf(b))
		if !matches(r, filter, searched) {
			continue
		}
		r.views = map[types.PaymentView]bool{
			types.PaymentViewNeedsReview: r.line.IsPending(),
			types.PaymentViewMatched:     r.line.ReconciliationStatus == types.BankTransactionStatusConfirmed,
			types.PaymentViewExcluded:    r.line.ReconciliationStatus == types.BankTransactionStatusIgnored,
		}
		rows = append(rows, r)
	}
	return rows
}

// searchedIDs are the customers whose name or external id, and the invoices whose number, contain the search, as the
// SQL subselects find them.
type searchedIDs struct {
	customerIDs []string
	invoiceIDs  []string
}

func (s *InMemoryBankTransactionStore) searched(ctx context.Context, filter *types.BankTransactionFilter) searchedIDs {
	q := strings.TrimSpace(filter.Q)
	if q == "" {
		return searchedIDs{}
	}
	contains := func(field string) []*types.FilterCondition {
		return []*types.FilterCondition{{Field: lo.ToPtr(field), Operator: lo.ToPtr(types.CONTAINS),
			DataType: lo.ToPtr(types.DataTypeString), Value: &types.Value{String: lo.ToPtr(q)}}}
	}
	var found searchedIDs
	for _, field := range []string{"name", "external_id"} {
		customers, _ := s.customers.List(ctx, &types.CustomerFilter{QueryFilter: types.NewNoLimitQueryFilter(), Filters: contains(field)})
		for _, c := range customers {
			if status := types.CustomerStatusOrDefault(c.Status); status == string(types.StatusPublished) || status == string(types.StatusArchived) {
				found.customerIDs = append(found.customerIDs, c.ID)
			}
		}
	}
	invoices, _ := s.invoices.List(ctx, &types.InvoiceFilter{QueryFilter: types.NewNoLimitQueryFilter(), Filters: contains("invoice_number"), SkipLineItems: true})
	for _, inv := range invoices {
		if inv.Status == types.StatusPublished {
			found.invoiceIDs = append(found.invoiceIDs, inv.ID)
		}
	}
	return found
}

func newGridRow(l *banktransaction.BankTransaction) gridRow {
	var invoiceIDs []string
	unapplied := decimal.Zero
	if l.Split != nil {
		unapplied = l.Split.UnappliedAmount
		for _, line := range l.Split.Lines {
			invoiceIDs = append(invoiceIDs, line.InvoiceID)
		}
	}
	return gridRow{line: l, unapplied: unapplied, currency: strings.ToLower(l.Currency), invoiceIDs: invoiceIDs}
}

// matches applies the filter's conditions as the SQL does; a NULL column matches no equality or IN filter.
func matches(r gridRow, filter *types.BankTransactionFilter, searched searchedIDs) bool {
	l := r.line
	customerID := lo.FromPtr(l.CustomerID)
	switch {
	case len(filter.IDs) > 0 && !lo.Contains(filter.IDs, l.ID),
		len(filter.ReconciliationStatuses) > 0 && !lo.Contains(filter.ReconciliationStatuses, l.ReconciliationStatus),
		len(filter.IdempotencyKeys) > 0 && !lo.Contains(filter.IdempotencyKeys, l.IdempotencyKey),
		filter.Unclassified && l.ClassifiedAt != nil,
		filter.CustomerOrUnresolved != "" && l.CustomerID != nil && *l.CustomerID != filter.CustomerOrUnresolved,
		filter.ReconciliationStatus != "" && l.ReconciliationStatus != filter.ReconciliationStatus,
		filter.CustomerID != "" && customerID != filter.CustomerID,
		filter.Currency != "" && r.currency != strings.ToLower(filter.Currency),
		len(filter.FileSHA256) > 0 && !lo.Contains(filter.FileSHA256, l.FileSHA256),
		len(filter.Classifications) > 0 && !lo.Contains(filter.Classifications, l.Classification),
		filter.ReceivedFrom != nil && l.ValueDate.Before(*filter.ReceivedFrom),
		filter.ReceivedTo != nil && !l.ValueDate.Before(*filter.ReceivedTo):
		return false
	}
	q := strings.TrimSpace(filter.Q)
	if q == "" || l.ID == q {
		return true
	}
	if (customerID != "" && lo.Contains(searched.customerIDs, customerID)) || lo.Some(searched.invoiceIDs, r.invoiceIDs) {
		return true
	}
	if amount, ok := banktransaction.ParseSearchAmount(q); ok && amount.Matches(l.Amount) {
		return true
	}
	lower := strings.ToLower(q)
	return lo.SomeBy([]string{l.PayerName, l.Narration}, func(t string) bool { return t != "" && strings.Contains(strings.ToLower(t), lower) })
}

// firstImport reports whether l was imported before the line first, as the SQL orders: created_at, then id.
func firstImport(l, first *banktransaction.BankTransaction) bool {
	if !l.CreatedAt.Equal(first.CreatedAt) {
		return l.CreatedAt.Before(first.CreatedAt)
	}
	return l.ID < first.ID
}

// ListImports groups the visible lines by statement file, newest first import first, as the SQL does.
func (s *InMemoryBankTransactionStore) ListImports(ctx context.Context, filter *types.QueryFilter) ([]*banktransaction.StatementFile, int, error) {
	if filter == nil {
		filter = types.NewDefaultQueryFilter()
	}
	lines, err := s.List(ctx, types.NewNoLimitBankTransactionFilter())
	if err != nil {
		return nil, 0, err
	}
	byFile := map[string]*banktransaction.StatementFile{}
	firsts := map[string]*banktransaction.BankTransaction{}
	for _, l := range lines {
		sha := l.FileSHA256
		file, ok := byFile[sha]
		if !ok {
			file = &banktransaction.StatementFile{ContentSHA256: sha}
			byFile[sha] = file
		}
		if first, ok := firsts[sha]; !ok || firstImport(l, first) {
			firsts[sha] = l
			file.FirstImportedAt, file.FileName = l.CreatedAt, l.FileName
		}
		file.Lines++
		if l.IsPending() {
			file.Pending++
		}
		if currency := strings.ToLower(l.Currency); !lo.Contains(file.Currencies, currency) {
			file.Currencies = append(file.Currencies, currency)
		}
	}

	files := lo.Values(byFile)
	sort.Slice(files, func(i, j int) bool {
		if !files[i].FirstImportedAt.Equal(files[j].FirstImportedAt) {
			return files[i].FirstImportedAt.After(files[j].FirstImportedAt)
		}
		return files[i].ContentSHA256 < files[j].ContentSHA256
	})
	for _, file := range files {
		sort.Strings(file.Currencies)
	}
	total := len(files)
	if !filter.IsUnlimited() {
		files = lo.Subset(files, filter.GetOffset(), uint(filter.GetLimit()))
	}
	return files, total, nil
}

// ImportProgress counts how far one statement file's lines got, as the SQL does.
func (s *InMemoryBankTransactionStore) ImportProgress(ctx context.Context, fileSHA256 string) (*banktransaction.ImportProgress, error) {
	filter := types.NewNoLimitBankTransactionFilter()
	filter.FileSHA256 = []string{fileSHA256}
	lines, err := s.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	progress := &banktransaction.ImportProgress{FileSHA256: fileSHA256, Classifications: map[types.MatchClassification]int{}}
	var first *banktransaction.BankTransaction
	for _, l := range lines {
		progress.Total++
		if first == nil || firstImport(l, first) {
			first = l
			progress.CreatedAt, progress.FileName = l.CreatedAt, l.FileName
		}
		if !l.IsPending() {
			progress.Classified++
			continue
		}
		if l.ClassifiedAt != nil {
			progress.Classified++
			progress.Classifications[l.Classification]++
		}
	}
	return progress, nil
}
