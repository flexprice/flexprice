package ent

import (
	"context"
	"errors"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/alias"
	"github.com/flexprice/flexprice/ent/predicate"
	entSchema "github.com/flexprice/flexprice/ent/schema"
	"github.com/flexprice/flexprice/internal/clock"
	domainAlias "github.com/flexprice/flexprice/internal/domain/alias"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/lib/pq"
	"github.com/samber/lo"
)

type aliasRepository struct {
	client    postgres.IClient
	log       *logger.Logger
	queryOpts AliasQueryOptions
}

// aliasLookupChunk is how many alias values one lookup query binds.
const aliasLookupChunk = 10000

func NewAliasRepository(client postgres.IClient, log *logger.Logger) domainAlias.Repository {
	return &aliasRepository{client: client, log: log, queryOpts: AliasQueryOptions{}}
}

func (r *aliasRepository) Create(ctx context.Context, a *domainAlias.Alias) (err error) {
	span := StartRepositorySpan(ctx, "alias", "create_alias", map[string]interface{}{"entity_id": a.EntityID})
	defer FinishSpan(span)
	defer func() {
		if err != nil {
			SetSpanError(span, err)
			return
		}
		SetSpanSuccess(span)
	}()
	inCallerTx := r.client.TxFromContext(ctx) != nil
	// One transaction: retiring another entity's alias never commits without this one taking its place.
	err = r.client.WithTx(ctx, func(txCtx context.Context) error {
		return r.replaceAlias(txCtx, a)
	})
	var pqErr *pq.Error
	if err != nil && ent.IsConstraintError(err) && errors.As(err, &pqErr) && pqErr.Constraint == entSchema.Idx_alias_tenant_env_entity_type_value {
		// The violation aborted the caller's transaction, so the caller must know; on its own, the concurrent
		// confirmation that taught the same payer first stands.
		if inCallerTx {
			return ierr.WithError(err).WithHint("Another confirmation taught this payer at the same time").Mark(ierr.ErrAlreadyExists)
		}
		return nil
	}
	if err != nil && ent.IsConstraintError(err) {
		return ierr.WithError(err).WithHintf("Alias %s already exists", a.ID).Mark(ierr.ErrAlreadyExists)
	}
	if err != nil && !ierr.IsDatabase(err) {
		return ierr.WithError(err).WithHint("Failed to save the alias").Mark(ierr.ErrDatabase)
	}
	return err
}

// replaceAlias retires another entity's alias for the value, then points this entity's at the latest line that
// taught it, or creates it.
func (r *aliasRepository) replaceAlias(ctx context.Context, a *domainAlias.Alias) error {
	client := r.client.Writer(ctx)
	same := []predicate.Alias{
		alias.TenantID(types.GetTenantID(ctx)),
		alias.EnvironmentID(types.GetEnvironmentID(ctx)),
		alias.Status(string(types.StatusPublished)),
		alias.EntityType(a.EntityType),
		alias.ValueNormalized(a.ValueNormalized),
	}
	// Returning the replaced rows records each in the activity log.
	if _, err := client.Alias.Update().
		Where(append(same, alias.EntityIDNEQ(a.EntityID))...).
		SetStatus(string(types.StatusDeleted)).
		SetUpdatedAt(a.UpdatedAt).
		SetUpdatedBy(a.UpdatedBy).
		SaveReturning(ctx); err != nil {
		return ierr.WithError(err).WithHint("Failed to replace the alias").Mark(ierr.ErrDatabase)
	}
	keep := client.Alias.Update().
		Where(append(same, alias.EntityID(a.EntityID))...).
		SetUpdatedAt(a.UpdatedAt).
		SetUpdatedBy(a.UpdatedBy).
		SetSourceType(a.SourceType).
		SetSourceID(a.SourceID)
	kept, err := keep.SaveReturning(ctx)
	if err != nil {
		return ierr.WithError(err).WithHint("Failed to update the alias").Mark(ierr.ErrDatabase)
	}
	if len(kept) > 0 {
		return nil
	}

	_, err = client.Alias.Create().
		SetID(a.ID).
		SetTenantID(types.GetTenantID(ctx)).
		SetEnvironmentID(types.GetEnvironmentID(ctx)).
		SetStatus(string(types.StatusPublished)).
		SetCreatedAt(a.CreatedAt).
		SetUpdatedAt(a.UpdatedAt).
		SetCreatedBy(a.CreatedBy).
		SetUpdatedBy(a.UpdatedBy).
		SetEntityID(a.EntityID).
		SetEntityType(a.EntityType).
		SetValueNormalized(a.ValueNormalized).
		SetSourceType(a.SourceType).
		SetSourceID(a.SourceID).
		Save(ctx)
	return err
}

// GetLinkedCustomerID returns the customer a customer alias points at, in any status; "" for another entity type.
func (r *aliasRepository) GetLinkedCustomerID(ctx context.Context, id string) (string, error) {
	return linkedCustomerID(ctx, "alias", id, func(ctx context.Context) (string, error) {
		row, err := r.client.Reader(ctx).Alias.Query().
			Where(alias.ID(id), alias.TenantID(types.GetTenantID(ctx)), alias.EnvironmentID(types.GetEnvironmentID(ctx))).
			Only(ctx)
		if err != nil {
			return "", err
		}
		if row.EntityType != types.AliasEntityTypeCustomer {
			return "", nil
		}
		return row.EntityID, nil
	})
}

func (r *aliasRepository) Find(ctx context.Context, entityType types.AliasEntityType, values []string) (_ map[string]string, err error) {
	span := StartRepositorySpan(ctx, "alias", "find_aliases", map[string]interface{}{"count": len(values)})
	defer FinishSpan(span)
	defer func() {
		if err != nil {
			SetSpanError(span, err)
			return
		}
		SetSpanSuccess(span)
	}()
	result := map[string]string{}
	// Chunked: one IN per query stays far below Postgres's 65,535 bind parameters however many payers a run has.
	for _, chunk := range lo.Chunk(values, aliasLookupChunk) {
		rows, err := r.client.Reader(ctx).Alias.Query().
			Where(
				alias.TenantID(types.GetTenantID(ctx)),
				alias.EnvironmentID(types.GetEnvironmentID(ctx)),
				alias.Status(string(types.StatusPublished)),
				alias.EntityType(entityType),
				alias.ValueNormalizedIn(chunk...),
			).
			All(ctx)
		if err != nil {
			return nil, ierr.WithError(err).WithHint("Failed to read aliases").Mark(ierr.ErrDatabase)
		}
		for _, row := range rows {
			result[row.ValueNormalized] = row.EntityID
		}
	}
	return result, nil
}

func (r *aliasRepository) Get(ctx context.Context, id string) (_ *domainAlias.Alias, err error) {
	span := StartRepositorySpan(ctx, "alias", "get_alias", map[string]interface{}{"alias_id": id})
	defer FinishSpan(span)
	defer func() {
		if err != nil {
			SetSpanError(span, err)
			return
		}
		SetSpanSuccess(span)
	}()
	row, err := r.client.Reader(ctx).Alias.Query().
		Where(
			alias.ID(id),
			alias.TenantID(types.GetTenantID(ctx)),
			alias.EnvironmentID(types.GetEnvironmentID(ctx)),
			alias.Status(string(types.StatusPublished)),
		).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).WithHint("Alias not found").Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).WithHint("Failed to read the alias").Mark(ierr.ErrDatabase)
	}
	return domainAlias.FromEnt(row), nil
}

func (r *aliasRepository) List(ctx context.Context, filter *types.AliasFilter) (_ []*domainAlias.Alias, _ int, err error) {
	if filter == nil {
		filter = types.NewDefaultAliasFilter()
	}
	if filter.QueryFilter == nil {
		copied := *filter
		copied.QueryFilter = types.NewDefaultQueryFilter()
		filter = &copied
	}
	span := StartRepositorySpan(ctx, "alias", "list_aliases", map[string]interface{}{"entity_id": filter.EntityID})
	defer FinishSpan(span)
	defer func() {
		if err != nil {
			SetSpanError(span, err)
			return
		}
		SetSpanSuccess(span)
	}()
	query := ApplyBaseFilters(ctx, r.client.Reader(ctx).Alias.Query(), filter, r.queryOpts)
	if filter.EntityID != "" {
		query = query.Where(alias.EntityID(filter.EntityID))
	}
	total, err := query.Clone().Count(ctx)
	if err != nil {
		return nil, 0, ierr.WithError(err).WithHint("Failed to count aliases").Mark(ierr.ErrDatabase)
	}
	query = ApplyPagination(ApplySorting(query, filter, r.queryOpts), filter, r.queryOpts)
	rows, err := query.All(ctx)
	if err != nil {
		return nil, 0, ierr.WithError(err).WithHint("Failed to list aliases").Mark(ierr.ErrDatabase)
	}
	result := make([]*domainAlias.Alias, 0, len(rows))
	for _, row := range rows {
		result = append(result, domainAlias.FromEnt(row))
	}
	return result, total, nil
}

func (r *aliasRepository) Delete(ctx context.Context, id string) (err error) {
	span := StartRepositorySpan(ctx, "alias", "delete_alias", map[string]interface{}{"alias_id": id})
	defer FinishSpan(span)
	defer func() {
		if err != nil {
			SetSpanError(span, err)
			return
		}
		SetSpanSuccess(span)
	}()
	_, err = r.client.Writer(ctx).Alias.UpdateOneID(id).
		Where(
			alias.TenantID(types.GetTenantID(ctx)),
			alias.EnvironmentID(types.GetEnvironmentID(ctx)),
			alias.Status(string(types.StatusPublished)),
		).
		SetStatus(string(types.StatusDeleted)).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx)).
		Save(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return ierr.WithError(err).WithHint("Alias not found").Mark(ierr.ErrNotFound)
		}
		return ierr.WithError(err).WithHint("Failed to delete the alias").Mark(ierr.ErrDatabase)
	}
	return nil
}

// AliasQuery type alias for better readability
type AliasQuery = *ent.AliasQuery

// AliasQueryOptions implements BaseQueryOptions for alias queries
type AliasQueryOptions struct{}

func (o AliasQueryOptions) ApplyTenantFilter(ctx context.Context, query AliasQuery) AliasQuery {
	return query.Where(alias.TenantID(types.GetTenantID(ctx)))
}

func (o AliasQueryOptions) ApplyEnvironmentFilter(ctx context.Context, query AliasQuery) AliasQuery {
	return query.Where(alias.EnvironmentID(types.GetEnvironmentID(ctx)))
}

func (o AliasQueryOptions) ApplyStatusFilter(query AliasQuery, status string) AliasQuery {
	if status == "" {
		return query.Where(alias.Status(string(types.StatusPublished)))
	}
	return query.Where(alias.Status(status))
}

// ApplySortFilter sorts by field, the id breaking ties in the same direction.
func (o AliasQueryOptions) ApplySortFilter(query AliasQuery, field string, order string) AliasQuery {
	orderFunc := ent.Desc
	if order == "asc" {
		orderFunc = ent.Asc
	}
	return query.Order(orderFunc(o.GetFieldName(field)), orderFunc(alias.FieldID))
}

func (o AliasQueryOptions) ApplyPaginationFilter(query AliasQuery, limit int, offset int) AliasQuery {
	query = query.Limit(limit)
	if offset > 0 {
		query = query.Offset(offset)
	}
	return query
}

// GetFieldName returns the column to sort by; an unknown field sorts by created_at.
func (o AliasQueryOptions) GetFieldName(field string) string {
	if alias.ValidColumn(field) {
		return field
	}
	return alias.FieldCreatedAt
}
