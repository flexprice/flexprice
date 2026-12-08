package testutil

import (
	"context"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/flexprice/flexprice/internal/domain/paymentmatching"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// InMemoryCustomerAliasStore implements paymentmatching.CustomerAliasRepository.
type InMemoryCustomerAliasStore struct {
	mu   sync.Mutex
	rows []*paymentmatching.CustomerAlias
}

func NewInMemoryCustomerAliasStore() *InMemoryCustomerAliasStore {
	return &InMemoryCustomerAliasStore{}
}

func (s *InMemoryCustomerAliasStore) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows = nil
}

// active is a live alias of the tenant and environment in ctx, as every SQL query scopes it.
func (s *InMemoryCustomerAliasStore) active(ctx context.Context, row *paymentmatching.CustomerAlias) bool {
	return row.Status != types.StatusDeleted && row.TenantID == types.GetTenantID(ctx) && row.EnvironmentID == types.GetEnvironmentID(ctx)
}

func (s *InMemoryCustomerAliasStore) Create(ctx context.Context, a *paymentmatching.CustomerAlias) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range s.rows {
		if s.active(ctx, row) && row.Kind == a.Kind && row.ValueNormalized == a.ValueNormalized {
			if row.CustomerID == a.CustomerID {
				return nil
			}
			row.Status = types.StatusDeleted
		}
	}
	copied := *a
	copied.Status = types.StatusPublished
	s.rows = append(s.rows, &copied)
	return nil
}

func (s *InMemoryCustomerAliasStore) Get(ctx context.Context, id string) (*paymentmatching.CustomerAlias, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range s.rows {
		if row.ID == id && s.active(ctx, row) {
			copied := *row
			return &copied, nil
		}
	}
	return nil, ierr.NewError("not found").WithHint("Payer alias not found").Mark(ierr.ErrNotFound)
}

func (s *InMemoryCustomerAliasStore) List(ctx context.Context, customerID string, limit, offset int) ([]*paymentmatching.CustomerAlias, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var active []*paymentmatching.CustomerAlias
	for i := len(s.rows) - 1; i >= 0; i-- {
		row := s.rows[i]
		if s.active(ctx, row) && (customerID == "" || row.CustomerID == customerID) {
			copied := *row
			active = append(active, &copied)
		}
	}
	total := len(active)
	if offset >= total {
		return []*paymentmatching.CustomerAlias{}, total, nil
	}
	return active[offset:min(total, offset+limit)], total, nil
}

func (s *InMemoryCustomerAliasStore) Delete(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range s.rows {
		if row.ID == id && s.active(ctx, row) {
			row.Status = types.StatusDeleted
			return nil
		}
	}
	return ierr.NewError("not found").WithHint("Payer alias not found").Mark(ierr.ErrNotFound)
}

func (s *InMemoryCustomerAliasStore) DeactivateLearned(ctx context.Context, bankTransactionID, customerID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range s.rows {
		if s.active(ctx, row) && lo.FromPtr(row.SourceType) == types.CustomerAliasSourceBankTransaction && lo.FromPtr(row.SourceID) == bankTransactionID && row.CustomerID == customerID {
			row.Status = types.StatusDeleted
		}
	}
	return nil
}

func (s *InMemoryCustomerAliasStore) Find(ctx context.Context, kind types.CustomerAliasKind, values []string) (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := map[string]string{}
	for _, row := range s.rows {
		if s.active(ctx, row) && row.Kind == kind && lo.Contains(values, row.ValueNormalized) {
			result[row.ValueNormalized] = row.CustomerID
		}
	}
	return result, nil
}

// All returns every alias, for assertions.
func (s *InMemoryCustomerAliasStore) All() []*paymentmatching.CustomerAlias {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*paymentmatching.CustomerAlias(nil), s.rows...)
}

// InMemoryTransactionStore implements paymentmatching.TransactionRepository over the bank transaction, payment and
// invoice stores, with the same row set and view rules as the SQL.
type InMemoryTransactionStore struct {
	lines     *InMemoryBankTransactionStore
	payments  *InMemoryPaymentStore
	invoices  *InMemoryInvoiceStore
	customers *InMemoryCustomerStore
}

func NewInMemoryTransactionStore(lines *InMemoryBankTransactionStore, payments *InMemoryPaymentStore, invoices *InMemoryInvoiceStore, customers *InMemoryCustomerStore) *InMemoryTransactionStore {
	return &InMemoryTransactionStore{lines: lines, payments: payments, invoices: invoices, customers: customers}
}

// txRow is one row of the transactions surface, as the SQL's txRows reads it.
type txRow struct {
	kind           types.TransactionKind
	id             string
	amount         decimal.Decimal
	currency       string
	receivedAt     time.Time
	state          string
	classification types.MatchClassification
	fileSHA256     string
	customerID     string
	text           []string
	transactionKey string
	views          map[types.PaymentView]bool
	autoApplied    bool
}

func (s *InMemoryTransactionStore) List(ctx context.Context, filter *types.TransactionFilter) (*paymentmatching.TransactionPage, error) {
	rows, err := s.filtered(ctx, filter)
	if err != nil {
		return nil, err
	}
	matching := lo.Filter(rows, func(r txRow, _ int) bool {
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

	page := &paymentmatching.TransactionPage{Total: len(matching)}
	start, end := 0, len(matching)
	if filter.QueryFilter != nil && !filter.IsUnlimited() {
		start, end = filter.GetOffset(), filter.GetOffset()+filter.GetLimit()
	}
	for i := start; i < end && i < len(matching); i++ {
		page.Items = append(page.Items, paymentmatching.TransactionRef{Kind: matching[i].kind, ID: matching[i].id})
	}
	return page, nil
}

func (s *InMemoryTransactionStore) Summary(ctx context.Context, filter *types.TransactionFilter) (*paymentmatching.TransactionSummary, error) {
	rows, err := s.filtered(ctx, filter)
	if err != nil {
		return nil, err
	}
	summary := &paymentmatching.TransactionSummary{
		Counts:            map[types.PaymentView]int{},
		NeedsReviewAmount: map[string]decimal.Decimal{},
		UnmatchedCash:     map[string]decimal.Decimal{},
		MatchedInRange:    map[string]decimal.Decimal{},
		AutoMatch:         map[string]*paymentmatching.AutoMatch{},
	}
	for _, r := range rows {
		summary.Counts[types.PaymentViewAll]++
		s.tallyAutoMatch(summary, r)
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
		if r.kind == types.TransactionKindBankTransaction && r.state == string(types.BankTransactionStatusPending) {
			summary.UnmatchedCash[r.currency] = summary.UnmatchedCash[r.currency].Add(r.amount)
		}
		if r.views[types.PaymentViewMatched] {
			summary.MatchedInRange[r.currency] = summary.MatchedInRange[r.currency].Add(r.amount)
		}
	}

	all, err := s.filtered(ctx, filter.WithoutCurrency())
	if err != nil {
		return nil, err
	}
	summary.AvailableCurrencies = lo.Uniq(lo.Map(all, func(r txRow, _ int) string { return r.currency }))
	sort.Strings(summary.AvailableCurrencies)
	return summary, nil
}

// tallyAutoMatch counts a bank line in its currency's auto-match numbers, as the SQL's FILTER clauses do; every
// currency in the summary gets an entry.
func (s *InMemoryTransactionStore) tallyAutoMatch(summary *paymentmatching.TransactionSummary, r txRow) {
	auto, ok := summary.AutoMatch[r.currency]
	if !ok {
		auto = &paymentmatching.AutoMatch{}
		summary.AutoMatch[r.currency] = auto
	}
	if r.kind != types.TransactionKindBankTransaction {
		return
	}
	excluded := r.state == string(types.BankTransactionStatusIgnored) || r.state == string(types.BankTransactionStatusDuplicate)
	if excluded || r.classification == types.MatchClassificationNotCustomerPayment {
		return
	}
	auto.CustomerPayments.Add(r.amount)
	switch {
	case r.state == string(types.BankTransactionStatusConfirmed) && r.autoApplied:
		auto.AutoApplied.Add(r.amount)
	case r.state == string(types.BankTransactionStatusConfirmed):
		auto.ConfirmedByPerson.Add(r.amount)
	case r.state == string(types.BankTransactionStatusPending):
		auto.Pending.Add(r.amount)
	}
}

// rows is every bank line and every invoice payment no bank line wrote.
func (s *InMemoryTransactionStore) rows(ctx context.Context) ([]txRow, error) {
	lines, err := s.lines.List(ctx, types.NewNoLimitBankTransactionFilter())
	if err != nil {
		return nil, err
	}
	var rows []txRow
	for _, l := range lines {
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
		rows = append(rows, txRow{
			kind: types.TransactionKindBankTransaction, id: l.ID, amount: l.Amount, currency: strings.ToLower(l.Currency),
			receivedAt: l.ValueDate, state: string(l.ReconciliationStatus), classification: lo.FromPtr(l.Classification),
			fileSHA256: lo.FromPtr(l.FileSHA256), customerID: l.ChosenCustomerID(), text: text,
			transactionKey: lo.FromPtr(l.TransactionKey), autoApplied: l.Evidence().AutoApplied,
		})
	}
	payments, err := s.payments.List(ctx, types.NewNoLimitPaymentFilter())
	if err != nil {
		return nil, err
	}
	for _, p := range payments {
		if p.BankTransactionID != nil || p.DestinationType != types.PaymentDestinationTypeInvoice {
			continue
		}
		customerID := ""
		if inv, err := s.invoices.Get(ctx, p.DestinationID); err == nil {
			customerID = inv.CustomerID
		}
		rows = append(rows, txRow{
			kind: types.TransactionKindPayment, id: p.ID, amount: p.Amount, currency: strings.ToLower(p.Currency),
			receivedAt: lo.FromPtrOr(p.SucceededAt, p.CreatedAt), state: string(p.PaymentStatus), customerID: customerID,
			text: []string{s.customerName(ctx, customerID), s.invoiceNumber(ctx, p.DestinationID), lo.FromPtr(p.GatewayPaymentID), lo.FromPtr(p.GatewayTrackingID)},
		})
	}
	return rows, nil
}

func (s *InMemoryTransactionStore) filtered(ctx context.Context, filter *types.TransactionFilter) ([]txRow, error) {
	all, err := s.rows(ctx)
	if err != nil {
		return nil, err
	}
	var rows []txRow
	for _, r := range all {
		if !s.matches(r, filter) {
			continue
		}
		bank := r.kind == types.TransactionKindBankTransaction
		pending := bank && r.state == string(types.BankTransactionStatusPending)
		processing := pending && r.classification == "" && lo.Contains(filter.ProcessingFiles, r.fileSHA256)
		r.views = map[types.PaymentView]bool{
			types.PaymentViewNeedsReview: pending && !processing,
			types.PaymentViewMatched: (bank && r.state == string(types.BankTransactionStatusConfirmed)) ||
				(!bank && lo.Contains([]string{"SUCCEEDED", "OVERPAID", "PARTIALLY_REFUNDED"}, r.state)),
			types.PaymentViewExcluded: bank && (r.state == string(types.BankTransactionStatusIgnored) || r.state == string(types.BankTransactionStatusDuplicate)),
		}
		rows = append(rows, r)
	}
	return rows, nil
}

func (s *InMemoryTransactionStore) matches(r txRow, filter *types.TransactionFilter) bool {
	switch {
	case filter.Kind != "" && r.kind != filter.Kind,
		filter.ReconciliationStatus != "" && (r.kind != types.TransactionKindBankTransaction || r.state != string(filter.ReconciliationStatus)),
		filter.CustomerID != "" && r.customerID != filter.CustomerID,
		filter.Currency != "" && r.currency != strings.ToLower(filter.Currency),
		len(filter.FileSHA256) > 0 && (r.kind != types.TransactionKindBankTransaction || !lo.Contains(filter.FileSHA256, r.fileSHA256)),
		len(filter.Classifications) > 0 && !lo.Contains(filter.Classifications, r.classification),
		filter.ReceivedFrom != nil && r.receivedAt.Before(*filter.ReceivedFrom),
		filter.ReceivedTo != nil && !r.receivedAt.Before(*filter.ReceivedTo):
		return false
	}
	if q := strings.TrimSpace(filter.Q); q != "" {
		lower := strings.ToLower(q)
		if r.id == q || (r.transactionKey != "" && lo.Contains(filter.SearchTransactionKeys, r.transactionKey)) {
			return true
		}
		if amount, ok := searchAmount(q); ok && r.amount.Equal(amount) {
			return true
		}
		return lo.SomeBy(r.text, func(t string) bool { return t != "" && strings.Contains(strings.ToLower(t), lower) })
	}
	return true
}

// customerName is a readable customer's name, as the SQL's customer search reads it; empty otherwise.
func (s *InMemoryTransactionStore) customerName(ctx context.Context, id string) string {
	if id == "" {
		return ""
	}
	c, err := s.customers.Get(ctx, id)
	if err != nil {
		return ""
	}
	return c.Name
}

func (s *InMemoryTransactionStore) invoiceNumber(ctx context.Context, id string) string {
	inv, err := s.invoices.Get(ctx, id)
	if err != nil {
		return ""
	}
	return lo.FromPtr(inv.InvoiceNumber)
}

// searchAmount reads q as an amount with a currency symbol or code, spaces and grouping commas, as the SQL does.
func searchAmount(search string) (decimal.Decimal, bool) {
	cleaned := searchCurrencyCode.ReplaceAllString(strings.TrimSpace(search), "")
	cleaned = strings.Map(func(r rune) rune {
		if r == ',' || unicode.IsSpace(r) || unicode.Is(unicode.Sc, r) {
			return -1
		}
		return r
	}, cleaned)
	if cleaned == "" {
		return decimal.Zero, false
	}
	amount, err := decimal.NewFromString(cleaned)
	return amount, err == nil
}

var searchCurrencyCode = regexp.MustCompile(`(?i)^[a-z]{3}\s*|\s*[a-z]{3}$`)

// ListImports groups the visible bank lines by statement file, newest first import first, as the SQL does.
func (s *InMemoryTransactionStore) ListImports(ctx context.Context, filter *types.QueryFilter) ([]*paymentmatching.StatementFile, int, error) {
	lines, err := s.lines.List(ctx, types.NewNoLimitBankTransactionFilter())
	if err != nil {
		return nil, 0, err
	}
	byFile := map[string]*paymentmatching.StatementFile{}
	for _, l := range lines {
		sha := lo.FromPtr(l.FileSHA256)
		if sha == "" {
			continue
		}
		file, ok := byFile[sha]
		if !ok {
			file = &paymentmatching.StatementFile{ContentSHA256: sha, FileName: lo.FromPtr(l.FileName), FirstImportedAt: l.CreatedAt}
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
func (s *InMemoryTransactionStore) ImportProgress(ctx context.Context, fileSHA256 string) (*paymentmatching.ImportProgress, error) {
	filter := types.NewNoLimitBankTransactionFilter()
	filter.FileSHA256 = &fileSHA256
	lines, err := s.lines.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	progress := &paymentmatching.ImportProgress{FileSHA256: fileSHA256, Classifications: map[types.MatchClassification]int{}, AIStatuses: map[types.AIStatus]int{}}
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
