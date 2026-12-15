package ent

import (
	"context"
	"sort"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/banktransaction"
	"github.com/flexprice/flexprice/ent/customer"
	"github.com/flexprice/flexprice/ent/invoice"
	"github.com/flexprice/flexprice/ent/predicate"
	domainBankTransaction "github.com/flexprice/flexprice/internal/domain/banktransaction"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/lib/pq"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

func setOrClear[T any](value *T, set func(T), clear func()) {
	if value == nil {
		clear()
		return
	}
	set(*value)
}

type bankTransactionRepository struct {
	client    postgres.IClient
	log       *logger.Logger
	queryOpts BankTransactionQueryOptions
}

func NewBankTransactionRepository(client postgres.IClient, log *logger.Logger) domainBankTransaction.Repository {
	return &bankTransactionRepository{client: client, log: log, queryOpts: BankTransactionQueryOptions{}}
}

// bankTransactionBatchSize keeps each insert under PostgreSQL's 65,535 bind parameters.
const bankTransactionBatchSize = 1000

// CreateBulk inserts the lines in batches inside one transaction, so a duplicate in any batch saves none. Every column
// of the line is written; an unset source keeps the column's default, statement_upload, and an unset split or empty
// suggestions stay SQL NULL.
func (r *bankTransactionRepository) CreateBulk(ctx context.Context, lines []*domainBankTransaction.BankTransaction) (err error) {
	if len(lines) == 0 {
		return nil
	}
	span := StartRepositorySpan(ctx, "bank_transaction", "create_bank_transactions", map[string]interface{}{"count": len(lines)})
	defer FinishSpan(span)
	defer func() {
		if err != nil {
			SetSpanError(span, err)
			return
		}
		SetSpanSuccess(span)
	}()
	err = r.client.WithTx(ctx, func(ctx context.Context) error {
		client := r.client.Writer(ctx)
		builders := make([]*ent.BankTransactionCreate, 0, len(lines))
		for _, b := range lines {
			create := client.BankTransaction.Create().
				SetID(b.ID).
				SetTenantID(types.GetTenantID(ctx)).
				SetEnvironmentID(types.GetEnvironmentID(ctx)).
				SetStatus(string(b.Status)).
				SetCreatedAt(b.CreatedAt).
				SetUpdatedAt(b.UpdatedAt).
				SetCreatedBy(b.CreatedBy).
				SetUpdatedBy(b.UpdatedBy).
				SetIdempotencyKey(b.IdempotencyKey).
				SetFileSha256(b.FileSHA256).
				SetFileName(b.FileName).
				SetAmount(b.Amount).
				SetCurrency(b.Currency).
				SetValueDate(b.ValueDate).
				SetNarration(b.Narration).
				SetPayerName(b.PayerName).
				SetNillableSource(lo.EmptyableToPtr(b.Source)).
				SetReconciliationStatus(b.ReconciliationStatus).
				SetReconciliationReason(b.ReconciliationReason).
				SetClassification(b.Classification).
				SetNillableClassifiedAt(b.ClassifiedAt).
				SetNillableCustomerID(b.CustomerID).
				SetConfirmedBy(b.ConfirmedBy).
				SetNillableConfirmedAt(b.ConfirmedAt)
			// Setting a nil split or suggestions would store JSON null, not SQL NULL.
			if b.Split != nil {
				create.SetSplit(b.Split.ToEnt())
			}
			if len(b.Suggestions) > 0 {
				create.SetSuggestions(b.Suggestions)
			}
			builders = append(builders, create)
		}
		for start := 0; start < len(builders); start += bankTransactionBatchSize {
			end := min(start+bankTransactionBatchSize, len(builders))
			if _, err := client.BankTransaction.CreateBulk(builders[start:end]...).Save(ctx); err != nil {
				if ent.IsConstraintError(err) {
					return ierr.WithError(err).WithHint("A line of this statement is already imported").Mark(ierr.ErrAlreadyExists)
				}
				return ierr.WithError(err).WithHint("Failed to save the bank transactions").Mark(ierr.ErrDatabase)
			}
		}
		return nil
	})
	// Starting or committing the transaction fails without a sentinel.
	if err != nil && !ierr.IsAlreadyExists(err) && !ierr.IsDatabase(err) {
		err = ierr.WithError(err).WithHint("Failed to save the bank transactions").Mark(ierr.ErrDatabase)
	}
	return err
}

func (r *bankTransactionRepository) Get(ctx context.Context, id string) (_ *domainBankTransaction.BankTransaction, err error) {
	span := StartRepositorySpan(ctx, "bank_transaction", "get_bank_transaction", map[string]interface{}{"bank_transaction_id": id})
	defer FinishSpan(span)
	defer func() {
		if err != nil {
			SetSpanError(span, err)
			return
		}
		SetSpanSuccess(span)
	}()
	row, err := r.client.Reader(ctx).BankTransaction.Query().
		Where(
			banktransaction.ID(id),
			banktransaction.TenantID(types.GetTenantID(ctx)),
			banktransaction.EnvironmentID(types.GetEnvironmentID(ctx)),
			banktransaction.Status(string(types.StatusPublished)),
		).
		Only(ctx)
	if err != nil {
		return nil, r.notFoundOr(err, id)
	}
	return domainBankTransaction.FromEnt(row), nil
}

func (r *bankTransactionRepository) GetForUpdate(ctx context.Context, id string) (_ *domainBankTransaction.BankTransaction, err error) {
	span := StartRepositorySpan(ctx, "bank_transaction", "get_bank_transaction_for_update", map[string]interface{}{"bank_transaction_id": id})
	defer FinishSpan(span)
	defer func() {
		if err != nil {
			SetSpanError(span, err)
			return
		}
		SetSpanSuccess(span)
	}()
	client := r.client.Writer(ctx)
	rows, err := client.QueryContext(ctx, `SELECT id FROM bank_transactions WHERE id = $1 AND tenant_id = $2 AND environment_id = $3 AND status = 'published' FOR UPDATE`,
		id, types.GetTenantID(ctx), types.GetEnvironmentID(ctx))
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to lock the bank transaction").Mark(ierr.ErrDatabase)
	}
	// Close the rows before the next query on the same connection.
	found := rows.Next()
	rowErr := rows.Err()
	rows.Close() // #nosec G104 -- best-effort close, error non-fatal
	if rowErr != nil {
		return nil, ierr.WithError(rowErr).WithHint("Failed to lock the bank transaction").Mark(ierr.ErrDatabase)
	}
	if !found {
		return nil, r.notFoundOr(&ent.NotFoundError{}, id)
	}
	row, err := client.BankTransaction.Query().
		Where(
			banktransaction.ID(id),
			banktransaction.TenantID(types.GetTenantID(ctx)),
			banktransaction.EnvironmentID(types.GetEnvironmentID(ctx)),
			banktransaction.Status(string(types.StatusPublished)),
		).
		Only(ctx)
	if err != nil {
		return nil, r.notFoundOr(err, id)
	}
	return domainBankTransaction.FromEnt(row), nil
}

// List reads the lines under the filter and view, sorted and paged by its query filter.
func (r *bankTransactionRepository) List(ctx context.Context, filter *types.BankTransactionFilter) (_ []*domainBankTransaction.BankTransaction, err error) {
	span := StartRepositorySpan(ctx, "bank_transaction", "list_bank_transactions", map[string]interface{}{})
	defer FinishSpan(span)
	defer func() {
		if err != nil {
			SetSpanError(span, err)
			return
		}
		SetSpanSuccess(span)
	}()
	filter = withDefaults(filter)
	query := ApplySorting(r.filtered(ctx, filter), filter, r.queryOpts)
	rows, err := ApplyPagination(query, filter, r.queryOpts).All(ctx)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to list bank transactions").Mark(ierr.ErrDatabase)
	}
	return lo.Map(rows, func(row *ent.BankTransaction, _ int) *domainBankTransaction.BankTransaction {
		return domainBankTransaction.FromEnt(row)
	}), nil
}

// Count counts the lines List returns, ignoring the page.
func (r *bankTransactionRepository) Count(ctx context.Context, filter *types.BankTransactionFilter) (_ int, err error) {
	span := StartRepositorySpan(ctx, "bank_transaction", "count_bank_transactions", map[string]interface{}{})
	defer FinishSpan(span)
	defer func() {
		if err != nil {
			SetSpanError(span, err)
			return
		}
		SetSpanSuccess(span)
	}()
	count, err := r.filtered(ctx, withDefaults(filter)).Count(ctx)
	if err != nil {
		return 0, ierr.WithError(err).WithHint("Failed to count bank transactions").Mark(ierr.ErrDatabase)
	}
	return count, nil
}

// withDefaults fills a nil filter or query filter with no limit.
func withDefaults(filter *types.BankTransactionFilter) *types.BankTransactionFilter {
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

// filtered is the query List and Count share: the scope, the filters and the view.
func (r *bankTransactionRepository) filtered(ctx context.Context, filter *types.BankTransactionFilter) *ent.BankTransactionQuery {
	query := ApplyBaseFilters(ctx, r.client.Reader(ctx).BankTransaction.Query(), filter, r.queryOpts).
		Where(r.predicates(ctx, filter)...)
	if view := viewPredicate(filter.View); view != nil {
		query = query.Where(view)
	}
	return query
}

func (r *bankTransactionRepository) Update(ctx context.Context, b *domainBankTransaction.BankTransaction) (err error) {
	span := StartRepositorySpan(ctx, "bank_transaction", "update_bank_transaction", map[string]interface{}{"bank_transaction_id": b.ID})
	defer FinishSpan(span)
	defer func() {
		if err != nil {
			SetSpanError(span, err)
			return
		}
		SetSpanSuccess(span)
	}()
	update := r.updateOne(ctx, b).
		SetReconciliationStatus(b.ReconciliationStatus).
		SetReconciliationReason(b.ReconciliationReason).
		SetClassification(b.Classification).
		SetConfirmedBy(b.ConfirmedBy).
		SetSplit(b.Split.ToEnt())
	setOrClear(b.ClassifiedAt, func(v time.Time) { update.SetClassifiedAt(v) }, func() { update.ClearClassifiedAt() })
	setOrClear(b.CustomerID, func(v string) { update.SetCustomerID(v) }, func() { update.ClearCustomerID() })
	setOrClear(b.ConfirmedAt, func(v time.Time) { update.SetConfirmedAt(v) }, func() { update.ClearConfirmedAt() })
	if b.Split == nil {
		update.ClearSplit()
	}
	if len(b.Suggestions) > 0 {
		update.SetSuggestions(b.Suggestions)
	} else {
		update.ClearSuggestions()
	}
	return r.save(ctx, update, b.ID)
}

func (r *bankTransactionRepository) updateOne(ctx context.Context, b *domainBankTransaction.BankTransaction) *ent.BankTransactionUpdateOne {
	return r.client.Writer(ctx).BankTransaction.UpdateOneID(b.ID).
		Where(
			banktransaction.TenantID(types.GetTenantID(ctx)),
			banktransaction.EnvironmentID(types.GetEnvironmentID(ctx)),
			banktransaction.Status(string(types.StatusPublished)),
		).
		SetUpdatedAt(b.UpdatedAt).
		SetUpdatedBy(types.GetUserID(ctx))
}

func (r *bankTransactionRepository) save(ctx context.Context, update *ent.BankTransactionUpdateOne, id string) error {
	if _, err := update.Save(ctx); err != nil {
		return r.notFoundOr(err, id)
	}
	return nil
}

func (r *bankTransactionRepository) notFoundOr(err error, id string) error {
	if ent.IsNotFound(err) {
		return ierr.WithError(err).
			WithHintf("Bank transaction %s was not found", id).
			WithReportableDetails(map[string]any{"bank_transaction_id": id}).
			Mark(ierr.ErrNotFound)
	}
	return ierr.WithError(err).WithHint("Failed to read the bank transaction").Mark(ierr.ErrDatabase)
}

// currencySummary is one currency's row of the summary.
type currencySummary struct {
	Currency               string          `sql:"currency"`
	Lines                  int             `sql:"lines"`
	NeedsReview            int             `sql:"needs_review"`
	Matched                int             `sql:"matched"`
	Excluded               int             `sql:"excluded"`
	NeedsReviewAmount      decimal.Decimal `sql:"needs_review_amount"`
	UnmatchedCash          decimal.Decimal `sql:"unmatched_cash"`
	MatchedAmount          decimal.Decimal `sql:"matched_amount"`
	ConfirmedCount         int             `sql:"confirmed_count"`
	ConfirmedAmount        decimal.Decimal `sql:"confirmed_amount"`
	PendingCount           int             `sql:"pending_count"`
	PendingAmount          decimal.Decimal `sql:"pending_amount"`
	CustomerPaymentsCount  int             `sql:"customer_payments_count"`
	CustomerPaymentsAmount decimal.Decimal `sql:"customer_payments_amount"`
}

// Summary groups the filtered lines by currency; each tab and tally is a FILTER over the same Ent predicates the
// list uses, so the counts always agree with the list.
func (r *bankTransactionRepository) Summary(ctx context.Context, filter *types.BankTransactionFilter) (_ *domainBankTransaction.Summary, err error) {
	span := StartRepositorySpan(ctx, "bank_transaction", "summarize_transactions", map[string]interface{}{})
	defer FinishSpan(span)
	defer func() {
		if err != nil {
			SetSpanError(span, err)
			return
		}
		SetSpanSuccess(span)
	}()
	filter = withDefaults(filter)
	pending := banktransaction.ReconciliationStatusEQ(types.BankTransactionStatusPending)
	confirmed := banktransaction.ReconciliationStatusEQ(types.BankTransactionStatusConfirmed)
	needsReview := viewPredicate(types.PaymentViewNeedsReview)
	matched := viewPredicate(types.PaymentViewMatched)
	excluded := viewPredicate(types.PaymentViewExcluded)
	// A customer payment is a line an auto-match rate counts: not excluded and not not_customer_payment.
	customerPayment := banktransaction.And(
		banktransaction.ReconciliationStatusNEQ(types.BankTransactionStatusIgnored),
		banktransaction.ClassificationNEQ(types.MatchClassificationNotCustomerPayment),
	)
	confirmedPayment := banktransaction.And(customerPayment, confirmed)
	pendingPayment := banktransaction.And(customerPayment, pending)

	selector := entsql.Dialect(dialect.Postgres).Select().From(entsql.Table(banktransaction.Table))
	for _, p := range append(r.scope(ctx, filter.GetStatus()), r.predicates(ctx, filter)...) {
		p(selector)
	}
	currency := "lower(" + selector.C(banktransaction.FieldCurrency) + ")"
	amount := selector.C(banktransaction.FieldAmount)
	// What a confirmed line applied to invoices: its amount less what its split left unapplied.
	applied := amount + " - COALESCE((" + selector.C(banktransaction.FieldSplit) + " ->> 'unapplied_amount')::numeric, 0)"
	selector.Select(entsql.As(currency, "currency"), entsql.As("count(*)", "lines")).
		AppendSelectExprAs(countWhere(needsReview), "needs_review").
		AppendSelectExprAs(countWhere(matched), "matched").
		AppendSelectExprAs(countWhere(excluded), "excluded").
		AppendSelectExprAs(sumWhere(amount, needsReview), "needs_review_amount").
		AppendSelectExprAs(sumWhere(amount, pending), "unmatched_cash").
		AppendSelectExprAs(sumWhere(applied, matched), "matched_amount").
		AppendSelectExprAs(countWhere(confirmedPayment), "confirmed_count").
		AppendSelectExprAs(sumWhere(amount, confirmedPayment), "confirmed_amount").
		AppendSelectExprAs(countWhere(pendingPayment), "pending_count").
		AppendSelectExprAs(sumWhere(amount, pendingPayment), "pending_amount").
		AppendSelectExprAs(countWhere(customerPayment), "customer_payments_count").
		AppendSelectExprAs(sumWhere(amount, customerPayment), "customer_payments_amount").
		GroupBy(currency)
	query, args := selector.Query()

	rows, err := r.client.Reader(ctx).QueryContext(ctx, query, args...)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to summarize transactions").Mark(ierr.ErrDatabase)
	}
	defer rows.Close() // #nosec G104 -- deferred close
	var groups []currencySummary
	if err := entsql.ScanSlice(rows, &groups); err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to summarize transactions").Mark(ierr.ErrDatabase)
	}

	summary := &domainBankTransaction.Summary{
		Counts:            map[types.PaymentView]int{},
		NeedsReviewAmount: map[string]decimal.Decimal{},
		UnmatchedCash:     map[string]decimal.Decimal{},
		MatchedInRange:    map[string]decimal.Decimal{},
		AutoMatch:         map[string]*domainBankTransaction.AutoMatch{},
	}
	for _, g := range groups {
		summary.Counts[types.PaymentViewAll] += g.Lines
		summary.Counts[types.PaymentViewNeedsReview] += g.NeedsReview
		summary.Counts[types.PaymentViewMatched] += g.Matched
		summary.Counts[types.PaymentViewExcluded] += g.Excluded
		summary.NeedsReviewAmount[g.Currency] = g.NeedsReviewAmount
		summary.UnmatchedCash[g.Currency] = g.UnmatchedCash
		summary.MatchedInRange[g.Currency] = g.MatchedAmount
		summary.AutoMatch[g.Currency] = &domainBankTransaction.AutoMatch{
			Confirmed:        domainBankTransaction.MatchTally{Count: g.ConfirmedCount, Amount: g.ConfirmedAmount},
			Pending:          domainBankTransaction.MatchTally{Count: g.PendingCount, Amount: g.PendingAmount},
			CustomerPayments: domainBankTransaction.MatchTally{Count: g.CustomerPaymentsCount, Amount: g.CustomerPaymentsAmount},
		}
	}
	// Without a currency filter the groups are already every currency.
	if filter.Currency == "" {
		summary.AvailableCurrencies = lo.Map(groups, func(g currencySummary, _ int) string { return g.Currency })
		sort.Strings(summary.AvailableCurrencies)
		return summary, nil
	}
	if summary.AvailableCurrencies, err = r.currencies(ctx, filter.WithoutCurrency()); err != nil {
		return nil, err
	}
	return summary, nil
}

// currencies lists the distinct lowercase currencies of the lines under the filter, sorted.
func (r *bankTransactionRepository) currencies(ctx context.Context, filter *types.BankTransactionFilter) ([]string, error) {
	stored, err := r.client.Reader(ctx).BankTransaction.Query().
		Where(append(r.scope(ctx, filter.GetStatus()), r.predicates(ctx, filter)...)...).
		Unique(true).
		Select(banktransaction.FieldCurrency).
		Strings(ctx)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to list transaction currencies").Mark(ierr.ErrDatabase)
	}
	currencies := []string{}
	for _, code := range stored {
		currencies = append(currencies, strings.ToLower(code))
	}
	currencies = lo.Uniq(currencies)
	sort.Strings(currencies)
	return currencies, nil
}

// scope keeps the rows of the tenant and environment in ctx with status, published when empty, as ApplyBaseFilters
// does for the list.
func (r *bankTransactionRepository) scope(ctx context.Context, status string) []predicate.BankTransaction {
	return []predicate.BankTransaction{
		banktransaction.TenantID(types.GetTenantID(ctx)),
		banktransaction.EnvironmentID(types.GetEnvironmentID(ctx)),
		banktransaction.Status(lo.CoalesceOrEmpty(status, string(types.StatusPublished))),
	}
}

// unclassified keeps lines classification has not reached; classified_at is what marks a classified line, and the
// builder always sets it with the classification.
func unclassified() predicate.BankTransaction {
	return banktransaction.ClassifiedAtIsNil()
}

// predicates are the filter's conditions, shared by the list, the count and the summary; the scope and the view are
// left out.
func (r *bankTransactionRepository) predicates(ctx context.Context, filter *types.BankTransactionFilter) []predicate.BankTransaction {
	var predicates []predicate.BankTransaction
	if len(filter.IDs) > 0 {
		predicates = append(predicates, banktransaction.IDIn(filter.IDs...))
	}
	if len(filter.ReconciliationStatuses) > 0 {
		predicates = append(predicates, banktransaction.ReconciliationStatusIn(filter.ReconciliationStatuses...))
	}
	if len(filter.IdempotencyKeys) > 0 {
		predicates = append(predicates, banktransaction.IdempotencyKeyIn(filter.IdempotencyKeys...))
	}
	if filter.Unclassified {
		predicates = append(predicates, unclassified())
	}
	if filter.CustomerOrUnresolved != "" {
		predicates = append(predicates, banktransaction.Or(
			banktransaction.CustomerID(filter.CustomerOrUnresolved),
			banktransaction.CustomerIDIsNil(),
		))
	}
	if filter.ReconciliationStatus != "" {
		predicates = append(predicates, banktransaction.ReconciliationStatusEQ(filter.ReconciliationStatus))
	}
	if filter.CustomerID != "" {
		predicates = append(predicates, banktransaction.CustomerID(filter.CustomerID))
	}
	if filter.Currency != "" {
		predicates = append(predicates, banktransaction.CurrencyEqualFold(filter.Currency))
	}
	if len(filter.FileSHA256) > 0 {
		predicates = append(predicates, banktransaction.FileSha256In(filter.FileSHA256...))
	}
	if len(filter.Classifications) > 0 {
		predicates = append(predicates, banktransaction.ClassificationIn(filter.Classifications...))
	}
	if filter.ReceivedFrom != nil {
		predicates = append(predicates, banktransaction.ValueDateGTE(*filter.ReceivedFrom))
	}
	if filter.ReceivedTo != nil {
		predicates = append(predicates, banktransaction.ValueDateLT(*filter.ReceivedTo))
	}
	if search := strings.TrimSpace(filter.Q); search != "" {
		predicates = append(predicates, searchPredicate(ctx, search))
	}
	return predicates
}

// searchPredicate matches a line by its payer or narration, its id, its amount however written, its customer's name or
// external id, or the number of an invoice its split pays. Customers and invoices are read in the caller's tenant and
// environment.
func searchPredicate(ctx context.Context, search string) predicate.BankTransaction {
	conditions := []predicate.BankTransaction{
		banktransaction.PayerNameContainsFold(search),
		banktransaction.NarrationContainsFold(search),
		banktransaction.ID(search),
		searchesCustomer(ctx, search),
		paysSearchedInvoice(ctx, search),
	}
	if amount, ok := domainBankTransaction.ParseSearchAmount(search); ok {
		conditions = append(conditions, amountPredicate(amount))
	}
	return banktransaction.Or(conditions...)
}

// amountPredicate is a searched amount: exact, or the whole number's range.
func amountPredicate(amount domainBankTransaction.SearchAmount) predicate.BankTransaction {
	if amount.To == nil {
		return banktransaction.AmountEQ(amount.From)
	}
	return banktransaction.And(banktransaction.AmountGTE(amount.From), banktransaction.AmountLT(*amount.To))
}

// paysInvoiceIn matches a line whose split pays one of invoiceIDs. A split stored with "lines": null pays none.
func searchesCustomer(ctx context.Context, search string) predicate.BankTransaction {
	return func(s *entsql.Selector) {
		t := entsql.Table(customer.Table)
		customers := entsql.Select(t.C(customer.FieldID)).From(t).Where(entsql.And(
			entsql.EQ(t.C(customer.FieldTenantID), types.GetTenantID(ctx)),
			entsql.EQ(t.C(customer.FieldEnvironmentID), types.GetEnvironmentID(ctx)),
			entsql.In(t.C(customer.FieldStatus), string(types.StatusPublished), string(types.StatusArchived)),
			entsql.Or(entsql.ContainsFold(t.C(customer.FieldName), search), entsql.ContainsFold(t.C(customer.FieldExternalID), search)),
		))
		s.Where(entsql.In(s.C(banktransaction.FieldCustomerID), customers))
	}
}

func paysSearchedInvoice(ctx context.Context, search string) predicate.BankTransaction {
	return func(s *entsql.Selector) {
		t := entsql.Table(invoice.Table)
		invoices := entsql.Select(t.C(invoice.FieldID)).From(t).Where(entsql.And(
			entsql.EQ(t.C(invoice.FieldTenantID), types.GetTenantID(ctx)),
			entsql.EQ(t.C(invoice.FieldEnvironmentID), types.GetEnvironmentID(ctx)),
			entsql.EQ(t.C(invoice.FieldStatus), string(types.StatusPublished)),
			entsql.ContainsFold(t.C(invoice.FieldInvoiceNumber), search),
		))
		s.Where(entsql.P(func(b *entsql.Builder) {
			b.WriteString("EXISTS (SELECT 1 FROM jsonb_array_elements(COALESCE(NULLIF(" + s.C(banktransaction.FieldSplit) + " -> 'lines', 'null'::jsonb), '[]'::jsonb)) l").
				WriteString(" WHERE l ->> 'invoice_id' IN ").Nested(func(b *entsql.Builder) { b.Join(invoices) }).WriteString(")")
		}))
	}
}

// viewPredicate is a tab: needs review is every pending line, classified or not, matched the confirmed lines, excluded
// the ignored ones. All has none.
func viewPredicate(view types.PaymentView) predicate.BankTransaction {
	switch view {
	case types.PaymentViewNeedsReview:
		return banktransaction.ReconciliationStatusEQ(types.BankTransactionStatusPending)
	case types.PaymentViewMatched:
		return banktransaction.ReconciliationStatusEQ(types.BankTransactionStatusConfirmed)
	case types.PaymentViewExcluded:
		return banktransaction.ReconciliationStatusEQ(types.BankTransactionStatusIgnored)
	default:
		return nil
	}
}

// countWhere is count(*) of the rows p keeps.
func countWhere(p predicate.BankTransaction) entsql.Querier {
	return entsql.ExprFunc(func(b *entsql.Builder) {
		b.WriteString("count(*) FILTER (WHERE ").Join(whereOf(p)).WriteString(")")
	})
}

// sumWhere is the sum of column over the rows p keeps, zero when none.
func sumWhere(column string, p predicate.BankTransaction) entsql.Querier {
	return entsql.ExprFunc(func(b *entsql.Builder) {
		b.WriteString("COALESCE(sum(" + column + ") FILTER (WHERE ").Join(whereOf(p)).WriteString("), 0)")
	})
}

// whereOf renders an Ent predicate as the condition it adds to a bank_transactions query.
func whereOf(p predicate.BankTransaction) *entsql.Predicate {
	selector := entsql.Dialect(dialect.Postgres).Select().From(entsql.Table(banktransaction.Table))
	p(selector)
	return selector.P()
}

// ImportProgress counts how far the classification of one statement file's lines got. A line a person already
// decided counts as done.
func (r *bankTransactionRepository) ImportProgress(ctx context.Context, fileSHA256 string) (_ *domainBankTransaction.ImportProgress, err error) {
	span := StartRepositorySpan(ctx, "bank_transaction", "get_import_progress", map[string]interface{}{"file_sha256": fileSHA256})
	defer FinishSpan(span)
	defer func() {
		if err != nil {
			SetSpanError(span, err)
			return
		}
		SetSpanSuccess(span)
	}()
	file := r.client.Reader(ctx).BankTransaction.Query().
		Where(append(r.scope(ctx, ""), banktransaction.FileSha256(fileSHA256))...)
	pending := banktransaction.ReconciliationStatusEQ(types.BankTransactionStatusPending)
	progress := &domainBankTransaction.ImportProgress{FileSHA256: fileSHA256, Classifications: map[types.MatchClassification]int{}}

	var totals []struct {
		Count int        `json:"count"`
		Min   *time.Time `json:"min"`
	}
	if err := file.Clone().Aggregate(ent.Count(), ent.Min(banktransaction.FieldCreatedAt)).Scan(ctx, &totals); err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to read the import's progress").Mark(ierr.ErrDatabase)
	}
	if len(totals) == 0 || totals[0].Count == 0 {
		return progress, nil
	}
	progress.Total, progress.CreatedAt = totals[0].Count, lo.FromPtr(totals[0].Min)

	names, err := file.Clone().
		Order(ent.Asc(banktransaction.FieldCreatedAt), ent.Asc(banktransaction.FieldID)).
		Limit(1).
		Select(banktransaction.FieldFileName).
		Strings(ctx)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to read the import's progress").Mark(ierr.ErrDatabase)
	}
	progress.FileName = lo.FirstOrEmpty(names)

	if progress.Classified, err = file.Clone().Where(banktransaction.Or(banktransaction.Not(pending), banktransaction.Not(unclassified()))).Count(ctx); err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to read the import's progress").Mark(ierr.ErrDatabase)
	}

	var groups []struct {
		Classification types.MatchClassification `json:"classification"`
		Count          int                       `json:"count"`
	}
	if err := file.Clone().Where(pending, banktransaction.Not(unclassified())).
		GroupBy(banktransaction.FieldClassification).
		Aggregate(ent.Count()).
		Scan(ctx, &groups); err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to read the import's progress").Mark(ierr.ErrDatabase)
	}
	for _, g := range groups {
		progress.Classifications[g.Classification] += g.Count
	}
	return progress, nil
}

// ListImports groups the environment's bank lines by statement file, newest first import first.
func (r *bankTransactionRepository) ListImports(ctx context.Context, filter *types.QueryFilter) (_ []*domainBankTransaction.StatementFile, _ int, err error) {
	span := StartRepositorySpan(ctx, "bank_transaction", "list_statement_files", map[string]interface{}{})
	defer FinishSpan(span)
	defer func() {
		if err != nil {
			SetSpanError(span, err)
			return
		}
		SetSpanSuccess(span)
	}()
	if filter == nil {
		filter = types.NewDefaultQueryFilter()
	}
	client := r.client.Reader(ctx)
	total, err := client.BankTransaction.Query().
		Where(r.scope(ctx, "")...).
		Unique(true).
		Select(banktransaction.FieldFileSha256).
		Count(ctx)
	if err != nil {
		return nil, 0, ierr.WithError(err).WithHint("Failed to count statement files").Mark(ierr.ErrDatabase)
	}

	selector := entsql.Dialect(dialect.Postgres).Select().From(entsql.Table(banktransaction.Table))
	for _, p := range r.scope(ctx, "") {
		p(selector)
	}
	sha, createdAt, currency := selector.C(banktransaction.FieldFileSha256), selector.C(banktransaction.FieldCreatedAt), selector.C(banktransaction.FieldCurrency)
	firstImportedAt := "min(" + createdAt + ")"
	selector.Select(
		entsql.As(sha, "file_sha256"),
		entsql.As("COALESCE((array_agg("+selector.C(banktransaction.FieldFileName)+" ORDER BY "+createdAt+", "+selector.C(banktransaction.FieldID)+"))[1], '')", "file_name"),
		entsql.As(firstImportedAt, "first_imported_at"),
		entsql.As("count(*)", "lines"),
		entsql.As("array_agg(DISTINCT lower("+currency+") ORDER BY lower("+currency+"))", "currencies"),
	).
		AppendSelectExprAs(countWhere(banktransaction.ReconciliationStatusEQ(types.BankTransactionStatusPending)), "pending").
		GroupBy(sha).
		OrderBy(entsql.Desc(firstImportedAt), sha)
	if !filter.IsUnlimited() {
		selector.Limit(filter.GetLimit()).Offset(filter.GetOffset())
	}
	query, args := selector.Query()
	rows, err := client.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, ierr.WithError(err).WithHint("Failed to list statement files").Mark(ierr.ErrDatabase)
	}
	defer rows.Close() // #nosec G104 -- deferred close
	var groups []struct {
		FileSHA256      string         `sql:"file_sha256"`
		FileName        string         `sql:"file_name"`
		FirstImportedAt time.Time      `sql:"first_imported_at"`
		Lines           int            `sql:"lines"`
		Pending         int            `sql:"pending"`
		Currencies      pq.StringArray `sql:"currencies"`
	}
	if err := entsql.ScanSlice(rows, &groups); err != nil {
		return nil, 0, ierr.WithError(err).WithHint("Failed to list statement files").Mark(ierr.ErrDatabase)
	}
	files := make([]*domainBankTransaction.StatementFile, 0, len(groups))
	for _, g := range groups {
		files = append(files, &domainBankTransaction.StatementFile{ContentSHA256: g.FileSHA256, FileName: g.FileName,
			FirstImportedAt: g.FirstImportedAt, Lines: g.Lines, Pending: g.Pending, Currencies: g.Currencies})
	}
	return files, total, nil
}

// BankTransactionQuery type alias for better readability
type BankTransactionQuery = *ent.BankTransactionQuery

// BankTransactionQueryOptions implements BaseQueryOptions for bank transaction queries
type BankTransactionQueryOptions struct{}

func (o BankTransactionQueryOptions) ApplyTenantFilter(ctx context.Context, query BankTransactionQuery) BankTransactionQuery {
	return query.Where(banktransaction.TenantID(types.GetTenantID(ctx)))
}

func (o BankTransactionQueryOptions) ApplyEnvironmentFilter(ctx context.Context, query BankTransactionQuery) BankTransactionQuery {
	return query.Where(banktransaction.EnvironmentID(types.GetEnvironmentID(ctx)))
}

func (o BankTransactionQueryOptions) ApplyStatusFilter(query BankTransactionQuery, status string) BankTransactionQuery {
	if status == "" {
		return query.Where(banktransaction.Status(string(types.StatusPublished)))
	}
	return query.Where(banktransaction.Status(status))
}

// ApplySortFilter sorts by field, the id breaking ties in the same direction.
func (o BankTransactionQueryOptions) ApplySortFilter(query BankTransactionQuery, field string, order string) BankTransactionQuery {
	orderFunc := ent.Desc
	if order == "asc" {
		orderFunc = ent.Asc
	}
	return query.Order(orderFunc(o.GetFieldName(field)), orderFunc(banktransaction.FieldID))
}

func (o BankTransactionQueryOptions) ApplyPaginationFilter(query BankTransactionQuery, limit int, offset int) BankTransactionQuery {
	query = query.Limit(limit)
	if offset > 0 {
		query = query.Offset(offset)
	}
	return query
}

// GetFieldName maps the grid's sorts to columns: received_at is the value date, amount itself; any other field sorts
// by value date.
func (o BankTransactionQueryOptions) GetFieldName(field string) string {
	if field == "amount" {
		return banktransaction.FieldAmount
	}
	return banktransaction.FieldValueDate
}
