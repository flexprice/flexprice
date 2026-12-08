package ent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/customeralias"
	"github.com/flexprice/flexprice/ent/predicate"
	entSchema "github.com/flexprice/flexprice/ent/schema"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/paymentmatching"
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

type customerAliasRepository struct {
	client postgres.IClient
	log    *logger.Logger
}

// aliasLookupChunk is how many alias values one lookup query binds.
const aliasLookupChunk = 10000

func NewCustomerAliasRepository(client postgres.IClient, log *logger.Logger) paymentmatching.CustomerAliasRepository {
	return &customerAliasRepository{client: client, log: log}
}

func (r *customerAliasRepository) Create(ctx context.Context, a *paymentmatching.CustomerAlias) error {
	client := r.client.Writer(ctx)
	same := []predicate.CustomerAlias{
		customeralias.TenantID(types.GetTenantID(ctx)),
		customeralias.EnvironmentID(types.GetEnvironmentID(ctx)),
		customeralias.Status(string(types.StatusPublished)),
		customeralias.Kind(a.Kind),
		customeralias.ValueNormalized(a.ValueNormalized),
	}
	if _, err := client.CustomerAlias.Update().
		Where(append(same, customeralias.CustomerIDNEQ(a.CustomerID))...).
		SetStatus(string(types.StatusDeleted)).
		SetUpdatedAt(a.UpdatedAt).
		SetUpdatedBy(a.UpdatedBy).
		Save(ctx); err != nil {
		return ierr.WithError(err).WithHint("Failed to replace the customer alias").Mark(ierr.ErrDatabase)
	}
	exists, err := client.CustomerAlias.Query().Where(same...).Exist(ctx)
	if err != nil {
		return ierr.WithError(err).WithHint("Failed to read customer aliases").Mark(ierr.ErrDatabase)
	}
	if exists {
		return nil
	}

	_, err = client.CustomerAlias.Create().
		SetID(a.ID).
		SetTenantID(types.GetTenantID(ctx)).
		SetEnvironmentID(types.GetEnvironmentID(ctx)).
		SetStatus(string(types.StatusPublished)).
		SetCreatedAt(a.CreatedAt).
		SetUpdatedAt(a.UpdatedAt).
		SetCreatedBy(a.CreatedBy).
		SetUpdatedBy(a.UpdatedBy).
		SetCustomerID(a.CustomerID).
		SetKind(a.Kind).
		SetValueNormalized(a.ValueNormalized).
		SetNillableSourceType(a.SourceType).
		SetNillableSourceID(a.SourceID).
		Save(ctx)
	var pqErr *pq.Error
	if err != nil && ent.IsConstraintError(err) && errors.As(err, &pqErr) && pqErr.Constraint == entSchema.Idx_customer_alias_tenant_env_kind_value {
		return nil
	}
	if err != nil {
		return ierr.WithError(err).WithHint("Failed to save the customer alias").Mark(ierr.ErrDatabase)
	}
	return nil
}

func (r *customerAliasRepository) Find(ctx context.Context, kind types.CustomerAliasKind, values []string) (map[string]string, error) {
	result := map[string]string{}
	// Chunked: one IN per query stays far below Postgres's 65,535 bind parameters however many payers a run has.
	for _, chunk := range lo.Chunk(values, aliasLookupChunk) {
		rows, err := r.client.Reader(ctx).CustomerAlias.Query().
			Where(
				customeralias.TenantID(types.GetTenantID(ctx)),
				customeralias.EnvironmentID(types.GetEnvironmentID(ctx)),
				customeralias.Status(string(types.StatusPublished)),
				customeralias.Kind(kind),
				customeralias.ValueNormalizedIn(chunk...),
			).
			All(ctx)
		if err != nil {
			return nil, ierr.WithError(err).WithHint("Failed to read customer aliases").Mark(ierr.ErrDatabase)
		}
		for _, row := range rows {
			result[row.ValueNormalized] = row.CustomerID
		}
	}
	return result, nil
}

func (r *customerAliasRepository) Get(ctx context.Context, id string) (*paymentmatching.CustomerAlias, error) {
	row, err := r.client.Reader(ctx).CustomerAlias.Query().
		Where(
			customeralias.ID(id),
			customeralias.TenantID(types.GetTenantID(ctx)),
			customeralias.EnvironmentID(types.GetEnvironmentID(ctx)),
			customeralias.Status(string(types.StatusPublished)),
		).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).WithHint("Customer alias not found").Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).WithHint("Failed to read the customer alias").Mark(ierr.ErrDatabase)
	}
	return paymentmatching.CustomerAliasFromEnt(row), nil
}

func (r *customerAliasRepository) List(ctx context.Context, customerID string, limit, offset int) ([]*paymentmatching.CustomerAlias, int, error) {
	query := r.client.Reader(ctx).CustomerAlias.Query().
		Where(
			customeralias.TenantID(types.GetTenantID(ctx)),
			customeralias.EnvironmentID(types.GetEnvironmentID(ctx)),
			customeralias.Status(string(types.StatusPublished)),
		)
	if customerID != "" {
		query = query.Where(customeralias.CustomerID(customerID))
	}
	total, err := query.Clone().Count(ctx)
	if err != nil {
		return nil, 0, ierr.WithError(err).WithHint("Failed to count customer aliases").Mark(ierr.ErrDatabase)
	}
	rows, err := query.Order(ent.Desc(customeralias.FieldCreatedAt), ent.Desc(customeralias.FieldID)).Limit(limit).Offset(offset).All(ctx)
	if err != nil {
		return nil, 0, ierr.WithError(err).WithHint("Failed to list customer aliases").Mark(ierr.ErrDatabase)
	}
	result := make([]*paymentmatching.CustomerAlias, 0, len(rows))
	for _, row := range rows {
		result = append(result, paymentmatching.CustomerAliasFromEnt(row))
	}
	return result, total, nil
}

func (r *customerAliasRepository) Delete(ctx context.Context, id string) error {
	_, err := r.client.Writer(ctx).CustomerAlias.UpdateOneID(id).
		Where(
			customeralias.TenantID(types.GetTenantID(ctx)),
			customeralias.EnvironmentID(types.GetEnvironmentID(ctx)),
			customeralias.Status(string(types.StatusPublished)),
		).
		SetStatus(string(types.StatusDeleted)).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx)).
		Save(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return ierr.WithError(err).WithHint("Customer alias not found").Mark(ierr.ErrNotFound)
		}
		return ierr.WithError(err).WithHint("Failed to delete the customer alias").Mark(ierr.ErrDatabase)
	}
	return nil
}

func (r *customerAliasRepository) DeactivateLearned(ctx context.Context, bankTransactionID, customerID string) error {
	ids, err := r.client.Writer(ctx).CustomerAlias.Query().
		Where(
			customeralias.TenantID(types.GetTenantID(ctx)),
			customeralias.EnvironmentID(types.GetEnvironmentID(ctx)),
			customeralias.Status(string(types.StatusPublished)),
			customeralias.SourceTypeEQ(types.CustomerAliasSourceBankTransaction),
			customeralias.SourceID(bankTransactionID),
			customeralias.CustomerID(customerID),
		).
		IDs(ctx)
	if err != nil {
		return ierr.WithError(err).WithHint("Failed to read customer aliases").Mark(ierr.ErrDatabase)
	}
	for _, id := range ids {
		if err := r.Delete(ctx, id); err != nil && !ierr.IsNotFound(err) {
			return err
		}
	}
	return nil
}

type transactionRepository struct {
	client postgres.IClient
	log    *logger.Logger
}

func NewTransactionRepository(client postgres.IClient, log *logger.Logger) paymentmatching.TransactionRepository {
	return &transactionRepository{client: client, log: log}
}

// txRows is the transactions surface as one row set: every bank statement line, and every invoice payment no bank
// line wrote (gateway, checkout or recorded), with what the tabs, filters and summary read. $1 and $2 are the tenant
// and environment.
const txRows = `(SELECT 'bank_transaction' AS kind, b.id, b.amount, lower(b.currency) AS currency, b.value_date AS received_at,
    b.reconciliation_status AS state, b.classification, b.file_sha256, COALESCE(b.customer_id, b.suggested_customer_id) AS customer_id,
    b.payer_name, b.narration, COALESCE(b.match_evidence ->> 'auto_applied', '') = 'true' AS auto_applied
  FROM bank_transactions b
  WHERE b.tenant_id = $1 AND b.environment_id = $2 AND b.status = 'published'
UNION ALL
SELECT 'payment', p.id, p.amount, lower(p.currency), COALESCE(p.succeeded_at, p.created_at),
    p.payment_status, NULL, NULL, i.customer_id,
    NULL, NULL, false
  FROM payments p
  LEFT JOIN invoices i ON i.id = p.destination_id AND i.tenant_id = p.tenant_id AND i.environment_id = p.environment_id
  WHERE p.tenant_id = $1 AND p.environment_id = $2 AND p.status = 'published' AND p.bank_transaction_id IS NULL
    AND p.destination_type = 'INVOICE') t`

const (
	txBank        = `t.kind = 'bank_transaction'`
	txPayment     = `t.kind = 'payment'`
	txNeedsReview = `(` + txBank + ` AND t.state = 'PENDING')`
	txMatched     = `((` + txBank + ` AND t.state = 'CONFIRMED') OR (` + txPayment + ` AND t.state IN ('SUCCEEDED','OVERPAID','PARTIALLY_REFUNDED')))`
	txExcluded    = `(` + txBank + ` AND t.state IN ('IGNORED','DUPLICATE'))`
	// txCustomerPayment are the bank lines an auto-match rate counts: not excluded and not NOT_CUSTOMER_PAYMENT.
	txCustomerPayment = `(` + txBank + ` AND t.state NOT IN ('IGNORED','DUPLICATE') AND t.classification IS DISTINCT FROM 'NOT_CUSTOMER_PAYMENT')`
	txAutoApplied     = `(` + txCustomerPayment + ` AND t.state = 'CONFIRMED' AND t.auto_applied)`
	txByPerson        = `(` + txCustomerPayment + ` AND t.state = 'CONFIRMED' AND NOT t.auto_applied)`
	txPendingPayment  = `(` + txCustomerPayment + ` AND t.state = 'PENDING')`
)

// txQuery builds the WHERE shared by the list and the summary; the view is left out for the summary.
type txQuery struct {
	where []string
	args  []interface{}
	// processingFiles are the statement files still being classified; notProcessing is their condition, bound on
	// first use so a query that does not need it has no unused parameter.
	processingFiles []string
	notProcessing   string
}

func newTxQuery(ctx context.Context, filter *types.TransactionFilter) *txQuery {
	q := &txQuery{processingFiles: filter.ProcessingFiles}
	q.arg(types.GetTenantID(ctx))
	q.arg(types.GetEnvironmentID(ctx))
	q.where = append(q.where, "TRUE")

	if filter.Kind != "" {
		q.where = append(q.where, "t.kind = "+q.arg(string(filter.Kind)))
	}
	if filter.ReconciliationStatus != "" {
		q.where = append(q.where, txBank+" AND t.state = "+q.arg(string(filter.ReconciliationStatus)))
	}
	if filter.CustomerID != "" {
		q.where = append(q.where, "t.customer_id = "+q.arg(filter.CustomerID))
	}
	if filter.Currency != "" {
		q.where = append(q.where, "t.currency = "+q.arg(strings.ToLower(filter.Currency)))
	}
	if len(filter.FileSHA256) > 0 {
		q.where = append(q.where, "t.file_sha256 = ANY("+q.arg(pq.Array(filter.FileSHA256))+")")
	}
	if len(filter.Classifications) > 0 {
		values := lo.Map(filter.Classifications, func(c types.MatchClassification, _ int) string { return string(c) })
		q.where = append(q.where, "t.classification = ANY("+q.arg(pq.Array(values))+")")
	}
	if filter.ReceivedFrom != nil {
		q.where = append(q.where, "t.received_at >= "+q.arg(*filter.ReceivedFrom))
	}
	if filter.ReceivedTo != nil {
		q.where = append(q.where, "t.received_at < "+q.arg(*filter.ReceivedTo))
	}
	if search := strings.TrimSpace(filter.Q); search != "" {
		q.where = append(q.where, q.searchCondition(search, filter.SearchTransactionKeys))
	}
	return q
}

// searchCondition matches a row by its payer or narration, its id, its amount however written, its customer's name,
// the invoice numbers it is suggested for, applied to or paid, its statement transaction id, or a payment's gateway
// reference. Each lookup outside the row runs once per query against the environment's rows, not once per row.
func (q *txQuery) searchCondition(search string, transactionKeys []string) string {
	like := q.arg("%" + escapeLike(search) + "%")
	invoices := `(SELECT i.id FROM invoices i WHERE i.tenant_id = $1 AND i.environment_id = $2 AND i.status = 'published'
		AND i.invoice_number ILIKE ` + like + `)`
	conditions := []string{
		"t.payer_name ILIKE " + like,
		"t.narration ILIKE " + like,
		"t.id = " + q.arg(search),
		`t.customer_id IN (SELECT c.id FROM customers c WHERE c.tenant_id = $1 AND c.environment_id = $2
			AND c.status = ANY(` + q.arg(pq.Array(types.ReadableCustomerStatuses())) + `) AND c.name ILIKE ` + like + `)`,
		// A line's invoices are in its split, its suggested split, or (with no split) its candidates.
		`t.id IN (SELECT b.id FROM bank_transactions b, jsonb_array_elements(COALESCE(b.split -> 'lines', '[]'::jsonb)
			|| COALESCE(b.suggested_split -> 'lines', '[]'::jsonb)) l WHERE b.tenant_id = $1 AND b.environment_id = $2
			AND b.status = 'published' AND l ->> 'invoice_id' IN ` + invoices + `)`,
		`t.id IN (SELECT b.id FROM bank_transactions b, jsonb_array_elements(COALESCE(b.match_evidence -> 'candidates', '[]'::jsonb)) c
			WHERE b.tenant_id = $1 AND b.environment_id = $2 AND b.status = 'published' AND c ->> 'invoice_number' ILIKE ` + like + `)`,
		`t.id IN (SELECT p.id FROM payments p WHERE p.tenant_id = $1 AND p.environment_id = $2 AND p.status = 'published'
			AND (p.gateway_payment_id ILIKE ` + like + ` OR p.gateway_tracking_id ILIKE ` + like + ` OR p.destination_id IN ` + invoices + `))`,
	}
	if len(transactionKeys) > 0 {
		conditions = append(conditions, `t.id IN (SELECT b.id FROM bank_transactions b WHERE b.tenant_id = $1 AND b.environment_id = $2
			AND b.transaction_key = ANY(`+q.arg(pq.Array(transactionKeys))+`))`)
	}
	if amount, ok := searchAmount(search); ok {
		conditions = append(conditions, "t.amount = "+q.arg(amount))
	}
	return "(" + strings.Join(conditions, " OR ") + ")"
}

// searchAmount reads q as an amount written with a currency symbol or code, spaces and grouping commas (western or
// Indian): "₹50,685.60", "50,00,000", "INR 1 200".
func searchAmount(search string) (decimal.Decimal, bool) {
	cleaned := currencyCode.ReplaceAllString(strings.TrimSpace(search), "")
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

// currencyCode is a three-letter currency code written before or after an amount.
var currencyCode = regexp.MustCompile(`(?i)^[a-z]{3}\s*|\s*[a-z]{3}$`)

func (q *txQuery) arg(v interface{}) string {
	q.args = append(q.args, v)
	return fmt.Sprintf("$%d", len(q.args))
}

// needsReview is every pending bank line, except one still being classified.
func (q *txQuery) needsReview() string {
	return `(` + txNeedsReview + ` AND ` + q.notProcessingCondition() + `)`
}

// notProcessingCondition is false for a line whose file is still being classified and that has no classification yet.
func (q *txQuery) notProcessingCondition() string {
	if len(q.processingFiles) == 0 {
		return "TRUE"
	}
	if q.notProcessing == "" {
		q.notProcessing = `NOT (` + txBank + ` AND COALESCE(t.file_sha256, '') = ANY(` + q.arg(pq.Array(q.processingFiles)) +
			`) AND t.classification IS NULL AND t.state = 'PENDING')`
	}
	return q.notProcessing
}

func (q *txQuery) viewCondition(view types.PaymentView) string {
	switch view {
	case types.PaymentViewNeedsReview:
		return q.needsReview()
	case types.PaymentViewMatched:
		return txMatched
	case types.PaymentViewExcluded:
		return txExcluded
	default:
		return "TRUE"
	}
}

func (q *txQuery) whereSQL() string {
	return " WHERE " + strings.Join(q.where, " AND ")
}

var txSortColumns = map[string]string{"received_at": "t.received_at", "amount": "t.amount"}

// orderBy sorts by the requested column, else newest money first.
func (q *txQuery) orderBy(filter *types.TransactionFilter) string {
	column := "t.received_at"
	direction := "DESC"
	if filter.QueryFilter != nil && filter.Sort != nil {
		if c, ok := txSortColumns[*filter.Sort]; ok {
			column = c
			direction = lo.Ternary(strings.EqualFold(lo.FromPtr(filter.Order), "asc"), "ASC", "DESC")
		}
	}
	return column + " " + direction + ", t.id " + direction
}

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

func (r *transactionRepository) List(ctx context.Context, filter *types.TransactionFilter) (*paymentmatching.TransactionPage, error) {
	q := newTxQuery(ctx, filter)
	q.where = append(q.where, q.viewCondition(filter.View))
	client := r.client.Reader(ctx)
	page := &paymentmatching.TransactionPage{}

	countRows, err := client.QueryContext(ctx, "SELECT count(*) FROM "+txRows+q.whereSQL(), q.args...)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to count transactions").Mark(ierr.ErrDatabase)
	}
	if err := scanOne(countRows, &page.Total); err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to count transactions").Mark(ierr.ErrDatabase)
	}

	sql := "SELECT t.kind, t.id FROM " + txRows + q.whereSQL() + " ORDER BY " + q.orderBy(filter)
	args := q.args
	if filter.QueryFilter != nil && !filter.IsUnlimited() {
		sql += fmt.Sprintf(" LIMIT %d OFFSET %d", filter.GetLimit(), filter.GetOffset())
	}
	rows, err := client.QueryContext(ctx, sql, args...)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to list transactions").Mark(ierr.ErrDatabase)
	}
	defer rows.Close() // #nosec G104 -- deferred close
	for rows.Next() {
		var ref paymentmatching.TransactionRef
		var kind string
		if err := rows.Scan(&kind, &ref.ID); err != nil {
			return nil, ierr.WithError(err).WithHint("Failed to list transactions").Mark(ierr.ErrDatabase)
		}
		ref.Kind = types.TransactionKind(kind)
		page.Items = append(page.Items, ref)
	}
	if err := rows.Err(); err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to list transactions").Mark(ierr.ErrDatabase)
	}
	return page, nil
}

// Summary counts every tab under the filter (whatever its view) and sums amounts per currency.
func (r *transactionRepository) Summary(ctx context.Context, filter *types.TransactionFilter) (*paymentmatching.TransactionSummary, error) {
	q := newTxQuery(ctx, filter)
	sql := `SELECT t.currency,
  count(*),
  count(*) FILTER (WHERE ` + q.needsReview() + `),
  count(*) FILTER (WHERE ` + txMatched + `),
  count(*) FILTER (WHERE ` + txExcluded + `),
  COALESCE(sum(t.amount) FILTER (WHERE ` + q.needsReview() + `), 0),
  COALESCE(sum(t.amount) FILTER (WHERE ` + txBank + ` AND t.state = 'PENDING'), 0),
  COALESCE(sum(t.amount) FILTER (WHERE ` + txMatched + `), 0),
  count(*) FILTER (WHERE ` + txAutoApplied + `), COALESCE(sum(t.amount) FILTER (WHERE ` + txAutoApplied + `), 0),
  count(*) FILTER (WHERE ` + txByPerson + `), COALESCE(sum(t.amount) FILTER (WHERE ` + txByPerson + `), 0),
  count(*) FILTER (WHERE ` + txPendingPayment + `), COALESCE(sum(t.amount) FILTER (WHERE ` + txPendingPayment + `), 0),
  count(*) FILTER (WHERE ` + txCustomerPayment + `), COALESCE(sum(t.amount) FILTER (WHERE ` + txCustomerPayment + `), 0)
FROM ` + txRows + q.whereSQL() + ` GROUP BY 1`

	rows, err := r.client.Reader(ctx).QueryContext(ctx, sql, q.args...)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to summarize transactions").Mark(ierr.ErrDatabase)
	}
	defer rows.Close() // #nosec G104 -- deferred close

	summary := &paymentmatching.TransactionSummary{
		Counts:            map[types.PaymentView]int{},
		NeedsReviewAmount: map[string]decimal.Decimal{},
		UnmatchedCash:     map[string]decimal.Decimal{},
		MatchedInRange:    map[string]decimal.Decimal{},
		AutoMatch:         map[string]*paymentmatching.AutoMatch{},
	}
	for rows.Next() {
		var currency string
		var all, review, matched, excluded int
		var reviewAmount, unmatchedCash, matchedAmount decimal.Decimal
		auto := &paymentmatching.AutoMatch{}
		if err := rows.Scan(&currency, &all, &review, &matched, &excluded, &reviewAmount, &unmatchedCash, &matchedAmount,
			&auto.AutoApplied.Count, &auto.AutoApplied.Amount, &auto.ConfirmedByPerson.Count, &auto.ConfirmedByPerson.Amount,
			&auto.Pending.Count, &auto.Pending.Amount, &auto.CustomerPayments.Count, &auto.CustomerPayments.Amount); err != nil {
			return nil, ierr.WithError(err).WithHint("Failed to summarize transactions").Mark(ierr.ErrDatabase)
		}
		summary.Counts[types.PaymentViewAll] += all
		summary.Counts[types.PaymentViewNeedsReview] += review
		summary.Counts[types.PaymentViewMatched] += matched
		summary.Counts[types.PaymentViewExcluded] += excluded
		summary.NeedsReviewAmount[currency] = reviewAmount
		summary.UnmatchedCash[currency] = unmatchedCash
		summary.MatchedInRange[currency] = matchedAmount
		summary.AutoMatch[currency] = auto
	}
	if err := rows.Err(); err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to summarize transactions").Mark(ierr.ErrDatabase)
	}
	if summary.AvailableCurrencies, err = r.currencies(ctx, filter.WithoutCurrency()); err != nil {
		return nil, err
	}
	return summary, nil
}

// currencies lists the distinct currencies of the transactions under the filter, sorted.
func (r *transactionRepository) currencies(ctx context.Context, filter *types.TransactionFilter) ([]string, error) {
	q := newTxQuery(ctx, filter)
	rows, err := r.client.Reader(ctx).QueryContext(ctx, "SELECT DISTINCT t.currency FROM "+txRows+q.whereSQL()+" ORDER BY 1", q.args...)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to list transaction currencies").Mark(ierr.ErrDatabase)
	}
	defer rows.Close() // #nosec G104 -- deferred close

	currencies := []string{}
	for rows.Next() {
		var currency string
		if err := rows.Scan(&currency); err != nil {
			return nil, ierr.WithError(err).WithHint("Failed to list transaction currencies").Mark(ierr.ErrDatabase)
		}
		currencies = append(currencies, currency)
	}
	if err := rows.Err(); err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to list transaction currencies").Mark(ierr.ErrDatabase)
	}
	return currencies, nil
}

// ImportProgress counts how far the classification of one statement file's lines got. A line a person already
// decided counts as done for both stages; the customer stage is done once the evidence carries customer_signals, the
// invoice stage once the line is classified.
func (r *transactionRepository) ImportProgress(ctx context.Context, fileSHA256 string) (*paymentmatching.ImportProgress, error) {
	const from = ` FROM bank_transactions b WHERE b.tenant_id = $1 AND b.environment_id = $2 AND b.status = 'published' AND b.file_sha256 = $3`
	const decided = `b.reconciliation_status <> 'PENDING'`
	// aiRetryable is a line Resume asks the AI about again: classified, pending, no person's choice, a retryable AI status.
	const aiRetryable = `b.reconciliation_status = 'PENDING' AND b.classified_at IS NOT NULL AND b.customer_id IS NULL` +
		` AND (b.split IS NULL OR b.split = 'null'::jsonb) AND b.match_evidence ->> 'ai_status' IN ('FAILED','TIMED_OUT','SKIPPED_BUDGET')`
	args := []interface{}{types.GetTenantID(ctx), types.GetEnvironmentID(ctx), fileSHA256}
	client := r.client.Reader(ctx)

	progress := &paymentmatching.ImportProgress{FileSHA256: fileSHA256, Classifications: map[types.MatchClassification]int{}, AIStatuses: map[types.AIStatus]int{}}
	var fileName *string
	var startedAt *time.Time
	totals, err := client.QueryContext(ctx, `SELECT count(*), count(*) FILTER (WHERE `+decided+`),`+
		` count(*) FILTER (WHERE `+decided+` OR jsonb_typeof(b.match_evidence -> 'customer_signals') = 'array'),`+
		` count(*) FILTER (WHERE `+decided+` OR b.classified_at IS NOT NULL),`+
		` count(*) FILTER (WHERE `+aiRetryable+`),`+
		` (array_agg(b.file_name ORDER BY b.created_at, b.id))[1], min(b.created_at)`+from, args...)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to read the import's progress").Mark(ierr.ErrDatabase)
	}
	if err := scanOne(totals, &progress.Total, &progress.Decided, &progress.Identified, &progress.Matched, &progress.AIRetryable, &fileName, &startedAt); err != nil {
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
func (r *transactionRepository) ListImports(ctx context.Context, filter *types.QueryFilter) ([]*paymentmatching.StatementFile, int, error) {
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

	var files []*paymentmatching.StatementFile
	for rows.Next() {
		file := &paymentmatching.StatementFile{}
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
