package ent

import (
	"context"
	"errors"
	"strings"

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

func (r *customerAliasRepository) Create(ctx context.Context, a *paymentmatching.CustomerAlias) (err error) {
	span := StartRepositorySpan(ctx, "customer_alias", "create_customer_alias", map[string]interface{}{"customer_id": a.CustomerID})
	defer func() { endRepositorySpan(span, err) }()
	client := r.client.Writer(ctx)
	same := []predicate.CustomerAlias{
		customeralias.TenantID(types.GetTenantID(ctx)),
		customeralias.EnvironmentID(types.GetEnvironmentID(ctx)),
		customeralias.Status(string(types.StatusPublished)),
		customeralias.Kind(a.Kind),
		customeralias.ValueNormalized(a.ValueNormalized),
	}
	// Returning the replaced rows records each in the activity log.
	if _, err := client.CustomerAlias.Update().
		Where(append(same, customeralias.CustomerIDNEQ(a.CustomerID))...).
		SetStatus(string(types.StatusDeleted)).
		SetUpdatedAt(a.UpdatedAt).
		SetUpdatedBy(a.UpdatedBy).
		SaveReturning(ctx); err != nil {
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

func (r *customerAliasRepository) Find(ctx context.Context, kind types.CustomerAliasKind, values []string) (_ map[string]string, err error) {
	span := StartRepositorySpan(ctx, "customer_alias", "find_customer_aliases", map[string]interface{}{"count": len(values)})
	defer func() { endRepositorySpan(span, err) }()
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

func (r *customerAliasRepository) Get(ctx context.Context, id string) (_ *paymentmatching.CustomerAlias, err error) {
	span := StartRepositorySpan(ctx, "customer_alias", "get_customer_alias", map[string]interface{}{"customer_alias_id": id})
	defer func() { endRepositorySpan(span, err) }()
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

func (r *customerAliasRepository) List(ctx context.Context, customerID string, limit, offset int) (_ []*paymentmatching.CustomerAlias, _ int, err error) {
	span := StartRepositorySpan(ctx, "customer_alias", "list_customer_aliases", map[string]interface{}{"customer_id": customerID})
	defer func() { endRepositorySpan(span, err) }()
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

func (r *customerAliasRepository) Delete(ctx context.Context, id string) (err error) {
	span := StartRepositorySpan(ctx, "customer_alias", "delete_customer_alias", map[string]interface{}{"customer_alias_id": id})
	defer func() { endRepositorySpan(span, err) }()
	_, err = r.client.Writer(ctx).CustomerAlias.UpdateOneID(id).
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

func (r *customerAliasRepository) DeactivateLearned(ctx context.Context, bankTransactionID, customerID string) (err error) {
	span := StartRepositorySpan(ctx, "customer_alias", "deactivate_learned_customer_aliases", map[string]interface{}{"bank_transaction_id": bankTransactionID})
	defer func() { endRepositorySpan(span, err) }()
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

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}
