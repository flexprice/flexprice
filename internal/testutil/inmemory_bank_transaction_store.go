package testutil

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/domain/banktransaction"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// InMemoryBankTransactionStore implements banktransaction.Repository, scoped by tenant and environment like the SQL.
// The grid's search reads customer names and invoice numbers from the given stores.
type InMemoryBankTransactionStore struct {
	mu   sync.Mutex
	rows map[string]*banktransaction.BankTransaction
}

func NewInMemoryBankTransactionStore() *InMemoryBankTransactionStore {
	return &InMemoryBankTransactionStore{rows: map[string]*banktransaction.BankTransaction{}}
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
		if ids[line.ID] || keys[line.IdempotencyKey] {
			return ierr.NewError("bank transaction already exists").WithHint("This statement line was imported before").Mark(ierr.ErrAlreadyExists)
		}
		ids[line.ID], keys[line.IdempotencyKey] = true, true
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

func (s *InMemoryBankTransactionStore) List(ctx context.Context, filter *types.BankTransactionFilter) ([]*banktransaction.BankTransaction, error) {
	if filter == nil {
		filter = types.NewNoLimitBankTransactionFilter()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var result []*banktransaction.BankTransaction
	for _, b := range s.rows {
		// A NULL column matches no equality or IN filter, as in SQL.
		switch {
		case !s.visible(ctx, b),
			len(filter.IDs) > 0 && !lo.Contains(filter.IDs, b.ID),
			len(filter.ReconciliationStatuses) > 0 && !lo.Contains(filter.ReconciliationStatuses, b.ReconciliationStatus),
			filter.FileSHA256 != nil && b.FileSHA256 != *filter.FileSHA256,
			len(filter.IdempotencyKeys) > 0 && !lo.Contains(filter.IdempotencyKeys, b.IdempotencyKey),
			filter.Currency != "" && !strings.EqualFold(filter.Currency, b.Currency),
			filter.Unclassified && b.ClassifiedAt != nil,
			filter.CustomerOrUnresolved != "" && b.CustomerID != nil && *b.CustomerID != filter.CustomerOrUnresolved:
			continue
		}
		result = append(result, copyOf(b))
	}
	sort.Slice(result, func(i, j int) bool {
		if !result[i].ValueDate.Equal(result[j].ValueDate) {
			return result[i].ValueDate.Before(result[j].ValueDate)
		}
		return result[i].ID < result[j].ID
	})
	if filter.QueryFilter != nil && !filter.IsUnlimited() {
		start := min(filter.GetOffset(), len(result))
		result = result[start:min(start+filter.GetLimit(), len(result))]
	}
	return result, nil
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
	b.Classification, b.ClassifiedAt = line.Classification, line.ClassifiedAt
	b.CustomerID, b.Split = line.CustomerID, line.Split
	b.ConfirmedBy, b.ConfirmedAt = line.ConfirmedBy, line.ConfirmedAt
	b.UpdatedAt, b.UpdatedBy = line.UpdatedAt, types.GetUserID(ctx)
	s.rows[b.ID] = copyOf(b)
	return nil
}

// gridRow is one line as the grid's SQL reads it.
type gridRow struct {
	id             string
	amount         decimal.Decimal
	unapplied      decimal.Decimal
	currency       string
	receivedAt     time.Time
	state          types.BankTransactionStatus
	classification types.MatchClassification
	classified     bool
	fileSHA256     string
	customerID     string
	invoiceIDs     []string
	text           []string
	views          map[types.PaymentView]bool
}

func (s *InMemoryBankTransactionStore) ListPage(ctx context.Context, filter *types.TransactionFilter) ([]*banktransaction.BankTransaction, int, error) {
	rows, err := s.gridRows(ctx, filter)
	if err != nil {
		return nil, 0, err
	}
	matching := lo.Filter(rows, func(r gridRow, _ int) bool {
		return filter.View == "" || filter.View == types.PaymentViewAll || r.views[filter.View]
	})
	// Like the SQL: amount sorts by amount, any other sort by received date, newest first unless asc.
	asc := filter.QueryFilter != nil && filter.GetOrder() == "asc"
	sort.SliceStable(matching, func(i, j int) bool {
		a, b := matching[i], matching[j]
		// Like the SQL: amount then id; the other sorts by received date then id.
		if filter.QueryFilter != nil && lo.FromPtr(filter.Sort) == "amount" {
			if !a.amount.Equal(b.amount) {
				return a.amount.LessThan(b.amount) == asc
			}
			return (a.id < b.id) == asc
		}
		if !a.receivedAt.Equal(b.receivedAt) {
			return a.receivedAt.Before(b.receivedAt) == asc
		}
		return (a.id < b.id) == asc
	})

	start, end := 0, len(matching)
	if filter.QueryFilter != nil && !filter.IsUnlimited() {
		start, end = filter.GetOffset(), filter.GetOffset()+filter.GetLimit()
	}
	var lines []*banktransaction.BankTransaction
	for i := start; i < end && i < len(matching); i++ {
		line, err := s.Get(ctx, matching[i].id)
		if err != nil {
			return nil, 0, err
		}
		lines = append(lines, line)
	}
	return lines, len(matching), nil
}

func (s *InMemoryBankTransactionStore) Summary(ctx context.Context, filter *types.TransactionFilter) (*banktransaction.Summary, error) {
	rows, err := s.gridRows(ctx, filter)
	if err != nil {
		return nil, err
	}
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
			summary.NeedsReviewAmount[r.currency] = summary.NeedsReviewAmount[r.currency].Add(r.amount)
		}
		if r.state == types.BankTransactionStatusPending {
			summary.UnmatchedCash[r.currency] = summary.UnmatchedCash[r.currency].Add(r.amount)
		}
		if r.views[types.PaymentViewMatched] {
			summary.MatchedInRange[r.currency] = summary.MatchedInRange[r.currency].Add(r.amount.Sub(r.unapplied))
		}
	}

	all, err := s.gridRows(ctx, filter.WithoutCurrency())
	if err != nil {
		return nil, err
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
	excluded := r.state == types.BankTransactionStatusIgnored
	if excluded || r.classification == types.MatchClassificationNotCustomerPayment {
		return
	}
	auto.CustomerPayments.Add(r.amount)
	switch {
	case r.state == types.BankTransactionStatusConfirmed:
		auto.Confirmed.Add(r.amount)
	case r.state == types.BankTransactionStatusPending:
		auto.Pending.Add(r.amount)
	}
}

// gridRows are the visible lines the filter keeps, each with the tabs it belongs to.
func (s *InMemoryBankTransactionStore) gridRows(ctx context.Context, filter *types.TransactionFilter) ([]gridRow, error) {
	lines, err := s.List(ctx, types.NewNoLimitBankTransactionFilter())
	if err != nil {
		return nil, err
	}
	var rows []gridRow
	for _, l := range lines {
		r := s.gridRow(l)
		if !gridMatches(r, filter) {
			continue
		}
		pending := r.state == types.BankTransactionStatusPending
		processing := pending && !r.classified && lo.Contains(filter.ProcessingFiles, r.fileSHA256)
		r.views = map[types.PaymentView]bool{
			types.PaymentViewNeedsReview: pending && !processing,
			types.PaymentViewMatched:     r.state == types.BankTransactionStatusConfirmed,
			types.PaymentViewExcluded:    r.state == types.BankTransactionStatusIgnored,
		}
		rows = append(rows, r)
	}
	return rows, nil
}

func (s *InMemoryBankTransactionStore) gridRow(l *banktransaction.BankTransaction) gridRow {
	text := []string{l.PayerName, l.Narration}
	var invoiceIDs []string
	unapplied := decimal.Zero
	if l.Split != nil {
		unapplied = l.Split.UnappliedAmount
		for _, line := range l.Split.Lines {
			invoiceIDs = append(invoiceIDs, line.InvoiceID)
		}
	}
	return gridRow{
		id: l.ID, amount: l.Amount, unapplied: unapplied, currency: strings.ToLower(l.Currency), receivedAt: l.ValueDate,
		state: l.ReconciliationStatus, classification: l.Classification, classified: l.ClassifiedAt != nil, fileSHA256: l.FileSHA256,
		customerID: lo.FromPtr(l.CustomerID), invoiceIDs: invoiceIDs, text: text,
	}
}

func gridMatches(r gridRow, filter *types.TransactionFilter) bool {
	switch {
	case filter.ReconciliationStatus != "" && r.state != filter.ReconciliationStatus,
		filter.CustomerID != "" && r.customerID != filter.CustomerID,
		filter.Currency != "" && r.currency != strings.ToLower(filter.Currency),
		len(filter.FileSHA256) > 0 && !lo.Contains(filter.FileSHA256, r.fileSHA256),
		len(filter.Classifications) > 0 && !lo.Contains(filter.Classifications, r.classification),
		filter.ReceivedFrom != nil && r.receivedAt.Before(*filter.ReceivedFrom),
		filter.ReceivedTo != nil && !r.receivedAt.Before(*filter.ReceivedTo):
		return false
	}
	q := strings.TrimSpace(filter.Q)
	if q == "" {
		return true
	}
	if r.id == q {
		return true
	}
	if (r.customerID != "" && lo.Contains(filter.SearchCustomerIDs, r.customerID)) || lo.Some(filter.SearchInvoiceIDs, r.invoiceIDs) {
		return true
	}
	if amount, ok := types.ParseSearchAmount(q); ok && amount.Matches(r.amount) {
		return true
	}
	lower := strings.ToLower(q)
	return lo.SomeBy(r.text, func(t string) bool { return t != "" && strings.Contains(strings.ToLower(t), lower) })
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
	for _, l := range lines {
		sha := l.FileSHA256
		file, ok := byFile[sha]
		if !ok {
			file = &banktransaction.StatementFile{ContentSHA256: sha, FileName: l.FileName, FirstImportedAt: l.CreatedAt}
			byFile[sha] = file
		}
		file.Lines++
		if l.IsPending() {
			file.Pending++
		}
		if l.CreatedAt.Before(file.FirstImportedAt) {
			file.FirstImportedAt, file.FileName = l.CreatedAt, l.FileName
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
	filter.FileSHA256 = &fileSHA256
	lines, err := s.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	progress := &banktransaction.ImportProgress{FileSHA256: fileSHA256, Classifications: map[types.MatchClassification]int{}}
	for _, l := range lines {
		progress.Total++
		if progress.CreatedAt.IsZero() || l.CreatedAt.Before(progress.CreatedAt) {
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
