package contract

import (
	"context"
	"errors"

	"github.com/flexprice/flexprice/internal/clock"

	"entgo.io/ent/dialect/sql"
	"github.com/lib/pq"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/ent"
	entContract "github.com/flexprice/flexprice/ent/contract"
	entContractAssociation "github.com/flexprice/flexprice/ent/contractassociation"
	entPOB "github.com/flexprice/flexprice/ent/performanceobligation"
	"github.com/flexprice/flexprice/ent/predicate"
	"github.com/flexprice/flexprice/ent/schema"
	entSubscriptionLineItem "github.com/flexprice/flexprice/ent/subscriptionlineitem"
	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/dsl"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	entRepo "github.com/flexprice/flexprice/internal/repository/ent"
	"github.com/flexprice/flexprice/internal/types"
)

type repository struct {
	client    postgres.IClient
	log       *logger.Logger
	queryOpts queryOptions
}

func NewRepository(client postgres.IClient, log *logger.Logger) Repository {
	return &repository{
		client:    client,
		log:       log,
		queryOpts: queryOptions{},
	}
}

func (r *repository) Create(ctx context.Context, c *domainContract.Contract) error {
	span := entRepo.StartRepositorySpan(ctx, "contract", "create", map[string]interface{}{
		"contract_id": c.ID(),
	})
	defer entRepo.FinishSpan(span)

	create := r.client.Writer(ctx).Contract.Create().
		SetID(c.ID()).
		SetTenantID(types.GetTenantID(ctx)).
		SetEnvironmentID(types.GetEnvironmentID(ctx)).
		SetStatus(string(c.Status())).
		SetNillableTermStart(c.TermStart()).
		SetNillableTermEnd(c.TermEnd()).
		SetNillableContractValue(c.ContractValue()).
		SetNillableEndedAt(c.EndedAt()).
		SetContractStatus(string(c.ContractStatus())).
		SetName(c.Name()).
		SetCreatedBy(types.GetUserID(ctx)).
		SetUpdatedBy(types.GetUserID(ctx)).
		SetCreatedAt(c.CreatedAt()).
		SetUpdatedAt(c.UpdatedAt())
	if c.CustomerID() != "" {
		create.SetCustomerID(c.CustomerID())
	}
	if c.Currency() != "" {
		create.SetCurrency(c.Currency())
	}
	if c.Document() != nil {
		create.SetDocument(c.Document())
	}
	if c.ExtractionStatus() != "" {
		create.SetExtractionStatus(string(c.ExtractionStatus()))
	}
	if len(c.Extraction()) > 0 {
		create.SetExtraction(types.NewContractJSON(c.Extraction()))
	}
	if c.ExtractionError() != "" {
		create.SetExtractionError(c.ExtractionError())
	}

	if _, err := create.Save(ctx); err != nil {
		entRepo.SetSpanError(span, err)
		return ierr.WithError(err).
			WithHint("Failed to create contract").
			Mark(ierr.ErrDatabase)
	}

	entRepo.SetSpanSuccess(span)
	return nil
}

func (r *repository) CreateAssociation(ctx context.Context, a *domainContract.Association) error {
	span := entRepo.StartRepositorySpan(ctx, "contract", "create_association", map[string]interface{}{
		"contract_id": a.ContractID(),
		"entity_type": a.EntityType(),
		"entity_id":   a.EntityID(),
	})
	defer entRepo.FinishSpan(span)

	_, err := r.client.Writer(ctx).ContractAssociation.Create().
		SetID(a.ID()).
		SetTenantID(types.GetTenantID(ctx)).
		SetEnvironmentID(types.GetEnvironmentID(ctx)).
		SetStatus(string(a.Status())).
		SetContractID(a.ContractID()).
		SetEntityType(string(a.EntityType())).
		SetEntityID(a.EntityID()).
		SetCreatedBy(types.GetUserID(ctx)).
		SetUpdatedBy(types.GetUserID(ctx)).
		SetCreatedAt(a.CreatedAt()).
		SetUpdatedAt(a.CreatedAt()).
		Save(ctx)
	if err != nil {
		entRepo.SetSpanError(span, err)
		var pqErr *pq.Error
		if ent.IsConstraintError(err) && errors.As(err, &pqErr) &&
			pqErr.Constraint == schema.ContractAssociationUniqueConstraint {
			return ierr.WithError(err).
				WithHint("Entity already belongs to a contract").
				WithReportableDetails(map[string]any{
					"entity_type": a.EntityType(),
					"entity_id":   a.EntityID(),
				}).
				Mark(ierr.ErrAlreadyExists)
		}
		return ierr.WithError(err).
			WithHint("Failed to link the contract").
			Mark(ierr.ErrDatabase)
	}

	entRepo.SetSpanSuccess(span)
	return nil
}

func (r *repository) GetByID(ctx context.Context, id string) (*domainContract.Contract, error) {
	span := entRepo.StartRepositorySpan(ctx, "contract", "get", map[string]interface{}{
		"contract_id": id,
	})
	defer entRepo.FinishSpan(span)

	c, err := r.client.Reader(ctx).Contract.Query().
		Where(
			entContract.ID(id),
			entContract.TenantID(types.GetTenantID(ctx)),
			entContract.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		Only(ctx)
	if err != nil {
		entRepo.SetSpanError(span, err)
		return nil, r.readError(err, "contract_id", id)
	}

	entRepo.SetSpanSuccess(span)
	return FromEnt(c), nil
}

func (r *repository) ListPriceIDs(ctx context.Context) ([]string, error) {
	span := entRepo.StartRepositorySpan(ctx, "contract", "list_price_ids", nil)
	defer entRepo.FinishSpan(span)

	tenantID, envID := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	inContract := func(s *sql.Selector) {
		association := sql.Table(entContractAssociation.Table)
		s.Where(sql.In(s.C(entSubscriptionLineItem.FieldSubscriptionID),
			sql.Select(association.C(entContractAssociation.FieldEntityID)).
				From(association).
				Where(sql.And(
					sql.EQ(association.C(entContractAssociation.FieldTenantID), tenantID),
					sql.EQ(association.C(entContractAssociation.FieldEnvironmentID), envID),
					sql.EQ(association.C(entContractAssociation.FieldEntityType), string(types.RevRecEntityTypeSubscription)),
					sql.EQ(association.C(entContractAssociation.FieldStatus), string(types.StatusPublished)),
				)),
		))
	}

	priceIDs, err := r.client.Reader(ctx).SubscriptionLineItem.Query().
		Where(
			entSubscriptionLineItem.TenantID(tenantID),
			entSubscriptionLineItem.EnvironmentID(envID),
			entSubscriptionLineItem.Status(string(types.StatusPublished)),
			inContract,
		).
		Unique(true).
		Select(entSubscriptionLineItem.FieldPriceID).
		Strings(ctx)
	if err != nil {
		entRepo.SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("Failed to list the prices used by contracts").Mark(ierr.ErrDatabase)
	}
	return priceIDs, nil
}

// GetBySubscriptionID returns the contract linked to the subscription by a published association, in any status.
func (r *repository) GetBySubscriptionID(ctx context.Context, subscriptionID string) (*domainContract.Contract, error) {
	span := entRepo.StartRepositorySpan(ctx, "contract", "get_by_subscription_id", map[string]interface{}{
		"subscription_id": subscriptionID,
	})
	defer entRepo.FinishSpan(span)

	a, err := r.client.Reader(ctx).ContractAssociation.Query().
		Where(
			entContractAssociation.TenantID(types.GetTenantID(ctx)),
			entContractAssociation.EnvironmentID(types.GetEnvironmentID(ctx)),
			entContractAssociation.EntityType(string(types.RevRecEntityTypeSubscription)),
			entContractAssociation.EntityID(subscriptionID),
			entContractAssociation.Status(string(types.StatusPublished)),
		).
		Only(ctx)
	if err != nil {
		entRepo.SetSpanError(span, err)
		return nil, r.readError(err, "subscription_id", subscriptionID)
	}

	entRepo.SetSpanSuccess(span)
	return r.GetByID(ctx, a.ContractID)
}

// ListAssociations returns the contract's published associations, oldest first.
func (r *repository) ListAssociations(ctx context.Context, contractID string) ([]*domainContract.Association, error) {
	span := entRepo.StartRepositorySpan(ctx, "contract", "list_associations", map[string]interface{}{
		"contract_id": contractID,
	})
	defer entRepo.FinishSpan(span)

	associations, err := r.client.Reader(ctx).ContractAssociation.Query().
		Where(
			entContractAssociation.TenantID(types.GetTenantID(ctx)),
			entContractAssociation.EnvironmentID(types.GetEnvironmentID(ctx)),
			entContractAssociation.ContractID(contractID),
			entContractAssociation.Status(string(types.StatusPublished)),
		).
		Order(ent.Asc(entContractAssociation.FieldCreatedAt)).
		All(ctx)
	if err != nil {
		entRepo.SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list contract associations").
			Mark(ierr.ErrDatabase)
	}

	entRepo.SetSpanSuccess(span)
	return AssociationFromEntList(associations), nil
}

func (r *repository) List(ctx context.Context, filter *Filter) ([]*domainContract.Contract, error) {
	if filter == nil {
		filter = NewFilter()
	}

	span := entRepo.StartRepositorySpan(ctx, "contract", "list", map[string]interface{}{
		"filter": filter,
	})
	defer entRepo.FinishSpan(span)

	query, err := r.queryOpts.applyEntityQueryOptions(ctx, filter, r.client.Reader(ctx).Contract.Query())
	if err != nil {
		return nil, err
	}
	query = entRepo.ApplyQueryOptions(ctx, query, filter, r.queryOpts)

	contracts, err := query.All(ctx)
	if err != nil {
		entRepo.SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list contracts").
			Mark(ierr.ErrDatabase)
	}

	entRepo.SetSpanSuccess(span)
	return FromEntList(contracts), nil
}

func (r *repository) Count(ctx context.Context, filter *Filter) (int, error) {
	span := entRepo.StartRepositorySpan(ctx, "contract", "count", map[string]interface{}{
		"filter": filter,
	})
	defer entRepo.FinishSpan(span)

	query := entRepo.ApplyBaseFilters(ctx, r.client.Reader(ctx).Contract.Query(), filter, r.queryOpts)
	query, err := r.queryOpts.applyEntityQueryOptions(ctx, filter, query)
	if err != nil {
		return 0, err
	}

	count, err := query.Count(ctx)
	if err != nil {
		entRepo.SetSpanError(span, err)
		return 0, ierr.WithError(err).
			WithHint("Failed to count contracts").
			Mark(ierr.ErrDatabase)
	}

	entRepo.SetSpanSuccess(span)
	return count, nil
}

func (r *repository) CountByProduct(ctx context.Context, filter *Filter) (map[string]int, error) {
	span := entRepo.StartRepositorySpan(ctx, "contract", "count_by_product", map[string]interface{}{
		"filter": filter,
	})
	defer entRepo.FinishSpan(span)

	query := entRepo.ApplyBaseFilters(ctx, r.client.Reader(ctx).Contract.Query(), filter, r.queryOpts)
	query, err := r.queryOpts.applyEntityQueryOptions(ctx, filter, query)
	if err != nil {
		return nil, err
	}

	var rows []struct {
		ProductID string `json:"product_id"`
		Count     int    `json:"count"`
	}
	// Joins the filtered contracts to their published obligations on the asked products, one group per product.
	joinObligations := func(s *sql.Selector) string {
		t := sql.Table(entPOB.Table)
		s.Join(t).On(s.C(entContract.FieldID), t.C(entPOB.FieldContractID))
		s.Where(sql.And(
			sql.EQ(t.C(entPOB.FieldTenantID), types.GetTenantID(ctx)),
			sql.EQ(t.C(entPOB.FieldEnvironmentID), types.GetEnvironmentID(ctx)),
			sql.EQ(t.C(entPOB.FieldStatus), string(types.StatusPublished)),
			sql.In(t.C(entPOB.FieldProductID), lo.ToAnySlice(filter.ProductIDs)...),
		))
		s.GroupBy(t.C(entPOB.FieldProductID))
		return sql.As(t.C(entPOB.FieldProductID), "product_id")
	}
	distinctContracts := func(s *sql.Selector) string {
		return sql.As(sql.Count(sql.Distinct(s.C(entContract.FieldID))), "count")
	}
	if err := query.Aggregate(joinObligations, distinctContracts).Scan(ctx, &rows); err != nil {
		entRepo.SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to count contracts by product").
			Mark(ierr.ErrDatabase)
	}

	countByProduct := make(map[string]int, len(rows))
	for _, row := range rows {
		countByProduct[row.ProductID] = row.Count
	}

	entRepo.SetSpanSuccess(span)
	return countByProduct, nil
}

func (r *repository) ProductValuesByContract(ctx context.Context, contractIDs []string) (map[string]map[string]decimal.Decimal, error) {
	span := entRepo.StartRepositorySpan(ctx, "contract", "product_values_by_contract", map[string]interface{}{
		"contract_ids": contractIDs,
	})
	defer entRepo.FinishSpan(span)

	var rows []struct {
		ContractID string          `json:"contract_id"`
		ProductID  string          `json:"product_id"`
		Value      decimal.Decimal `json:"value"`
	}
	err := r.client.Reader(ctx).PerformanceObligation.Query().
		Where(
			entPOB.TenantID(types.GetTenantID(ctx)),
			entPOB.EnvironmentID(types.GetEnvironmentID(ctx)),
			entPOB.Status(string(types.StatusPublished)),
			entPOB.ContractIDIn(contractIDs...),
			entPOB.ProductIDNEQ(""),
		).
		GroupBy(entPOB.FieldContractID, entPOB.FieldProductID).
		Aggregate(ent.As(ent.Sum(entPOB.FieldAllocatedAmount), "value")).
		Scan(ctx, &rows)
	if err != nil {
		entRepo.SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to read the products' share of the contracts").
			Mark(ierr.ErrDatabase)
	}

	valuesByContract := map[string]map[string]decimal.Decimal{}
	for _, row := range rows {
		if valuesByContract[row.ContractID] == nil {
			valuesByContract[row.ContractID] = map[string]decimal.Decimal{}
		}
		valuesByContract[row.ContractID][row.ProductID] = row.Value
	}

	entRepo.SetSpanSuccess(span)
	return valuesByContract, nil
}

func (r *repository) Update(ctx context.Context, c *domainContract.Contract) error {
	span := entRepo.StartRepositorySpan(ctx, "contract", "update", map[string]interface{}{
		"contract_id": c.ID(),
	})
	defer entRepo.FinishSpan(span)

	err := r.client.WithTx(ctx, func(ctx context.Context) error {
		update := r.client.Writer(ctx).Contract.UpdateOneID(c.ID()).
			Where(
				entContract.TenantID(types.GetTenantID(ctx)),
				entContract.EnvironmentID(types.GetEnvironmentID(ctx)),
			).
			SetContractStatus(string(c.ContractStatus())).
			SetStatus(string(c.Status())).
			SetUpdatedAt(clock.Now()).
			SetUpdatedBy(types.GetUserID(ctx))
		if c.CustomerID() == "" {
			update.ClearCustomerID()
		} else {
			update.SetCustomerID(c.CustomerID())
		}
		if c.Currency() != "" {
			update.SetCurrency(c.Currency())
		}
		if c.TermStart() == nil {
			update.ClearTermStart()
		} else {
			update.SetTermStart(*c.TermStart())
		}
		if c.TermEnd() == nil {
			update.ClearTermEnd()
		} else {
			update.SetTermEnd(*c.TermEnd())
		}
		if c.ContractValue() == nil {
			update.ClearContractValue()
		} else {
			update.SetContractValue(*c.ContractValue())
		}
		if c.EndedAt() == nil {
			update.ClearEndedAt()
		} else {
			update.SetEndedAt(*c.EndedAt())
		}
		if c.Document() == nil {
			update.ClearDocument()
		} else {
			update.SetDocument(c.Document())
		}
		if c.ExtractionStatus() == "" {
			update.ClearExtractionStatus()
		} else {
			update.SetExtractionStatus(string(c.ExtractionStatus()))
		}
		if len(c.Extraction()) == 0 {
			update.ClearExtraction()
		} else {
			update.SetExtraction(types.NewContractJSON(c.Extraction()))
		}
		if c.ExtractionError() == "" {
			update.ClearExtractionError()
		} else {
			update.SetExtractionError(c.ExtractionError())
		}

		if _, err := update.Save(ctx); err != nil {
			if ent.IsNotFound(err) {
				return r.readError(err, "contract_id", c.ID())
			}
			return ierr.WithError(err).
				WithHint("Failed to update contract").
				Mark(ierr.ErrDatabase)
		}

		// Once a review is saved, the name is the reviewer's and only UpdateReview writes it.
		_, err := r.client.Writer(ctx).Contract.Update().
			Where(
				entContract.ID(c.ID()),
				entContract.TenantID(types.GetTenantID(ctx)),
				entContract.EnvironmentID(types.GetEnvironmentID(ctx)),
				entContract.ReviewIsNil(),
			).
			SetName(c.Name()).
			SaveReturning(ctx)
		if err != nil {
			return ierr.WithError(err).
				WithHint("Failed to update contract").
				Mark(ierr.ErrDatabase)
		}
		return nil
	})
	if err != nil {
		entRepo.SetSpanError(span, err)
		return err
	}

	entRepo.SetSpanSuccess(span)
	return nil
}

func (r *repository) UpdateReview(ctx context.Context, c *domainContract.Contract) error {
	span := entRepo.StartRepositorySpan(ctx, "contract", "update_review", map[string]interface{}{
		"contract_id": c.ID(),
	})
	defer entRepo.FinishSpan(span)

	_, err := r.client.Writer(ctx).Contract.UpdateOneID(c.ID()).
		Where(
			entContract.TenantID(types.GetTenantID(ctx)),
			entContract.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		SetReview(types.NewContractJSON(c.Review())).
		SetName(c.Name()).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx)).
		Save(ctx)
	if err != nil {
		entRepo.SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return r.readError(err, "contract_id", c.ID())
		}
		return ierr.WithError(err).
			WithHint("Failed to save the contract review").
			Mark(ierr.ErrDatabase)
	}

	entRepo.SetSpanSuccess(span)
	return nil
}

func (r *repository) MarkExtractionFailed(ctx context.Context, id, reason string) error {
	span := entRepo.StartRepositorySpan(ctx, "contract", "mark_extraction_failed", map[string]interface{}{
		"contract_id": id,
	})
	defer entRepo.FinishSpan(span)

	_, err := r.client.Writer(ctx).Contract.UpdateOneID(id).
		Where(
			entContract.TenantID(types.GetTenantID(ctx)),
			entContract.EnvironmentID(types.GetEnvironmentID(ctx)),
			entContract.Or(
				entContract.ExtractionStatusIsNil(),
				entContract.ExtractionStatusNEQ(string(types.ContractExtractionStatusCompleted)),
			),
		).
		SetExtractionStatus(string(types.ContractExtractionStatusFailed)).
		SetExtractionError(reason).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx)).
		Save(ctx)
	if err != nil {
		entRepo.SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return r.readError(err, "contract_id", id)
		}
		return ierr.WithError(err).
			WithHint("Failed to update contract").
			Mark(ierr.ErrDatabase)
	}

	entRepo.SetSpanSuccess(span)
	return nil
}

func (r *repository) readError(err error, key, value string) error {
	if ent.IsNotFound(err) {
		return ierr.WithError(err).
			WithHintf("Contract with %s %s was not found", key, value).
			WithReportableDetails(map[string]any{
				key: value,
			}).
			Mark(ierr.ErrNotFound)
	}
	return ierr.WithError(err).
		WithHintf("Failed to get contract with %s %s", key, value).
		Mark(ierr.ErrDatabase)
}

type contractQuery = *ent.ContractQuery

// queryOptions implements query options for contract filtering and sorting
type queryOptions struct{}

func (o queryOptions) ApplyTenantFilter(ctx context.Context, query contractQuery) contractQuery {
	return query.Where(entContract.TenantID(types.GetTenantID(ctx)))
}

func (o queryOptions) ApplyEnvironmentFilter(ctx context.Context, query contractQuery) contractQuery {
	environmentID := types.GetEnvironmentID(ctx)
	if environmentID != "" {
		return query.Where(entContract.EnvironmentIDEQ(environmentID))
	}
	return query
}

func (o queryOptions) ApplyStatusFilter(query contractQuery, status string) contractQuery {
	if status == "" {
		return query.Where(entContract.StatusEQ(string(types.StatusPublished)))
	}
	return query.Where(entContract.Status(status))
}

func (o queryOptions) ApplySortFilter(query contractQuery, field string, order string) contractQuery {
	orderFunc := ent.Desc
	if order == "asc" {
		orderFunc = ent.Asc
	}
	return query.Order(orderFunc(o.GetFieldName(field)))
}

func (o queryOptions) ApplyPaginationFilter(query contractQuery, limit int, offset int) contractQuery {
	query = query.Limit(limit)
	if offset > 0 {
		query = query.Offset(offset)
	}
	return query
}

func (o queryOptions) GetFieldName(field string) string {
	if entContract.ValidColumn(field) {
		return field
	}
	return ""
}

func (o queryOptions) GetFieldResolver(st string) (string, error) {
	fieldName := o.GetFieldName(st)
	if fieldName == "" {
		return "", ierr.NewErrorf("unknown field name '%s' in contract query", st).
			WithHintf("Unknown field name '%s' in contract query", st).
			Mark(ierr.ErrValidation)
	}
	return fieldName, nil
}

func (o queryOptions) applyEntityQueryOptions(ctx context.Context, f *Filter, query contractQuery) (contractQuery, error) {
	if f == nil {
		return query, nil
	}

	if len(f.ContractIDs) > 0 {
		query = query.Where(entContract.IDIn(f.ContractIDs...))
	}
	if len(f.CustomerIDs) > 0 {
		query = query.Where(entContract.CustomerIDIn(f.CustomerIDs...))
	}
	if len(f.ContractStatuses) > 0 {
		query = query.Where(entContract.ContractStatusIn(lo.Map(f.ContractStatuses, func(s types.ContractStatus, _ int) string {
			return string(s)
		})...))
	}
	if len(f.SubscriptionIDs) > 0 {
		query = query.Where(subscriptionsPredicate(ctx, f.SubscriptionIDs))
	}
	if len(f.ProductIDs) > 0 {
		query = query.Where(productsPredicate(ctx, f.ProductIDs))
	}
	if f.EndedAtGTE != nil {
		query = query.Where(entContract.EndedAtGTE(*f.EndedAtGTE))
	}
	if f.TimeRangeFilter != nil {
		if f.StartTime != nil {
			query = query.Where(entContract.CreatedAtGTE(*f.StartTime))
		}
		if f.EndTime != nil {
			query = query.Where(entContract.CreatedAtLTE(*f.EndTime))
		}
	}

	var err error
	if f.Filters != nil {
		query, err = dsl.ApplyFilters[contractQuery, predicate.Contract](
			query,
			f.Filters,
			o.GetFieldResolver,
			func(p dsl.Predicate) predicate.Contract { return predicate.Contract(p) },
		)
		if err != nil {
			return nil, err
		}
	}
	if f.Sort != nil {
		query, err = dsl.ApplySorts[contractQuery, entContract.OrderOption](
			query,
			f.Sort,
			o.GetFieldResolver,
			func(o dsl.OrderFunc) entContract.OrderOption { return entContract.OrderOption(o) },
		)
		if err != nil {
			return nil, err
		}
	}

	return query, nil
}

// subscriptionsPredicate matches contracts with a published association to any of the subscriptions.
func subscriptionsPredicate(ctx context.Context, subscriptionIDs []string) predicate.Contract {
	return func(s *sql.Selector) {
		t := sql.Table(entContractAssociation.Table)
		s.Where(sql.In(s.C(entContract.FieldID),
			sql.Select(t.C(entContractAssociation.FieldContractID)).
				From(t).
				Where(sql.And(
					sql.EQ(t.C(entContractAssociation.FieldTenantID), types.GetTenantID(ctx)),
					sql.EQ(t.C(entContractAssociation.FieldEnvironmentID), types.GetEnvironmentID(ctx)),
					sql.EQ(t.C(entContractAssociation.FieldEntityType), string(types.RevRecEntityTypeSubscription)),
					sql.EQ(t.C(entContractAssociation.FieldStatus), string(types.StatusPublished)),
					sql.In(t.C(entContractAssociation.FieldEntityID), lo.ToAnySlice(subscriptionIDs)...),
				)),
		))
	}
}

// productsPredicate matches contracts with a published performance obligation on any of the products.
func productsPredicate(ctx context.Context, productIDs []string) predicate.Contract {
	return func(s *sql.Selector) {
		t := sql.Table(entPOB.Table)
		s.Where(sql.In(s.C(entContract.FieldID),
			sql.Select(t.C(entPOB.FieldContractID)).
				From(t).
				Where(sql.And(
					sql.EQ(t.C(entPOB.FieldTenantID), types.GetTenantID(ctx)),
					sql.EQ(t.C(entPOB.FieldEnvironmentID), types.GetEnvironmentID(ctx)),
					sql.EQ(t.C(entPOB.FieldStatus), string(types.StatusPublished)),
					sql.In(t.C(entPOB.FieldProductID), lo.ToAnySlice(productIDs)...),
				)),
		))
	}
}
