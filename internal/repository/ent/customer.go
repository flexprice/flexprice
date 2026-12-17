package ent

import (
	"context"
	"encoding/json"
	"errors"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/samber/lo"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/lib/pq"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/customer"
	wm "github.com/flexprice/flexprice/ent/meterusagecheckpointwatermark"
	"github.com/flexprice/flexprice/ent/predicate"
	"github.com/flexprice/flexprice/ent/schema"
	"github.com/flexprice/flexprice/ent/subscription"
	"github.com/flexprice/flexprice/internal/activity"
	"github.com/flexprice/flexprice/internal/cache"
	domainCustomer "github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/dsl"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
)

type customerRepository struct {
	client     postgres.IClient
	log        *logger.Logger
	queryOpts  CustomerQueryOptions
	redisCache cache.RedisCache
}

func NewCustomerRepository(client postgres.IClient, log *logger.Logger, redisCache cache.RedisCache) domainCustomer.Repository {
	return &customerRepository{
		client:     client,
		log:        log,
		queryOpts:  CustomerQueryOptions{},
		redisCache: redisCache,
	}
}

func (r *customerRepository) Create(ctx context.Context, c *domainCustomer.Customer) error {
	client := r.client.Writer(ctx)

	r.log.Debug(ctx, "creating customer",
		"customer_id", c.ID,
		"tenant_id", c.TenantID,
		"external_id", c.ExternalID,
	)

	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "customer", "create", map[string]interface{}{
		"customer_id": c.ID,
		"external_id": c.ExternalID,
	})
	defer FinishSpan(span)

	// Set environment ID from context if not already set
	if c.EnvironmentID == "" {
		c.EnvironmentID = types.GetEnvironmentID(ctx)
	}

	create := client.Customer.Create().
		SetID(c.ID).
		SetTenantID(c.TenantID).
		SetExternalID(c.ExternalID).
		SetName(c.Name).
		SetEmail(c.Email).
		SetNillableContact(c.Contact).
		SetNillableBillingCurrency(c.BillingCurrency).
		SetNillableBillingEntityID(c.BillingEntityID).
		SetContactPersons(c.ToEntContactPersons()).
		SetAddressLine1(c.AddressLine1).
		SetAddressLine2(c.AddressLine2).
		SetAddressCity(c.AddressCity).
		SetAddressState(c.AddressState).
		SetAddressPostalCode(c.AddressPostalCode).
		SetAddressCountry(c.AddressCountry).
		SetTimezone(c.Timezone).
		SetTaxTreatment(c.TaxTreatment).
		SetMetadata(c.Metadata).
		SetStatus(string(c.Status)).
		SetCreatedAt(c.CreatedAt).
		SetUpdatedAt(c.UpdatedAt).
		SetCreatedBy(c.CreatedBy).
		SetUpdatedBy(c.UpdatedBy).
		SetEnvironmentID(c.EnvironmentID)
	// SetSettings(nil) would store JSON null, so leave the column NULL when there are no overrides.
	if c.Settings != nil {
		create.SetSettings(c.Settings)
	}
	customer, err := create.Save(ctx)

	if err != nil {
		SetSpanError(span, err)

		if ent.IsConstraintError(err) {

			var pqErr *pq.Error
			if errors.As(err, &pqErr) {
				if pqErr.Constraint == schema.Idx_tenant_environment_external_id_unique {
					return ierr.WithError(err).
						WithHint("A customer with this identifier already exists").
						WithReportableDetails(map[string]any{
							"external_id": c.ExternalID,
						}).
						Mark(ierr.ErrAlreadyExists)
				}
			}
			return ierr.WithError(err).
				WithHint("Failed to create customer").
				WithReportableDetails(map[string]any{
					"external_id": c.ExternalID,
					"email":       c.Email,
				}).
				Mark(ierr.ErrAlreadyExists)
		}
		return ierr.WithError(err).
			WithHint("Failed to create customer").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	*c = *domainCustomer.FromEnt(customer)
	return nil
}

func (r *customerRepository) Get(ctx context.Context, id string) (*domainCustomer.Customer, error) {

	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "customer", "get", map[string]interface{}{
		"customer_id": id,
	})
	defer FinishSpan(span)

	// Try to get from cache first
	if cachedCustomer := r.GetCache(ctx, id); cachedCustomer != nil {
		// Stale cache must not outlive suppression
		if types.IsCustomerStatusReadable(cachedCustomer.Status) {
			return cachedCustomer, nil
		}
		r.DeleteCache(ctx, cachedCustomer)
	}

	client := r.client.Reader(ctx)
	r.log.Debug(ctx, "getting customer", "customer_id", id)

	c, err := client.Customer.Query().
		Where(
			customer.ID(id),
			customer.TenantID(types.GetTenantID(ctx)),
			customer.EnvironmentID(types.GetEnvironmentID(ctx)),
			customer.StatusIn(types.ReadableCustomerStatuses()...),
		).
		Only(ctx)

	if err != nil {
		SetSpanError(span, err)

		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).
				WithHintf("Customer with ID %s was not found", id).
				WithReportableDetails(map[string]any{
					"customer_id": id,
				}).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).
			WithHint("Failed to get customer").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	customer := domainCustomer.FromEnt(c)

	// Set cache
	r.SetCache(ctx, customer)
	return customer, nil
}

func (r *customerRepository) GetByLookupKey(ctx context.Context, lookupKey string) (*domainCustomer.Customer, error) {

	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "customer", "get_by_lookup_key", map[string]interface{}{
		"lookup_key": lookupKey,
	})
	defer FinishSpan(span)

	// Non-ID lookups are not cached (cache is keyed only by ID); go straight to DB.
	client := r.client.Reader(ctx)

	r.log.Debug(ctx, "getting customer by lookup key", "lookup_key", lookupKey)

	c, err := client.Customer.Query().
		Where(
			customer.ExternalID(lookupKey),
			customer.TenantID(types.GetTenantID(ctx)),
			customer.Status(string(types.StatusPublished)),
			customer.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		Only(ctx)

	if err != nil {
		SetSpanError(span, err)

		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).
				WithHintf("Customer with lookup key %s was not found", lookupKey).
				WithReportableDetails(map[string]any{
					"lookup_key": lookupKey,
				}).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).
			WithHint("Failed to get customer by lookup key").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)

	// The lookup-key path is not cache-readable (cache is keyed by ID), but the
	// DB result carries the canonical ID, so warm the ID-keyed entry to save a
	// later Get(ctx, customer.ID) round-trip.
	result := domainCustomer.FromEnt(c)
	r.SetCache(ctx, result)
	return result, nil
}

func (r *customerRepository) List(ctx context.Context, filter *types.CustomerFilter) ([]*domainCustomer.Customer, error) {
	client := r.client.Reader(ctx)

	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "customer", "list", map[string]interface{}{
		"filter": filter,
	})
	defer FinishSpan(span)

	query := client.Customer.Query()
	query, err := r.queryOpts.applyEntityQueryOptions(ctx, filter, query)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list customers").
			Mark(ierr.ErrDatabase)
	}
	query = ApplyQueryOptions(ctx, query, filter, r.queryOpts)

	customers, err := query.All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list customers").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domainCustomer.FromEntList(customers), nil
}

func filterCount(filter *types.CustomerFilter) int {
	if filter == nil {
		return 0
	}
	return len(filter.Filters)
}

func (r *customerRepository) ListRefsByFilter(ctx context.Context, filter *types.CustomerFilter, max int) ([]domainCustomer.Ref, error) {
	span := StartRepositorySpan(ctx, "customer", "list_refs", map[string]interface{}{
		"has_email":    filter != nil && filter.Email != "",
		"filter_count": filterCount(filter),
		"max":          max,
	})
	defer FinishSpan(span)

	const batchSize = 1000
	var refs []domainCustomer.Ref
	afterID := ""
	for {
		limit := batchSize
		if max > 0 {
			limit = min(batchSize, max+1-len(refs))
		}
		query, err := r.keysetQuery(ctx, filter, afterID, limit)
		if err != nil {
			SetSpanError(span, err)
			return nil, err
		}

		var rows []struct {
			ID         string `json:"id"`
			ExternalID string `json:"external_id"`
		}
		if err := query.Select(customer.FieldID, customer.FieldExternalID).Scan(ctx, &rows); err != nil {
			SetSpanError(span, err)
			return nil, ierr.WithError(err).
				WithHint("Failed to list customers").
				Mark(ierr.ErrDatabase)
		}
		for _, row := range rows {
			refs = append(refs, domainCustomer.Ref{ID: row.ID, ExternalID: row.ExternalID})
		}
		if max > 0 && len(refs) > max {
			return nil, types.FilteredCustomersCapError(max)
		}
		if len(rows) < limit {
			break
		}
		afterID = rows[len(rows)-1].ID
	}

	SetSpanSuccess(span)
	return refs, nil
}

// keysetQuery builds the id-ordered scoped query.
func (r *customerRepository) keysetQuery(ctx context.Context, filter *types.CustomerFilter, afterID string, limit int) (CustomerQuery, error) {
	f := types.NewNoLimitCustomerFilter()
	if filter != nil {
		copied := *filter
		f = &copied
		f.Sort = nil
		qf := types.NewNoLimitQueryFilter()
		if filter.QueryFilter != nil {
			qf.Status = filter.QueryFilter.Status
		}
		f.QueryFilter = qf
	}

	query, err := r.queryOpts.applyEntityQueryOptions(ctx, f, r.client.Reader(ctx).Customer.Query())
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to list customers").
			Mark(ierr.ErrDatabase)
	}
	query = ApplyBaseFilters(ctx, query, f, r.queryOpts)
	if afterID != "" {
		query = query.Where(customer.IDGT(afterID))
	}
	return query.Order(ent.Asc(customer.FieldID)).Limit(limit), nil
}

func (r *customerRepository) ListUncheckpointedCustomerExternalIDs(ctx context.Context, limit int) ([]string, error) {
	if limit <= 0 {
		return nil, nil
	}
	span := StartRepositorySpan(ctx, "customer", "list_uncheckpointed_customer_external_ids", map[string]interface{}{"limit": limit})
	defer FinishSpan(span)

	tenantID, envID := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	published := string(types.StatusPublished)
	ids, err := r.client.Reader(ctx).Customer.Query().
		Where(customer.TenantID(tenantID), customer.EnvironmentID(envID),
			customer.Status(published), customer.UsageRollupEligible(true),
			func(c *entsql.Selector) {
				// EXISTS keeps each customer unique even with multiple qualifying subscriptions.
				sub := entsql.Select().From(entsql.Table(subscription.Table))
				subscription.And(subscription.TenantID(tenantID), subscription.EnvironmentID(envID),
					subscription.Status(published),
					subscription.SubscriptionStatusIn(types.SubscriptionStatusActive, types.SubscriptionStatusTrialing))(sub)
				sub.Where(entsql.ColumnsEQ(sub.C(subscription.FieldCustomerID), c.C(customer.FieldID)))

				mark := entsql.Select().From(entsql.Table(wm.Table))
				wm.And(wm.TenantID(tenantID), wm.EnvironmentID(envID), wm.Status(published))(mark)
				mark.Where(entsql.ColumnsEQ(mark.C(wm.FieldCustomerID), c.C(customer.FieldID)))
				c.Where(entsql.Exists(sub)).Where(entsql.NotExists(mark))
			}).
		Order(ent.Desc(customer.FieldID)).Limit(limit).
		Select(customer.FieldExternalID).Strings(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("Failed to list uncheckpointed customers").Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	return ids, nil
}

func (r *customerRepository) ListByFilterPage(ctx context.Context, filter *types.CustomerFilter, afterID string, limit int) ([]*domainCustomer.Customer, error) {
	query, err := r.keysetQuery(ctx, filter, afterID, limit)
	if err != nil {
		return nil, err
	}
	customers, err := query.All(ctx)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to list customers").
			Mark(ierr.ErrDatabase)
	}
	return domainCustomer.FromEntList(customers), nil
}

func (r *customerRepository) ListMetadataPageByFilter(ctx context.Context, filter *types.CustomerFilter, afterID string, limit int) ([]*domainCustomer.Customer, error) {
	query, err := r.keysetQuery(ctx, filter, afterID, limit)
	if err != nil {
		return nil, err
	}
	var rows []struct {
		ID       string `json:"id"`
		Metadata []byte `json:"metadata"`
	}
	if err := query.Select(customer.FieldID, customer.FieldMetadata).Scan(ctx, &rows); err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to list customers").
			Mark(ierr.ErrDatabase)
	}
	out := make([]*domainCustomer.Customer, 0, len(rows))
	for _, row := range rows {
		c := &domainCustomer.Customer{ID: row.ID}
		if len(row.Metadata) > 0 {
			if err := json.Unmarshal(row.Metadata, &c.Metadata); err != nil {
				return nil, ierr.WithError(err).
					WithHint("Failed to read customer metadata").
					Mark(ierr.ErrDatabase)
			}
		}
		out = append(out, c)
	}
	return out, nil
}

func (r *customerRepository) Count(ctx context.Context, filter *types.CustomerFilter) (int, error) {
	client := r.client.Reader(ctx)

	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "customer", "count", map[string]interface{}{
		"filter": filter,
	})
	defer FinishSpan(span)

	query := client.Customer.Query()
	query = ApplyBaseFilters(ctx, query, filter, r.queryOpts)

	var err error
	query, err = r.queryOpts.applyEntityQueryOptions(ctx, filter, query)
	if err != nil {
		SetSpanError(span, err)
		return 0, ierr.WithError(err).
			WithHint("Failed to apply query options").
			Mark(ierr.ErrDatabase)
	}

	count, err := query.Count(ctx)
	if err != nil {
		SetSpanError(span, err)
		return 0, ierr.WithError(err).
			WithHint("Failed to count customers").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return count, nil
}

func (r *customerRepository) ListAll(ctx context.Context, filter *types.CustomerFilter) ([]*domainCustomer.Customer, error) {
	span := StartRepositorySpan(ctx, "customer", "list_all", map[string]interface{}{
		"filter": filter,
	})
	defer FinishSpan(span)

	if filter == nil {
		filter = types.NewNoLimitCustomerFilter()
	}
	if filter.QueryFilter == nil {
		filter.QueryFilter = types.NewNoLimitQueryFilter()
	}

	const batchSize = 1000
	batchLimit := batchSize
	offset := 0
	filter.QueryFilter.Limit = &batchLimit
	filter.QueryFilter.Offset = &offset

	var fetchedCustomers []*domainCustomer.Customer
	for {
		batch, err := r.List(ctx, filter)
		if err != nil {
			SetSpanError(span, err)
			return nil, err
		}

		fetchedCustomers = append(fetchedCustomers, batch...)
		if len(batch) < batchSize {
			break
		}
		offset += batchSize
		filter.QueryFilter.Offset = &offset
	}

	SetSpanSuccess(span)
	return fetchedCustomers, nil
}

func (r *customerRepository) Update(ctx context.Context, c *domainCustomer.Customer) error {
	client := r.client.Writer(ctx)

	r.log.Debug(ctx, "updating customer",
		"customer_id", c.ID,
		"tenant_id", c.TenantID,
		"external_id", c.ExternalID,
	)

	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "customer", "update", map[string]interface{}{
		"customer_id": c.ID,
		"external_id": c.ExternalID,
	})
	defer FinishSpan(span)

	update := client.Customer.Update().
		Where(
			customer.ID(c.ID),
			customer.TenantID(c.TenantID),
			customer.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		SetExternalID(c.ExternalID).
		SetName(c.Name).
		SetEmail(c.Email).
		SetNillableContact(c.Contact).
		SetContactPersons(c.ToEntContactPersons()).
		SetAddressLine1(c.AddressLine1).
		SetAddressLine2(c.AddressLine2).
		SetAddressCity(c.AddressCity).
		SetAddressState(c.AddressState).
		SetAddressPostalCode(c.AddressPostalCode).
		SetAddressCountry(c.AddressCountry).
		SetTimezone(c.Timezone).
		SetTaxTreatment(c.TaxTreatment).
		SetMetadata(c.Metadata).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx))

	// SetNillable is a no-op on nil, so it cannot clear a column. Callers load the customer before
	// mutating, so a nil billing currency here means "clear it" — issue an explicit clear.
	if c.BillingCurrency != nil {
		update.SetBillingCurrency(*c.BillingCurrency)
	} else {
		update.ClearBillingCurrency()
	}
	if c.Settings != nil {
		update.SetSettings(c.Settings)
	} else {
		update.ClearSettings()
	}
	_, err := update.SaveReturning(ctx)

	if err != nil {
		SetSpanError(span, err)

		if ent.IsNotFound(err) {
			return ierr.WithError(err).
				WithHintf("Customer with ID %s was not found", c.ID).
				WithReportableDetails(map[string]any{
					"customer_id": c.ID,
				}).
				Mark(ierr.ErrNotFound)
		}
		if ent.IsConstraintError(err) {
			return ierr.WithError(err).
				WithHint("A customer with this identifier already exists").
				WithReportableDetails(map[string]any{
					"external_id": c.ExternalID,
					"email":       c.Email,
				}).
				Mark(ierr.ErrAlreadyExists)
		}
		return ierr.WithError(err).
			WithHint("Failed to update customer").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	r.DeleteCache(ctx, c)
	return nil
}

// UpdateBillingEntity writes only the billing entity and metadata, so a concurrent ordinary
// update holding an older copy of the customer cannot move it back.
func (r *customerRepository) UpdateBillingEntity(ctx context.Context, c *domainCustomer.Customer) error {
	span := StartRepositorySpan(ctx, "customer", "update_billing_entity", map[string]interface{}{
		"customer_id":       c.ID,
		"billing_entity_id": lo.FromPtr(c.BillingEntityID),
	})
	defer FinishSpan(span)

	if lo.FromPtr(c.BillingEntityID) == "" {
		return ierr.NewError("billing entity is required").Mark(ierr.ErrValidation)
	}

	rows, err := r.client.Writer(ctx).Customer.Update().
		Where(
			customer.ID(c.ID),
			customer.TenantID(c.TenantID),
			customer.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		SetBillingEntityID(*c.BillingEntityID).
		SetMetadata(c.Metadata).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx)).
		SaveReturning(ctx)
	if err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).
			WithHint("Failed to change the customer's billing entity").
			Mark(ierr.ErrDatabase)
	}
	if len(rows) == 0 {
		return ierr.NewErrorf("customer %s was not found", c.ID).
			WithReportableDetails(map[string]any{"customer_id": c.ID}).
			Mark(ierr.ErrNotFound)
	}

	SetSpanSuccess(span)
	r.DeleteCache(ctx, c)
	return nil
}

func (r *customerRepository) Delete(ctx context.Context, domainCustomer *domainCustomer.Customer) error {

	r.log.Debug(ctx, "deleting customer",
		"customer_id", domainCustomer.ID,
		"tenant_id", types.GetTenantID(ctx),
		"environment_id", types.GetEnvironmentID(ctx),
	)

	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "customer", "delete", map[string]interface{}{
		"customer_id": domainCustomer.ID,
	})
	defer FinishSpan(span)

	client := r.client.Writer(ctx)
	ctx = activity.WithAction(ctx, domainCustomer.ID, activity.CustomerArchived)
	_, err := client.Customer.Update().
		Where(
			customer.ID(domainCustomer.ID),
			customer.TenantID(types.GetTenantID(ctx)),
			customer.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		SetStatus(string(types.StatusArchived)).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx)).
		SaveReturning(ctx)

	if err != nil {
		SetSpanError(span, err)

		if ent.IsNotFound(err) {
			return ierr.WithError(err).
				WithHintf("Customer with ID %s was not found", domainCustomer.ID).
				WithReportableDetails(map[string]any{
					"customer_id": domainCustomer.ID,
				}).
				Mark(ierr.ErrNotFound)
		}
		return ierr.WithError(err).
			WithHint("Failed to delete customer").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	r.DeleteCache(ctx, domainCustomer)
	return nil
}

func (r *customerRepository) UpdateStatus(ctx context.Context, customerID string, status types.Status) error {
	span := StartRepositorySpan(ctx, "customer", "update_status", map[string]interface{}{
		"customer_id": customerID,
		"status":      string(status),
	})
	defer FinishSpan(span)

	n, err := r.client.Writer(ctx).Customer.Update().
		Where(
			customer.ID(customerID),
			customer.TenantID(types.GetTenantID(ctx)),
			customer.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		SetStatus(string(status)).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx)).
		Save(ctx)
	if err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).
			WithHint("Failed to update customer status").
			Mark(ierr.ErrDatabase)
	}
	if n == 0 {
		notFound := ierr.NewError("customer not found").
			WithHintf("Customer with ID %s was not found", customerID).
			WithReportableDetails(map[string]any{
				"customer_id": customerID,
			}).
			Mark(ierr.ErrNotFound)
		SetSpanError(span, notFound)
		return notFound
	}

	SetSpanSuccess(span)
	r.DeleteCache(ctx, &domainCustomer.Customer{ID: customerID})
	return nil
}

// CustomerQuery type alias for better readability
type CustomerQuery = *ent.CustomerQuery

// CustomerQueryOptions implements BaseQueryOptions for customer queries
type CustomerQueryOptions struct{}

func (o CustomerQueryOptions) ApplyTenantFilter(ctx context.Context, query CustomerQuery) CustomerQuery {
	return query.Where(customer.TenantIDEQ(types.GetTenantID(ctx)))
}

func (o CustomerQueryOptions) ApplyEnvironmentFilter(ctx context.Context, query CustomerQuery) CustomerQuery {
	environmentID := types.GetEnvironmentID(ctx)
	if environmentID != "" {
		return query.Where(customer.EnvironmentIDEQ(environmentID))
	}
	return query
}

func (o CustomerQueryOptions) ApplyStatusFilter(query CustomerQuery, status string) CustomerQuery {
	if status == "" {
		return query.Where(customer.StatusIn(
			string(types.StatusPublished),
			string(types.StatusArchived),
		))
	}
	return query.Where(
		customer.Status(status),
		customer.StatusIn(types.ReadableCustomerStatuses()...),
	)
}

func (o CustomerQueryOptions) ApplySortFilter(query CustomerQuery, field string, order string) CustomerQuery {
	if field != "" {
		if order == types.OrderDesc {
			query = query.Order(ent.Desc(o.GetFieldName(field)))
		} else {
			query = query.Order(ent.Asc(o.GetFieldName(field)))
		}
	}
	return query
}

func (o CustomerQueryOptions) ApplyPaginationFilter(query CustomerQuery, limit int, offset int) CustomerQuery {
	if limit > 0 {
		query = query.Limit(limit)
	}
	if offset > 0 {
		query = query.Offset(offset)
	}
	return query
}

// GetFieldName returns the ent field name for customer; delegates to ent's ValidColumn so new schema fields are supported automatically.
func (o CustomerQueryOptions) GetFieldName(field string) string {
	if customer.ValidColumn(field) {
		return field
	}
	return ""
}

func (o CustomerQueryOptions) GetFieldResolver(field string) (string, error) {
	fieldName := o.GetFieldName(field)
	if fieldName == "" {
		return "", ierr.NewErrorf("unknown field name '%s' in customer query", field).
			WithHintf("Unknown filter field '%s'", field).
			Mark(ierr.ErrValidation)
	}
	return fieldName, nil
}

func (o CustomerQueryOptions) applyEntityQueryOptions(_ context.Context, f *types.CustomerFilter, query CustomerQuery) (CustomerQuery, error) {
	var err error
	if f == nil {
		return query, nil
	}

	if f.BillingEntityID != "" {
		query = query.Where(customer.BillingEntityID(f.BillingEntityID))
	}

	if f.ExternalID != "" {
		query = query.Where(customer.ExternalID(f.ExternalID))
	}

	if f.Email != "" {
		query = query.Where(customer.Email(f.Email))
	}

	if len(f.CustomerIDs) > 0 {
		query = query.Where(customer.IDIn(f.CustomerIDs...))
	}

	if len(f.ExternalIDs) > 0 {
		query = query.Where(customer.ExternalIDIn(f.ExternalIDs...))
	}

	if f.UsageRollupEligible != nil {
		query = query.Where(customer.UsageRollupEligible(*f.UsageRollupEligible))
	}

	query, err = dsl.ApplyMetadataFilter[CustomerQuery, predicate.Customer](
		query,
		f.MetadataFilter,
		func(p dsl.Predicate) predicate.Customer { return predicate.Customer(p) },
	)
	if err != nil {
		return nil, err
	}

	if f.Filters != nil {
		query, err = dsl.ApplyFilters[CustomerQuery, predicate.Customer](
			query,
			f.Filters,
			o.GetFieldResolver,
			func(p dsl.Predicate) predicate.Customer { return predicate.Customer(p) },
		)
		if err != nil {
			return nil, err
		}
		// DSL must not reach suppressed rows
		query = query.Where(customer.StatusIn(types.ReadableCustomerStatuses()...))
	}

	// Apply sorts using the generic function
	if f.Sort != nil {
		query, err = dsl.ApplySorts[CustomerQuery, customer.OrderOption](
			query,
			f.Sort,
			o.GetFieldResolver,
			func(o dsl.OrderFunc) customer.OrderOption { return customer.OrderOption(o) },
		)
		if err != nil {
			return nil, err
		}
	}

	return query, nil
}

func (r *customerRepository) SetCache(ctx context.Context, customer *domainCustomer.Customer) {
	span, ctx := cache.StartRedisCacheSpan(ctx, "customer", "set", map[string]interface{}{
		"customer_id": customer.ID,
	})
	defer cache.FinishSpan(span)

	cacheKey := cache.GenerateKey(ctx, cache.PrefixCustomer, customer.ID)
	r.redisCache.Set(ctx, cacheKey, customer, cache.ExpiryDefaultRedis)
}

func (r *customerRepository) GetCache(ctx context.Context, id string) *domainCustomer.Customer {
	span, ctx := cache.StartRedisCacheSpan(ctx, "customer", "get", map[string]interface{}{
		"customer_id": id,
	})
	defer cache.FinishSpan(span)

	cacheKey := cache.GenerateKey(ctx, cache.PrefixCustomer, id)
	value, found := r.redisCache.Get(ctx, cacheKey)
	if !found {
		return nil
	}
	c, ok := cache.UnmarshalCacheValue[domainCustomer.Customer](value)
	if !ok {
		return nil
	}
	return c
}

func (r *customerRepository) DeleteCache(ctx context.Context, customer *domainCustomer.Customer) {
	span, ctx := cache.StartRedisCacheSpan(ctx, "customer", "delete", map[string]interface{}{
		"customer_id": customer.ID,
	})
	defer cache.FinishSpan(span)

	cacheKey := cache.GenerateKey(ctx, cache.PrefixCustomer, customer.ID)
	r.redisCache.Delete(ctx, cacheKey)
}

func (r *customerRepository) GetUsageRollupEligible(ctx context.Context, id string) (*bool, error) {
	span := StartRepositorySpan(ctx, "customer", "get_usage_rollup_eligible", map[string]interface{}{"customer_id": id})
	defer FinishSpan(span)

	// The writer: a read just after a write clears the flag must not see the replica's old flag and cache it.
	c, err := r.client.Writer(ctx).Customer.Query().
		Where(
			customer.ID(id),
			customer.TenantID(types.GetTenantID(ctx)),
			customer.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		Select(customer.FieldUsageRollupEligible).
		Only(ctx)
	if err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).WithHintf("Customer with ID %s was not found", id).Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).WithHint("Failed to read the customer's usage rollup flag").Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	return c.UsageRollupEligible, nil
}

func (r *customerRepository) SetUsageRollupEligible(ctx context.Context, id string, eligible bool) error {
	span := StartRepositorySpan(ctx, "customer", "set_usage_rollup_eligible", map[string]interface{}{
		"customer_id": id,
		"eligible":    eligible,
	})
	defer FinishSpan(span)

	query := `
		UPDATE customers
		SET usage_rollup_eligible = $3
		WHERE tenant_id = $1 AND environment_id = $2 AND id = $4`
	if _, err := r.client.Writer(ctx).ExecContext(ctx, query, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), eligible, id); err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).WithHint("Failed to save the customer's usage rollup flag").Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	return nil
}

func (r *customerRepository) ClearUsageRollupEligible(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	span := StartRepositorySpan(ctx, "customer", "clear_usage_rollup_eligible", map[string]interface{}{
		"customer_count": len(ids),
	})
	defer FinishSpan(span)

	query := `
		UPDATE customers
		SET usage_rollup_eligible = NULL
		WHERE tenant_id = $1 AND environment_id = $2 AND id = ANY($3) AND usage_rollup_eligible IS NOT NULL`
	if _, err := r.client.Writer(ctx).ExecContext(ctx, query, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), pq.Array(ids)); err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).WithHint("Failed to clear the customers' usage rollup flag").Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	return nil
}

func (r *customerRepository) AssignDefaultBillingEntities(ctx context.Context, limit int) (int, error) {
	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)
	span := StartRepositorySpan(ctx, "customer", "assign_default_billing_entities", map[string]interface{}{
		"tenant_id":      tenantID,
		"environment_id": environmentID,
		"limit":          limit,
	})
	defer FinishSpan(span)

	var batchLimit any
	if limit > 0 {
		batchLimit = limit
	}

	query := `
		WITH batch AS (
			SELECT c.id, be.id AS billing_entity_id
			FROM customers c
			JOIN billing_entities be
				ON be.tenant_id = c.tenant_id
				AND be.environment_id = c.environment_id
				AND be.is_default
				AND be.status = 'published'
			WHERE c.tenant_id = $1 AND c.environment_id = $2 AND c.billing_entity_id IS NULL
			LIMIT $3
		)
		UPDATE customers c
		SET billing_entity_id = batch.billing_entity_id
		FROM batch
		WHERE c.id = batch.id AND c.billing_entity_id IS NULL
		RETURNING c.id`

	rows, err := r.client.Writer(ctx).QueryContext(ctx, query, tenantID, environmentID, batchLimit)
	if err != nil {
		SetSpanError(span, err)
		return 0, ierr.WithError(err).
			WithHint("Failed to assign customers to their default billing entity").
			Mark(ierr.ErrDatabase)
	}
	defer rows.Close()

	count := 0
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			SetSpanError(span, err)
			return count, ierr.WithError(err).
				WithHint("Failed to read assigned customers").
				Mark(ierr.ErrDatabase)
		}
		r.DeleteCache(ctx, &domainCustomer.Customer{ID: id})
		count++
	}
	if err := rows.Err(); err != nil {
		SetSpanError(span, err)
		return count, ierr.WithError(err).
			WithHint("Failed to read assigned customers").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return count, nil
}

// searchedCustomerIDs selects the ids of this tenant and environment's published or archived customers whose name or
// external id contains search; archived is how a deleted customer is stored. Other tables filter by it as a subquery.
func searchedCustomerIDs(ctx context.Context, search string) *entsql.Selector {
	t := entsql.Table(customer.Table)
	return entsql.Select(t.C(customer.FieldID)).From(t).Where(entsql.And(
		entsql.EQ(t.C(customer.FieldTenantID), types.GetTenantID(ctx)),
		entsql.EQ(t.C(customer.FieldEnvironmentID), types.GetEnvironmentID(ctx)),
		entsql.In(t.C(customer.FieldStatus), lo.ToAnySlice(types.ReadableCustomerStatuses())...),
		entsql.Or(entsql.ContainsFold(t.C(customer.FieldName), search), entsql.ContainsFold(t.C(customer.FieldExternalID), search)),
	))
}
