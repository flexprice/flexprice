package ent

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/banktransaction"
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

type bankTransactionRepository struct {
	client postgres.IClient
	log    *logger.Logger
}

func NewBankTransactionRepository(client postgres.IClient, log *logger.Logger) domainBankTransaction.Repository {
	return &bankTransactionRepository{client: client, log: log}
}

func (r *bankTransactionRepository) CreateBulk(ctx context.Context, lines []*domainBankTransaction.BankTransaction) (err error) {
	span := StartRepositorySpan(ctx, "bank_transaction", "create_bank_transactions", map[string]interface{}{"count": len(lines)})
	defer func() { endRepositorySpan(span, err) }()
	if len(lines) == 0 {
		return nil
	}
	client := r.client.Writer(ctx)
	builders := make([]*ent.BankTransactionCreate, 0, len(lines))
	for _, b := range lines {
		builders = append(builders, client.BankTransaction.Create().
			SetID(b.ID).
			SetTenantID(b.TenantID).
			SetEnvironmentID(b.EnvironmentID).
			SetStatus(string(b.Status)).
			SetCreatedAt(b.CreatedAt).
			SetUpdatedAt(b.UpdatedAt).
			SetCreatedBy(b.CreatedBy).
			SetUpdatedBy(b.UpdatedBy).
			SetFingerprint(b.Fingerprint).
			SetNillableTransactionKey(b.TransactionKey).
			SetNillableFileSha256(b.FileSHA256).
			SetNillableFileName(b.FileName).
			SetAmount(b.Amount).
			SetCurrency(b.Currency).
			SetValueDate(b.ValueDate).
			SetNillableNarration(b.Narration).
			SetNillablePayerName(b.PayerName).
			SetNillablePayerAccount(b.PayerAccount).
			SetSource(b.Source).
			SetReconciliationStatus(b.ReconciliationStatus).
			SetNillableIgnoreReason(b.IgnoreReason).
			SetMatchEvidence(b.Evidence()))
	}
	if _, err := client.BankTransaction.CreateBulk(builders...).Save(ctx); err != nil {
		if ent.IsConstraintError(err) {
			return ierr.WithError(err).WithHint("A line of this statement is already imported").Mark(ierr.ErrAlreadyExists)
		}
		return ierr.WithError(err).WithHint("Failed to save the bank transactions").Mark(ierr.ErrDatabase)
	}
	return nil
}

func (r *bankTransactionRepository) Get(ctx context.Context, id string) (_ *domainBankTransaction.BankTransaction, err error) {
	span := StartRepositorySpan(ctx, "bank_transaction", "get_bank_transaction", map[string]interface{}{"bank_transaction_id": id})
	defer func() { endRepositorySpan(span, err) }()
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
	defer func() { endRepositorySpan(span, err) }()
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

func (r *bankTransactionRepository) List(ctx context.Context, filter *types.BankTransactionFilter) (_ []*domainBankTransaction.BankTransaction, err error) {
	span := StartRepositorySpan(ctx, "bank_transaction", "list_bank_transactions", map[string]interface{}{})
	defer func() { endRepositorySpan(span, err) }()
	query := r.client.Reader(ctx).BankTransaction.Query().
		Where(
			banktransaction.TenantID(types.GetTenantID(ctx)),
			banktransaction.EnvironmentID(types.GetEnvironmentID(ctx)),
			banktransaction.Status(string(types.StatusPublished)),
		)
	if filter == nil {
		filter = types.NewNoLimitBankTransactionFilter()
	}
	if len(filter.IDs) > 0 {
		query = query.Where(banktransaction.IDIn(filter.IDs...))
	}
	if len(filter.ReconciliationStatuses) > 0 {
		query = query.Where(banktransaction.ReconciliationStatusIn(filter.ReconciliationStatuses...))
	}
	if filter.FileSHA256 != nil {
		query = query.Where(banktransaction.FileSha256(*filter.FileSHA256))
	}
	if len(filter.Fingerprints) > 0 {
		query = query.Where(banktransaction.FingerprintIn(filter.Fingerprints...))
	}
	if len(filter.TransactionKeys) > 0 {
		query = query.Where(banktransaction.TransactionKeyIn(filter.TransactionKeys...))
	}
	if filter.Currency != "" {
		query = query.Where(banktransaction.CurrencyEqualFold(filter.Currency))
	}
	if filter.CustomerOrUnresolved != "" {
		query = query.Where(banktransaction.Or(
			banktransaction.CustomerID(filter.CustomerOrUnresolved),
			banktransaction.SuggestedCustomerID(filter.CustomerOrUnresolved),
			banktransaction.And(banktransaction.CustomerIDIsNil(), banktransaction.SuggestedCustomerIDIsNil()),
		))
	}
	query = query.Order(ent.Asc(banktransaction.FieldValueDate), ent.Asc(banktransaction.FieldID))
	if filter.QueryFilter != nil && !filter.IsUnlimited() {
		query = query.Limit(filter.GetLimit()).Offset(filter.GetOffset())
	}
	rows, err := query.All(ctx)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to list bank transactions").Mark(ierr.ErrDatabase)
	}
	return lo.Map(rows, func(row *ent.BankTransaction, _ int) *domainBankTransaction.BankTransaction {
		return domainBankTransaction.FromEnt(row)
	}), nil
}

func (r *bankTransactionRepository) Update(ctx context.Context, b *domainBankTransaction.BankTransaction) (err error) {
	span := StartRepositorySpan(ctx, "bank_transaction", "update_bank_transaction", map[string]interface{}{"bank_transaction_id": b.ID})
	defer func() { endRepositorySpan(span, err) }()
	update := r.updateOne(ctx, b).
		SetReconciliationStatus(b.ReconciliationStatus).
		SetSplit(b.Split)
	setOrClear(b.IgnoreReason, func(v string) { update.SetIgnoreReason(v) }, func() { update.ClearIgnoreReason() })
	setOrClear(b.DuplicateOfID, func(v string) { update.SetDuplicateOfID(v) }, func() { update.ClearDuplicateOfID() })
	setOrClear(b.CustomerID, func(v string) { update.SetCustomerID(v) }, func() { update.ClearCustomerID() })
	setOrClear(b.ConfirmedBy, func(v string) { update.SetConfirmedBy(v) }, func() { update.ClearConfirmedBy() })
	setOrClear(b.ConfirmedAt, func(v time.Time) { update.SetConfirmedAt(v) }, func() { update.ClearConfirmedAt() })
	if b.Split == nil {
		update.ClearSplit()
	}
	return r.save(ctx, update, b.ID)
}

func (r *bankTransactionRepository) SaveSuggestion(ctx context.Context, b *domainBankTransaction.BankTransaction) (err error) {
	span := StartRepositorySpan(ctx, "bank_transaction", "save_bank_transaction_suggestion", map[string]interface{}{"bank_transaction_id": b.ID})
	defer func() { endRepositorySpan(span, err) }()
	update := r.updateOne(ctx, b).
		Where(banktransaction.ReconciliationStatusEQ(types.BankTransactionStatusPending))
	setOrClear(b.Classification, func(v types.MatchClassification) { update.SetClassification(v) }, func() { update.ClearClassification() })
	setOrClear(b.ClassificationVersion, func(v string) { update.SetClassificationVersion(v) }, func() { update.ClearClassificationVersion() })
	setOrClear(b.ClassifiedAt, func(v time.Time) { update.SetClassifiedAt(v) }, func() { update.ClearClassifiedAt() })
	setOrClear(b.SuggestedCustomerID, func(v string) { update.SetSuggestedCustomerID(v) }, func() { update.ClearSuggestedCustomerID() })
	if b.SuggestedSplit != nil {
		update.SetSuggestedSplit(b.SuggestedSplit)
	} else {
		update.ClearSuggestedSplit()
	}
	if b.MatchEvidence != nil {
		update.SetMatchEvidence(b.MatchEvidence)
	} else {
		update.ClearMatchEvidence()
	}
	_, err = update.Save(ctx)
	if ent.IsNotFound(err) {
		// The line was decided meanwhile; its suggestion no longer matters.
		return nil
	}
	if err != nil {
		return ierr.WithError(err).WithHint("Failed to save the bank transaction's suggestion").Mark(ierr.ErrDatabase)
	}
	return nil
}

func (r *bankTransactionRepository) ResetSuggestion(ctx context.Context, b *domainBankTransaction.BankTransaction, version string) (_ bool, err error) {
	span := StartRepositorySpan(ctx, "bank_transaction", "reset_bank_transaction_suggestion", map[string]interface{}{"bank_transaction_id": b.ID})
	defer func() { endRepositorySpan(span, err) }()
	_, err = r.updateOne(ctx, b).
		Where(
			banktransaction.ReconciliationStatusEQ(types.BankTransactionStatusPending),
			banktransaction.ClassificationVersion(version),
			banktransaction.CustomerIDIsNil(),
			banktransaction.SplitIsNil(),
		).
		ClearClassification().ClearClassificationVersion().ClearClassifiedAt().
		ClearSuggestedCustomerID().ClearSuggestedSplit().
		SetMatchEvidence(b.MatchEvidence).
		Save(ctx)
	if ent.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, ierr.WithError(err).WithHint("Failed to reset the bank transaction's suggestion").Mark(ierr.ErrDatabase)
	}
	return true, nil
}

func (r *bankTransactionRepository) updateOne(ctx context.Context, b *domainBankTransaction.BankTransaction) *ent.BankTransactionUpdateOne {
	return r.client.Writer(ctx).BankTransaction.UpdateOneID(b.ID).
		Where(
			banktransaction.TenantID(types.GetTenantID(ctx)),
			banktransaction.EnvironmentID(types.GetEnvironmentID(ctx)),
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

// ListPage reads the grid's page with Ent: the shared filters, the view, the sort, then the page.
func (r *bankTransactionRepository) ListPage(ctx context.Context, filter *types.TransactionFilter) (_ []*domainBankTransaction.BankTransaction, _ int, err error) {
	span := StartRepositorySpan(ctx, "bank_transaction", "list_transactions_page", map[string]interface{}{})
	defer func() { endRepositorySpan(span, err) }()
	query := r.client.Reader(ctx).BankTransaction.Query().Where(r.gridPredicates(ctx, filter)...)
	if view := viewPredicate(filter.View, filter.ProcessingFiles); view != nil {
		query = query.Where(view)
	}

	total, err := query.Clone().Count(ctx)
	if err != nil {
		return nil, 0, ierr.WithError(err).WithHint("Failed to count transactions").Mark(ierr.ErrDatabase)
	}

	query = query.Order(gridOrder(filter)...)
	if filter.QueryFilter != nil && !filter.IsUnlimited() {
		query = query.Limit(filter.GetLimit()).Offset(filter.GetOffset())
	}
	rows, err := query.All(ctx)
	if err != nil {
		return nil, 0, ierr.WithError(err).WithHint("Failed to list transactions").Mark(ierr.ErrDatabase)
	}
	return lo.Map(rows, func(row *ent.BankTransaction, _ int) *domainBankTransaction.BankTransaction {
		return domainBankTransaction.FromEnt(row)
	}), total, nil
}

// Summary groups the filtered lines by currency; each tab and tally is a FILTER over the same Ent predicates the
// list uses, so the counts always agree with the list.
func (r *bankTransactionRepository) Summary(ctx context.Context, filter *types.TransactionFilter) (_ *domainBankTransaction.Summary, err error) {
	span := StartRepositorySpan(ctx, "bank_transaction", "summarize_transactions", map[string]interface{}{})
	defer func() { endRepositorySpan(span, err) }()
	pending := banktransaction.ReconciliationStatusEQ(types.BankTransactionStatusPending)
	confirmed := banktransaction.ReconciliationStatusEQ(types.BankTransactionStatusConfirmed)
	needsReview := viewPredicate(types.PaymentViewNeedsReview, filter.ProcessingFiles)
	matched := viewPredicate(types.PaymentViewMatched, nil)
	excluded := viewPredicate(types.PaymentViewExcluded, nil)
	// A customer payment is a line an auto-match rate counts: not excluded and not NOT_CUSTOMER_PAYMENT.
	customerPayment := banktransaction.And(
		banktransaction.ReconciliationStatusNotIn(types.BankTransactionStatusIgnored, types.BankTransactionStatusDuplicate),
		banktransaction.Or(
			banktransaction.ClassificationIsNil(),
			banktransaction.ClassificationNEQ(types.MatchClassificationNotCustomerPayment),
		),
	)
	autoApplied := banktransaction.And(customerPayment, confirmed, autoAppliedEvidence())
	byPerson := banktransaction.And(customerPayment, confirmed, banktransaction.Not(autoAppliedEvidence()))
	pendingPayment := banktransaction.And(customerPayment, pending)

	selector := entsql.Dialect(dialect.Postgres).Select().From(entsql.Table(banktransaction.Table))
	for _, p := range r.gridPredicates(ctx, filter) {
		p(selector)
	}
	currency := "lower(" + selector.C(banktransaction.FieldCurrency) + ")"
	amount := selector.C(banktransaction.FieldAmount)
	selector.SelectExpr(
		entsql.Raw(currency),
		entsql.Raw("count(*)"),
		countWhere(needsReview),
		countWhere(matched),
		countWhere(excluded),
		sumWhere(amount, needsReview),
		sumWhere(amount, pending),
		sumWhere(amount, matched),
		countWhere(autoApplied), sumWhere(amount, autoApplied),
		countWhere(byPerson), sumWhere(amount, byPerson),
		countWhere(pendingPayment), sumWhere(amount, pendingPayment),
		countWhere(customerPayment), sumWhere(amount, customerPayment),
	).GroupBy(currency)
	query, args := selector.Query()

	rows, err := r.client.Reader(ctx).QueryContext(ctx, query, args...)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to summarize transactions").Mark(ierr.ErrDatabase)
	}
	defer rows.Close() // #nosec G104 -- deferred close

	summary := &domainBankTransaction.Summary{
		Counts:            map[types.PaymentView]int{},
		NeedsReviewAmount: map[string]decimal.Decimal{},
		UnmatchedCash:     map[string]decimal.Decimal{},
		MatchedInRange:    map[string]decimal.Decimal{},
		AutoMatch:         map[string]*domainBankTransaction.AutoMatch{},
	}
	for rows.Next() {
		var code string
		var all, review, matchedCount, excludedCount int
		var reviewAmount, unmatchedCash, matchedAmount decimal.Decimal
		auto := &domainBankTransaction.AutoMatch{}
		if err := rows.Scan(&code, &all, &review, &matchedCount, &excludedCount, &reviewAmount, &unmatchedCash, &matchedAmount,
			&auto.AutoApplied.Count, &auto.AutoApplied.Amount, &auto.ConfirmedByPerson.Count, &auto.ConfirmedByPerson.Amount,
			&auto.Pending.Count, &auto.Pending.Amount, &auto.CustomerPayments.Count, &auto.CustomerPayments.Amount); err != nil {
			return nil, ierr.WithError(err).WithHint("Failed to summarize transactions").Mark(ierr.ErrDatabase)
		}
		summary.Counts[types.PaymentViewAll] += all
		summary.Counts[types.PaymentViewNeedsReview] += review
		summary.Counts[types.PaymentViewMatched] += matchedCount
		summary.Counts[types.PaymentViewExcluded] += excludedCount
		summary.NeedsReviewAmount[code] = reviewAmount
		summary.UnmatchedCash[code] = unmatchedCash
		summary.MatchedInRange[code] = matchedAmount
		summary.AutoMatch[code] = auto
	}
	if err := rows.Err(); err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to summarize transactions").Mark(ierr.ErrDatabase)
	}
	if summary.AvailableCurrencies, err = r.currencies(ctx, filter.WithoutCurrency()); err != nil {
		return nil, err
	}
	return summary, nil
}

// currencies lists the distinct lowercase currencies of the lines under the filter, sorted.
func (r *bankTransactionRepository) currencies(ctx context.Context, filter *types.TransactionFilter) ([]string, error) {
	stored, err := r.client.Reader(ctx).BankTransaction.Query().
		Where(r.gridPredicates(ctx, filter)...).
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

// UnclassifiedFiles lists the statement files with PENDING lines not classified yet.
func (r *bankTransactionRepository) UnclassifiedFiles(ctx context.Context) (_ []string, err error) {
	span := StartRepositorySpan(ctx, "bank_transaction", "list_unclassified_statement_files", map[string]interface{}{})
	defer func() { endRepositorySpan(span, err) }()
	files, err := r.client.Reader(ctx).BankTransaction.Query().
		Where(
			banktransaction.TenantID(types.GetTenantID(ctx)),
			banktransaction.EnvironmentID(types.GetEnvironmentID(ctx)),
			banktransaction.Status(string(types.StatusPublished)),
			banktransaction.ReconciliationStatusEQ(types.BankTransactionStatusPending),
			banktransaction.ClassificationIsNil(),
			banktransaction.FileSha256NotNil(),
		).
		Unique(true).
		Select(banktransaction.FieldFileSha256).
		Strings(ctx)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to list unclassified statement files").Mark(ierr.ErrDatabase)
	}
	return files, nil
}

// gridPredicates are the grid's filters, shared by the list and the summary; the view is left out.
func (r *bankTransactionRepository) gridPredicates(ctx context.Context, filter *types.TransactionFilter) []predicate.BankTransaction {
	predicates := []predicate.BankTransaction{
		banktransaction.TenantID(types.GetTenantID(ctx)),
		banktransaction.EnvironmentID(types.GetEnvironmentID(ctx)),
		banktransaction.Status(string(types.StatusPublished)),
	}
	if filter.ReconciliationStatus != "" {
		predicates = append(predicates, banktransaction.ReconciliationStatusEQ(filter.ReconciliationStatus))
	}
	if filter.CustomerID != "" {
		// A line's customer is the person's choice, else the suggestion.
		predicates = append(predicates, banktransaction.Or(
			banktransaction.CustomerID(filter.CustomerID),
			banktransaction.And(banktransaction.CustomerIDIsNil(), banktransaction.SuggestedCustomerID(filter.CustomerID)),
		))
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
		predicates = append(predicates, searchPredicate(search, filter))
	}
	return predicates
}

// searchPredicate matches a line by its payer or narration, its id, its amount however written, its customer, the
// invoices it is suggested for or applied to, the invoice numbers among its candidates, or its statement transaction
// id. The service resolves the customers and invoices named like the search through their own repositories.
func searchPredicate(search string, filter *types.TransactionFilter) predicate.BankTransaction {
	conditions := []predicate.BankTransaction{
		banktransaction.PayerNameContainsFold(search),
		banktransaction.NarrationContainsFold(search),
		banktransaction.ID(search),
		candidateNumbered(search),
	}
	if len(filter.SearchCustomerIDs) > 0 {
		conditions = append(conditions, customerIn(filter.SearchCustomerIDs))
	}
	if len(filter.SearchInvoiceIDs) > 0 {
		conditions = append(conditions, paysInvoiceIn(filter.SearchInvoiceIDs))
	}
	if len(filter.SearchTransactionKeys) > 0 {
		conditions = append(conditions, banktransaction.TransactionKeyIn(filter.SearchTransactionKeys...))
	}
	if amount, ok := types.ParseSearchAmount(search); ok {
		conditions = append(conditions, amountPredicate(amount))
	}
	return banktransaction.Or(conditions...)
}

// amountPredicate is a searched amount: exact, or the whole number's range.
func amountPredicate(amount types.SearchAmount) predicate.BankTransaction {
	if amount.To == nil {
		return banktransaction.AmountEQ(amount.From)
	}
	return banktransaction.And(banktransaction.AmountGTE(amount.From), banktransaction.AmountLT(*amount.To))
}

// customerIn matches a line whose customer (chosen, else suggested) is one of customerIDs.
func customerIn(customerIDs []string) predicate.BankTransaction {
	return func(s *entsql.Selector) {
		s.Where(entsql.P(func(b *entsql.Builder) {
			b.WriteString("COALESCE(" + s.C(banktransaction.FieldCustomerID) + ", " + s.C(banktransaction.FieldSuggestedCustomerID) + ")").
				WriteString(" = ANY(").Arg(pq.Array(customerIDs)).WriteString(")")
		}))
	}
}

// paysInvoiceIn matches a line whose split or suggested split pays one of invoiceIDs.
func paysInvoiceIn(invoiceIDs []string) predicate.BankTransaction {
	return func(s *entsql.Selector) {
		s.Where(entsql.P(func(b *entsql.Builder) {
			b.WriteString("EXISTS (SELECT 1 FROM jsonb_array_elements(COALESCE(" + s.C(banktransaction.FieldSplit) + " -> 'lines', '[]'::jsonb)").
				WriteString(" || COALESCE(" + s.C(banktransaction.FieldSuggestedSplit) + " -> 'lines', '[]'::jsonb)) l").
				WriteString(" WHERE l ->> 'invoice_id' = ANY(").Arg(pq.Array(invoiceIDs)).WriteString("))")
		}))
	}
}

// candidateNumbered matches a line whose candidates name an invoice numbered like search.
func candidateNumbered(search string) predicate.BankTransaction {
	return func(s *entsql.Selector) {
		s.Where(entsql.P(func(b *entsql.Builder) {
			b.WriteString("EXISTS (SELECT 1 FROM jsonb_array_elements(COALESCE(" + s.C(banktransaction.FieldMatchEvidence) + " -> 'candidates', '[]'::jsonb)) c").
				WriteString(" WHERE c ->> 'invoice_number' ILIKE ").Arg("%" + escapeLike(search) + "%").
				WriteString(")")
		}))
	}
}

// autoAppliedEvidence is a line auto-apply confirmed, as its evidence records.
func autoAppliedEvidence() predicate.BankTransaction {
	return func(s *entsql.Selector) {
		s.Where(entsql.ExprP("COALESCE(" + s.C(banktransaction.FieldMatchEvidence) + " ->> 'auto_applied', '') = 'true'"))
	}
}

// viewPredicate is a tab: needs review is every pending line except one still being classified, matched the confirmed
// lines, excluded the ignored and duplicate ones. All has none.
func viewPredicate(view types.PaymentView, processingFiles []string) predicate.BankTransaction {
	switch view {
	case types.PaymentViewNeedsReview:
		pending := banktransaction.ReconciliationStatusEQ(types.BankTransactionStatusPending)
		if len(processingFiles) == 0 {
			return pending
		}
		processing := banktransaction.And(
			banktransaction.FileSha256NotNil(),
			banktransaction.FileSha256In(processingFiles...),
			banktransaction.ClassificationIsNil(),
		)
		return banktransaction.And(pending, banktransaction.Not(processing))
	case types.PaymentViewMatched:
		return banktransaction.ReconciliationStatusEQ(types.BankTransactionStatusConfirmed)
	case types.PaymentViewExcluded:
		return banktransaction.ReconciliationStatusIn(types.BankTransactionStatusIgnored, types.BankTransactionStatusDuplicate)
	default:
		return nil
	}
}

// gridOrder sorts by the requested column, else newest money first, with the id breaking ties.
func gridOrder(filter *types.TransactionFilter) []banktransaction.OrderOption {
	column, desc := banktransaction.FieldValueDate, true
	if filter.QueryFilter != nil && filter.Sort != nil {
		if c, ok := gridSortColumns[*filter.Sort]; ok {
			column = c
			desc = !strings.EqualFold(lo.FromPtr(filter.Order), "asc")
		}
	}
	if desc {
		return []banktransaction.OrderOption{ent.Desc(column), ent.Desc(banktransaction.FieldID)}
	}
	return []banktransaction.OrderOption{ent.Asc(column), ent.Asc(banktransaction.FieldID)}
}

var gridSortColumns = map[string]string{"received_at": banktransaction.FieldValueDate, "amount": banktransaction.FieldAmount}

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
// decided counts as done for both stages; the customer stage is done once the evidence carries customer_signals, the
// invoice stage once the line is classified.
func (r *bankTransactionRepository) ImportProgress(ctx context.Context, fileSHA256 string) (_ *domainBankTransaction.ImportProgress, err error) {
	span := StartRepositorySpan(ctx, "bank_transaction", "get_import_progress", map[string]interface{}{"file_sha256": fileSHA256})
	defer func() { endRepositorySpan(span, err) }()
	const from = ` FROM bank_transactions b WHERE b.tenant_id = $1 AND b.environment_id = $2 AND b.status = 'published' AND b.file_sha256 = $3`
	const decided = `b.reconciliation_status <> 'PENDING'`
	// aiRetryable is a line Resume asks the AI about again: classified, pending, no person's choice, a retryable AI status.
	const aiRetryable = `b.reconciliation_status = 'PENDING' AND b.classified_at IS NOT NULL AND b.customer_id IS NULL` +
		` AND (b.split IS NULL OR b.split = 'null'::jsonb) AND b.match_evidence ->> 'ai_status' IN ('FAILED','TIMED_OUT','SKIPPED_BUDGET')`
	args := []interface{}{types.GetTenantID(ctx), types.GetEnvironmentID(ctx), fileSHA256}
	client := r.client.Reader(ctx)

	progress := &domainBankTransaction.ImportProgress{FileSHA256: fileSHA256, Classifications: map[types.MatchClassification]int{}, AIStatuses: map[types.AIStatus]int{}}
	var fileName *string
	var startedAt *time.Time
	totals, err := client.QueryContext(ctx, `SELECT count(*),`+
		` count(*) FILTER (WHERE `+decided+` OR jsonb_typeof(b.match_evidence -> 'customer_signals') = 'array'),`+
		` count(*) FILTER (WHERE `+decided+` OR b.classified_at IS NOT NULL),`+
		` count(*) FILTER (WHERE `+aiRetryable+`),`+
		` (array_agg(b.file_name ORDER BY b.created_at, b.id))[1], min(b.created_at)`+from, args...)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to read the import's progress").Mark(ierr.ErrDatabase)
	}
	if err := scanOne(totals, &progress.Total, &progress.Identified, &progress.Matched, &progress.AIRetryable, &fileName, &startedAt); err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to read the import's progress").Mark(ierr.ErrDatabase)
	}
	progress.FileName, progress.CreatedAt = lo.FromPtr(fileName), lo.FromPtr(startedAt)
	if progress.Total == 0 {
		return progress, nil
	}

	rows, err := client.QueryContext(ctx, `SELECT COALESCE(b.classification, ''), COALESCE(b.match_evidence ->> 'ai_status', ''), count(*)`+from+
		` AND NOT (`+decided+`) GROUP BY 1, 2`, args...)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to read the import's progress").Mark(ierr.ErrDatabase)
	}
	defer rows.Close() // #nosec G104 -- deferred close
	for rows.Next() {
		var classification, status string
		var count int
		if err := rows.Scan(&classification, &status, &count); err != nil {
			return nil, ierr.WithError(err).WithHint("Failed to read the import's progress").Mark(ierr.ErrDatabase)
		}
		if classification != "" {
			progress.Classifications[types.MatchClassification(classification)] += count
		}
		if status != "" {
			progress.AIStatuses[types.AIStatus(status)] += count
		}
	}
	if err := rows.Err(); err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to read the import's progress").Mark(ierr.ErrDatabase)
	}
	return progress, nil
}

// ListImports groups the environment's bank lines by statement file, newest first import first.
func (r *bankTransactionRepository) ListImports(ctx context.Context, filter *types.QueryFilter) (_ []*domainBankTransaction.StatementFile, _ int, err error) {
	span := StartRepositorySpan(ctx, "bank_transaction", "list_statement_files", map[string]interface{}{})
	defer func() { endRepositorySpan(span, err) }()
	const from = ` FROM bank_transactions b WHERE b.tenant_id = $1 AND b.environment_id = $2 AND b.status = 'published' AND b.file_sha256 IS NOT NULL`
	args := []interface{}{types.GetTenantID(ctx), types.GetEnvironmentID(ctx)}
	client := r.client.Reader(ctx)

	var total int
	countRows, err := client.QueryContext(ctx, `SELECT count(DISTINCT b.file_sha256)`+from, args...)
	if err != nil {
		return nil, 0, ierr.WithError(err).WithHint("Failed to count statement files").Mark(ierr.ErrDatabase)
	}
	if err := scanOne(countRows, &total); err != nil {
		return nil, 0, ierr.WithError(err).WithHint("Failed to count statement files").Mark(ierr.ErrDatabase)
	}

	query := `SELECT b.file_sha256, COALESCE((array_agg(b.file_name ORDER BY b.created_at, b.id))[1], ''), min(b.created_at), count(*),` +
		` count(*) FILTER (WHERE b.reconciliation_status = 'PENDING'),` +
		` array_agg(DISTINCT lower(b.currency) ORDER BY lower(b.currency))` + from +
		` GROUP BY b.file_sha256 ORDER BY min(b.created_at) DESC, b.file_sha256`
	if !filter.IsUnlimited() {
		query += fmt.Sprintf(" LIMIT %d OFFSET %d", filter.GetLimit(), filter.GetOffset())
	}
	rows, err := client.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, ierr.WithError(err).WithHint("Failed to list statement files").Mark(ierr.ErrDatabase)
	}
	defer rows.Close() // #nosec G104 -- deferred close

	var files []*domainBankTransaction.StatementFile
	for rows.Next() {
		file := &domainBankTransaction.StatementFile{}
		if err := rows.Scan(&file.ContentSHA256, &file.FileName, &file.FirstImportedAt, &file.Lines, &file.Pending, pq.Array(&file.Currencies)); err != nil {
			return nil, 0, ierr.WithError(err).WithHint("Failed to list statement files").Mark(ierr.ErrDatabase)
		}
		files = append(files, file)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, ierr.WithError(err).WithHint("Failed to list statement files").Mark(ierr.ErrDatabase)
	}
	return files, total, nil
}

// scanOne scans a single-row result and closes it, so its connection is free before the caller's next query.
func scanOne(rows *sql.Rows, dest ...any) error {
	defer rows.Close() // #nosec G104 -- read-only rows
	if rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return err
		}
	}
	return rows.Err()
}
