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
	mu        sync.Mutex
	rows      map[string]*banktransaction.BankTransaction
	invoices  *InMemoryInvoiceStore
	customers *InMemoryCustomerStore
}

func NewInMemoryBankTransactionStore(invoices *InMemoryInvoiceStore, customers *InMemoryCustomerStore) *InMemoryBankTransactionStore {
	return &InMemoryBankTransactionStore{rows: map[string]*banktransaction.BankTransaction{}, invoices: invoices, customers: customers}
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

// CreateBulk refuses the whole batch when a published line, stored or earlier in the batch, holds the same fingerprint
// or transaction key, as the unique indexes do.
func (s *InMemoryBankTransactionStore) CreateBulk(ctx context.Context, lines []*banktransaction.BankTransaction) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	fingerprints, keys := map[string]bool{}, map[string]bool{}
	for _, existing := range s.rows {
		if s.visible(ctx, existing) {
			fingerprints[existing.Fingerprint] = true
			keys[lo.FromPtr(existing.TransactionKey)] = existing.TransactionKey != nil
		}
	}
	for _, line := range lines {
		if fingerprints[line.Fingerprint] || line.TransactionKey != nil && keys[*line.TransactionKey] {
			return ierr.NewError("bank transaction already exists").WithHint("This statement line was imported before").Mark(ierr.ErrAlreadyExists)
		}
		fingerprints[line.Fingerprint] = true
		if line.TransactionKey != nil {
			keys[*line.TransactionKey] = true
		}
	}
	for _, line := range lines {
		s.rows[line.ID] = copyOf(line)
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
	s.mu.Lock()
	defer s.mu.Unlock()
	var result []*banktransaction.BankTransaction
	for _, b := range s.rows {
		switch {
		case !s.visible(ctx, b),
			len(filter.IDs) > 0 && !lo.Contains(filter.IDs, b.ID),
			len(filter.ReconciliationStatuses) > 0 && !lo.Contains(filter.ReconciliationStatuses, b.ReconciliationStatus),
			filter.FileSHA256 != nil && lo.FromPtr(b.FileSHA256) != *filter.FileSHA256,
			len(filter.Fingerprints) > 0 && !lo.Contains(filter.Fingerprints, b.Fingerprint),
			len(filter.TransactionKeys) > 0 && !lo.Contains(filter.TransactionKeys, lo.FromPtr(b.TransactionKey)),
			filter.Currency != "" && !strings.EqualFold(filter.Currency, b.Currency):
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
	b.IgnoreReason = line.IgnoreReason
	b.DuplicateOfID = line.DuplicateOfID
	b.CustomerID, b.Split = line.CustomerID, line.Split
	b.ConfirmedBy, b.ConfirmedAt = line.ConfirmedBy, line.ConfirmedAt
	b.UpdatedAt, b.UpdatedBy = line.UpdatedAt, types.GetUserID(ctx)
	s.rows[b.ID] = copyOf(b)
	return nil
}

func (s *InMemoryBankTransactionStore) SaveSuggestion(ctx context.Context, line *banktransaction.BankTransaction) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.rows[line.ID]
	if !ok || !s.visible(ctx, b) || !b.IsPending() {
		return nil
	}
	b.Classification, b.ClassificationVersion, b.ClassifiedAt = line.Classification, line.ClassificationVersion, line.ClassifiedAt
	b.SuggestedCustomerID, b.SuggestedSplit = line.SuggestedCustomerID, line.SuggestedSplit
	b.MatchEvidence = line.MatchEvidence
	b.UpdatedAt = line.UpdatedAt
	s.rows[b.ID] = copyOf(b)
	return nil
}

func (s *InMemoryBankTransactionStore) ResetSuggestion(ctx context.Context, line *banktransaction.BankTransaction, version string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.rows[line.ID]
	if !ok || !s.visible(ctx, b) || !b.IsPending() || lo.FromPtr(b.ClassificationVersion) != version || b.CustomerID != nil || b.Split != nil {
		return false, nil
	}
	b.Classification, b.ClassificationVersion, b.ClassifiedAt = nil, nil, nil
	b.SuggestedCustomerID, b.SuggestedSplit = nil, nil
	b.MatchEvidence = line.MatchEvidence
	b.UpdatedAt = line.UpdatedAt
	s.rows[b.ID] = copyOf(b)
	return true, nil
}

// gridRow is one line as the grid's SQL reads it.
type gridRow struct {
	id             string
	amount         decimal.Decimal
	currency       string
	receivedAt     time.Time
	state          types.BankTransactionStatus
	classification types.MatchClassification
	fileSHA256     string
	customerID     string
	text           []string
	transactionKey string
	views          map[types.PaymentView]bool
	autoApplied    bool
}

func (s *InMemoryBankTransactionStore) ListPage(ctx context.Context, filter *types.TransactionFilter) ([]*banktransaction.BankTransaction, int, error) {
	rows, err := s.gridRows(ctx, filter)
	if err != nil {
		return nil, 0, err
	}
	matching := lo.Filter(rows, func(r gridRow, _ int) bool {
		return filter.View == "" || filter.View == types.PaymentViewAll || r.views[filter.View]
	})
	asc := filter.QueryFilter != nil && strings.EqualFold(lo.FromPtr(filter.Order), "asc") && filter.Sort != nil
	sort.SliceStable(matching, func(i, j int) bool {
		a, b := matching[i], matching[j]
		if filter.QueryFilter != nil && lo.FromPtr(filter.Sort) == "amount" && !a.amount.Equal(b.amount) {
			return a.amount.LessThan(b.amount) == asc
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
			summary.MatchedInRange[r.currency] = summary.MatchedInRange[r.currency].Add(r.amount)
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
	excluded := r.state == types.BankTransactionStatusIgnored || r.state == types.BankTransactionStatusDuplicate
	if excluded || r.classification == types.MatchClassificationNotCustomerPayment {
		return
	}
	auto.CustomerPayments.Add(r.amount)
	switch {
	case r.state == types.BankTransactionStatusConfirmed && r.autoApplied:
		auto.AutoApplied.Add(r.amount)
	case r.state == types.BankTransactionStatusConfirmed:
		auto.ConfirmedByPerson.Add(r.amount)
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
		r := s.gridRow(ctx, l)
		if !gridMatches(r, filter) {
			continue
		}
		pending := r.state == types.BankTransactionStatusPending
		processing := pending && r.classification == "" && lo.Contains(filter.ProcessingFiles, r.fileSHA256)
		r.views = map[types.PaymentView]bool{
			types.PaymentViewNeedsReview: pending && !processing,
			types.PaymentViewMatched:     r.state == types.BankTransactionStatusConfirmed,
			types.PaymentViewExcluded:    r.state == types.BankTransactionStatusIgnored || r.state == types.BankTransactionStatusDuplicate,
		}
		rows = append(rows, r)
	}
	return rows, nil
}

func (s *InMemoryBankTransactionStore) gridRow(ctx context.Context, l *banktransaction.BankTransaction) gridRow {
	text := []string{lo.FromPtr(l.PayerName), lo.FromPtr(l.Narration), s.customerName(ctx, l.ChosenCustomerID())}
	for _, split := range []*types.BankTransactionSplit{l.Split, l.SuggestedSplit} {
		if split == nil {
			continue
		}
		for _, line := range split.Lines {
			text = append(text, s.invoiceNumber(ctx, line.InvoiceID))
		}
	}
	for _, c := range l.Evidence().Candidates {
		text = append(text, c.InvoiceNumber)
	}
	return gridRow{
		id: l.ID, amount: l.Amount, currency: strings.ToLower(l.Currency), receivedAt: l.ValueDate,
		state: l.ReconciliationStatus, classification: lo.FromPtr(l.Classification), fileSHA256: lo.FromPtr(l.FileSHA256),
		customerID: l.ChosenCustomerID(), text: text, transactionKey: lo.FromPtr(l.TransactionKey), autoApplied: l.Evidence().AutoApplied,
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
	if r.id == q || (r.transactionKey != "" && lo.Contains(filter.SearchTransactionKeys, r.transactionKey)) {
		return true
	}
	if amount, ok := types.ParseSearchAmount(q); ok && amount.Matches(r.amount) {
		return true
	}
	lower := strings.ToLower(q)
	return lo.SomeBy(r.text, func(t string) bool { return t != "" && strings.Contains(strings.ToLower(t), lower) })
}

// customerName is a readable customer's name, as the SQL's customer search reads it; empty otherwise.
func (s *InMemoryBankTransactionStore) customerName(ctx context.Context, id string) string {
	if id == "" {
		return ""
	}
	c, err := s.customers.Get(ctx, id)
	if err != nil {
		return ""
	}
	return c.Name
}

func (s *InMemoryBankTransactionStore) invoiceNumber(ctx context.Context, id string) string {
	inv, err := s.invoices.Get(ctx, id)
	if err != nil {
		return ""
	}
	return lo.FromPtr(inv.InvoiceNumber)
}

// UnclassifiedFiles lists the statement files with PENDING lines not classified yet.
func (s *InMemoryBankTransactionStore) UnclassifiedFiles(ctx context.Context) ([]string, error) {
	lines, err := s.List(ctx, types.NewNoLimitBankTransactionFilter())
	if err != nil {
		return nil, err
	}
	var files []string
	for _, l := range lines {
		if l.IsPending() && l.Classification == nil && lo.FromPtr(l.FileSHA256) != "" {
			files = append(files, lo.FromPtr(l.FileSHA256))
		}
	}
	return lo.Uniq(files), nil
}

// ListImports groups the visible lines by statement file, newest first import first, as the SQL does.
func (s *InMemoryBankTransactionStore) ListImports(ctx context.Context, filter *types.QueryFilter) ([]*banktransaction.StatementFile, int, error) {
	lines, err := s.List(ctx, types.NewNoLimitBankTransactionFilter())
	if err != nil {
		return nil, 0, err
	}
	byFile := map[string]*banktransaction.StatementFile{}
	for _, l := range lines {
		sha := lo.FromPtr(l.FileSHA256)
		if sha == "" {
			continue
		}
		file, ok := byFile[sha]
		if !ok {
			file = &banktransaction.StatementFile{ContentSHA256: sha, FileName: lo.FromPtr(l.FileName), FirstImportedAt: l.CreatedAt}
			byFile[sha] = file
		}
		file.Lines++
		if l.IsPending() {
			file.Pending++
		}
		if l.CreatedAt.Before(file.FirstImportedAt) {
			file.FirstImportedAt, file.FileName = l.CreatedAt, lo.FromPtr(l.FileName)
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
	progress := &banktransaction.ImportProgress{FileSHA256: fileSHA256, Classifications: map[types.MatchClassification]int{}, AIStatuses: map[types.AIStatus]int{}}
	for _, l := range lines {
		progress.Total++
		if progress.CreatedAt.IsZero() || l.CreatedAt.Before(progress.CreatedAt) {
			progress.CreatedAt, progress.FileName = l.CreatedAt, lo.FromPtr(l.FileName)
		}
		if !l.IsPending() {
			progress.Decided++
			progress.Identified++
			progress.Matched++
			continue
		}
		if l.MatchEvidence != nil && l.MatchEvidence.CustomerSignals != nil {
			progress.Identified++
		}
		if l.ClassifiedAt != nil {
			progress.Matched++
		}
		if l.ClassifiedAt != nil && !l.HasPersonChoice() && l.Evidence().AIStatus.Retryable() {
			progress.AIRetryable++
		}
		if l.Classification != nil {
			progress.Classifications[*l.Classification]++
		}
		if l.MatchEvidence != nil && l.MatchEvidence.AIStatus != "" {
			progress.AIStatuses[l.MatchEvidence.AIStatus]++
		}
	}
	return progress, nil
}
