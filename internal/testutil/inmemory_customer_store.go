package testutil

import (
	"context"
	"sort"
	"strings"
	"sync"

	"github.com/flexprice/flexprice/internal/domain/customer"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// InMemoryCustomerStore implements customer.Repository
type InMemoryCustomerStore struct {
	*InMemoryStore[*customer.Customer]
	CheckpointSubscriptions *InMemorySubscriptionStore
	Checkpoints             *InMemoryMeterUsageCheckpointStore
	realtimeEligible        sync.Map // customer ID -> bool
}

// NewInMemoryCustomerStore creates a new in-memory customer store
func NewInMemoryCustomerStore() *InMemoryCustomerStore {
	return &InMemoryCustomerStore{
		InMemoryStore: NewInMemoryStore[*customer.Customer](),
	}
}

// Helper to copy customer
func copyCustomer(c *customer.Customer) *customer.Customer {
	if c == nil {
		return nil
	}

	// Deep copy of customer
	c = &customer.Customer{
		ID:                c.ID,
		ExternalID:        c.ExternalID,
		Name:              c.Name,
		Email:             c.Email,
		BillingCurrency:   clonePtr(c.BillingCurrency),
		BillingEntityID:   clonePtr(c.BillingEntityID),
		AddressLine1:      c.AddressLine1,
		AddressLine2:      c.AddressLine2,
		AddressCity:       c.AddressCity,
		AddressState:      c.AddressState,
		AddressPostalCode: c.AddressPostalCode,
		AddressCountry:    c.AddressCountry,
		Timezone:          c.Timezone,
		TaxTreatment:      c.TaxTreatment,
		ContactPersons:    c.ContactPersons,
		Settings:          c.Settings,
		Metadata:          lo.Assign(map[string]string{}, c.Metadata),
		EnvironmentID:     c.EnvironmentID,
		BaseModel: types.BaseModel{
			TenantID:  c.TenantID,
			Status:    c.Status,
			CreatedAt: c.CreatedAt,
			UpdatedAt: c.UpdatedAt,
			CreatedBy: c.CreatedBy,
			UpdatedBy: c.UpdatedBy,
		},
	}

	return c
}

func (s *InMemoryCustomerStore) Create(ctx context.Context, c *customer.Customer) error {
	// Set environment ID from context if not already set
	if c.EnvironmentID == "" {
		c.EnvironmentID = types.GetEnvironmentID(ctx)
	}
	return s.InMemoryStore.Create(ctx, c.ID, copyCustomer(c))
}

func customerStatusPublished(s types.Status) bool {
	return types.CustomerStatusOrDefault(s) == string(types.StatusPublished)
}

func (s *InMemoryCustomerStore) Get(ctx context.Context, id string) (*customer.Customer, error) {
	c, err := s.InMemoryStore.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if !types.IsCustomerStatusReadable(c.Status) {
		return nil, ierr.NewError("customer not found").
			WithHintf("Customer with ID %s was not found", id).
			WithReportableDetails(map[string]any{
				"customer_id": id,
			}).
			Mark(ierr.ErrNotFound)
	}
	return copyCustomer(c), nil
}

func (s *InMemoryCustomerStore) GetByLookupKey(ctx context.Context, lookupKey string) (*customer.Customer, error) {
	// Create a filter function that matches by external_id, tenant_id, and environment_id
	filterFn := func(ctx context.Context, c *customer.Customer, _ interface{}) bool {
		return c.ExternalID == lookupKey &&
			c.TenantID == types.GetTenantID(ctx) &&
			customerStatusPublished(c.Status) &&
			CheckEnvironmentFilter(ctx, c.EnvironmentID)
	}

	// List all customers with our filter
	customers, err := s.InMemoryStore.List(ctx, nil, filterFn, nil)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to list customers").
			Mark(ierr.ErrDatabase)
	}

	if len(customers) == 0 {
		return nil, ierr.NewError("customer not found").
			WithHintf("Customer with lookup key %s was not found", lookupKey).
			WithReportableDetails(map[string]any{
				"lookup_key": lookupKey,
			}).
			Mark(ierr.ErrNotFound)
	}

	return copyCustomer(customers[0]), nil
}

func (s *InMemoryCustomerStore) List(ctx context.Context, filter *types.CustomerFilter) ([]*customer.Customer, error) {
	items, err := s.InMemoryStore.List(ctx, filter, s.matchesFilter, customerSortFn)
	if err != nil {
		return nil, err
	}

	return lo.Map(items, func(c *customer.Customer, _ int) *customer.Customer {
		return copyCustomer(c)
	}), nil
}

func (s *InMemoryCustomerStore) ListUncheckpointedCustomerExternalIDs(ctx context.Context, limit int) ([]string, error) {
	if limit <= 0 || s.CheckpointSubscriptions == nil {
		return nil, nil
	}
	filter := types.NewNoLimitCustomerFilter()
	filter.UsageRollupEligible = lo.ToPtr(true)
	customers, err := s.ListAll(ctx, filter)
	if err != nil || len(customers) == 0 {
		return nil, err
	}
	ids := lo.Map(customers, func(c *customer.Customer, _ int) string { return c.ID })
	subs, err := s.CheckpointSubscriptions.List(ctx, &types.SubscriptionFilter{
		QueryFilter: types.NewNoLimitQueryFilter(), CustomerIDs: ids,
		SubscriptionStatus: []types.SubscriptionStatus{types.SubscriptionStatusActive, types.SubscriptionStatusTrialing},
	})
	if err != nil {
		return nil, err
	}
	eligible := make(map[string]bool)
	for _, sub := range subs {
		eligible[sub.CustomerID] = true
	}
	if s.Checkpoints != nil {
		marks, err := s.Checkpoints.ListMeterUsageCheckpointWatermarks(ctx, ids)
		if err != nil {
			return nil, err
		}
		for _, mark := range marks {
			delete(eligible, mark.CustomerID)
		}
	}
	sort.Slice(customers, func(i, j int) bool { return customers[i].ID > customers[j].ID })
	var result []string
	for _, c := range customers {
		if eligible[c.ID] {
			result = append(result, c.ExternalID)
			if len(result) == limit {
				break
			}
		}
	}
	return result, nil
}

func (s *InMemoryCustomerStore) ListByFilterPage(ctx context.Context, filter *types.CustomerFilter, afterID string, limit int) ([]*customer.Customer, error) {
	if filter == nil {
		filter = types.NewNoLimitCustomerFilter()
	}
	items, err := s.ListAll(ctx, filter)
	if err != nil {
		return nil, err
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	items = lo.Filter(items, func(c *customer.Customer, _ int) bool { return c.ID > afterID })
	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	return items, nil
}

func (s *InMemoryCustomerStore) ListMetadataPageByFilter(ctx context.Context, filter *types.CustomerFilter, afterID string, limit int) ([]*customer.Customer, error) {
	return s.ListByFilterPage(ctx, filter, afterID, limit)
}

func (s *InMemoryCustomerStore) ListRefsByFilter(ctx context.Context, filter *types.CustomerFilter, max int) ([]customer.Ref, error) {
	if filter == nil {
		filter = types.NewNoLimitCustomerFilter()
	}
	items, err := s.ListAll(ctx, filter)
	if err != nil {
		return nil, err
	}
	if max > 0 && len(items) > max {
		return nil, ierr.NewErrorf("Filter matches more than %d customers; narrow it", max).
			WithHintf("Filter matches more than %d customers; narrow it", max).
			Mark(ierr.ErrValidation)
	}
	return lo.Map(items, func(c *customer.Customer, _ int) customer.Ref {
		return customer.Ref{ID: c.ID, ExternalID: c.ExternalID}
	}), nil
}

func (s *InMemoryCustomerStore) Count(ctx context.Context, filter *types.CustomerFilter) (int, error) {
	return s.InMemoryStore.Count(ctx, filter, s.matchesFilter)
}

func (s *InMemoryCustomerStore) ListAll(ctx context.Context, filter *types.CustomerFilter) ([]*customer.Customer, error) {
	f := *filter
	qf := types.NewNoLimitQueryFilter()
	if filter.QueryFilter != nil {
		qf.Status = filter.QueryFilter.Status
	}
	f.QueryFilter = qf
	return s.List(ctx, &f)
}

// Update leaves billing_entity_id as stored, like the ent repository: only UpdateBillingEntity moves it.
func (s *InMemoryCustomerStore) Update(ctx context.Context, c *customer.Customer) error {
	updated := copyCustomer(c)
	if stored, err := s.InMemoryStore.Get(ctx, c.ID); err == nil && stored.BillingEntityID != nil {
		updated.BillingEntityID = stored.BillingEntityID
	}
	return s.InMemoryStore.Update(ctx, c.ID, updated)
}

func (s *InMemoryCustomerStore) UpdateBillingEntity(ctx context.Context, c *customer.Customer) error {
	stored, err := s.InMemoryStore.Get(ctx, c.ID)
	if err != nil {
		return err
	}
	updated := copyCustomer(stored)
	updated.BillingEntityID = c.BillingEntityID
	updated.Metadata = c.Metadata
	return s.InMemoryStore.Update(ctx, c.ID, updated)
}

func (s *InMemoryCustomerStore) UpdateStatus(ctx context.Context, customerID string, status types.Status) error {
	c, err := s.InMemoryStore.Get(ctx, customerID)
	if err != nil {
		return err
	}
	updated := copyCustomer(c)
	updated.Status = status
	return s.InMemoryStore.Update(ctx, customerID, updated)
}

func (s *InMemoryCustomerStore) Delete(ctx context.Context, customer *customer.Customer) error {
	return s.InMemoryStore.Delete(ctx, customer.ID)
}

// matchesFilter adds the usage rollup flag, which the store keeps beside the customers, to customerFilterFn.
func (s *InMemoryCustomerStore) matchesFilter(ctx context.Context, c *customer.Customer, filter interface{}) bool {
	if !customerFilterFn(ctx, c, filter) {
		return false
	}
	f, _ := filter.(*types.CustomerFilter)
	if f == nil || f.UsageRollupEligible == nil {
		return true
	}
	eligible, evaluated := s.realtimeEligible.Load(c.ID)
	return evaluated && eligible.(bool) == *f.UsageRollupEligible
}

// customerFilterFn implements filtering logic for customers
func customerFilterFn(ctx context.Context, c *customer.Customer, filter interface{}) bool {
	f, ok := filter.(*types.CustomerFilter)
	if !ok {
		return false
	}

	// Apply tenant filter
	tenantID := types.GetTenantID(ctx)
	if tenantID != "" && c.TenantID != tenantID {
		return false
	}

	// Apply environment filter
	if !CheckEnvironmentFilter(ctx, c.EnvironmentID) {
		return false
	}

	// Apply external ID filter
	if f.ExternalID != "" && c.ExternalID != f.ExternalID {
		return false
	}

	// Apply external IDs filter.
	// When ExternalIDs is provided (even empty), treat it as an allowlist. This matches typical
	// DB semantics for "WHERE external_id IN (...)" where an empty list returns no rows.
	if f.ExternalIDs != nil {
		if len(f.ExternalIDs) == 0 {
			return false
		}
		if !lo.Contains(f.ExternalIDs, c.ExternalID) {
			return false
		}
	}

	// Apply email filter
	if f.Email != "" && !strings.EqualFold(c.Email, f.Email) {
		return false
	}

	// Apply customer ID filter
	if len(f.CustomerIDs) > 0 && !lo.Contains(f.CustomerIDs, c.ID) {
		return false
	}

	// Apply metadata filter (all key-value pairs must match — AND semantics, mirrors @> JSONB semantics)
	if !f.MetadataFilter.Match(c.Metadata) {
		return false
	}

	// Apply time range filter if present
	if f.TimeRangeFilter != nil {
		if f.StartTime != nil && c.CreatedAt.Before(*f.StartTime) {
			return false
		}
		if f.EndTime != nil && c.CreatedAt.After(*f.EndTime) {
			return false
		}
	}

	cs := types.CustomerStatusOrDefault(c.Status)
	// No filter may reach suppressed rows
	if !types.IsCustomerStatusReadable(c.Status) {
		return false
	}
	if status := f.GetStatus(); status != "" && cs != status {
		return false
	}

	for _, cond := range f.Filters {
		if !customerMatchesStatusFilter(c, cond) || !customerMatchesContainsFilter(c, cond) {
			return false
		}
	}

	return true
}

func customerMatchesStatusFilter(c *customer.Customer, cond *types.FilterCondition) bool {
	if cond == nil || lo.FromPtr(cond.Field) != "status" {
		return true
	}
	status := string(c.Status)
	if status == "" {
		status = string(types.StatusPublished)
	}
	if cond.Value == nil {
		return true
	}
	switch lo.FromPtr(cond.Operator) {
	case types.IN:
		return lo.Contains(cond.Value.Array, status)
	case types.EQUAL:
		if cond.Value.String != nil {
			return status == *cond.Value.String
		}
	}
	return true
}

// customerMatchesContainsFilter applies a CONTAINS condition on name, email or external id case-insensitively, as the SQL's
// ILIKE does.
func customerMatchesContainsFilter(c *customer.Customer, cond *types.FilterCondition) bool {
	if cond == nil || lo.FromPtr(cond.Operator) != types.CONTAINS || cond.Value == nil || cond.Value.String == nil {
		return true
	}
	var field string
	switch lo.FromPtr(cond.Field) {
	case "name":
		field = c.Name
	case "email":
		field = c.Email
	case "external_id":
		field = c.ExternalID
	default:
		return true
	}
	return strings.Contains(strings.ToLower(field), strings.ToLower(*cond.Value.String))
}

// customerSortFn implements sorting logic for customers
func customerSortFn(i, j *customer.Customer) bool {
	// Default sort by created_at desc
	return i.CreatedAt.After(j.CreatedAt)
}

// ListByFilter retrieves customers based on filter
func (s *InMemoryCustomerStore) ListByFilter(ctx context.Context, filter *types.CustomerFilter) ([]*customer.Customer, error) {
	return s.List(ctx, filter)
}

// CountByFilter counts customers based on filter
func (s *InMemoryCustomerStore) CountByFilter(ctx context.Context, filter *types.CustomerFilter) (int, error) {
	return s.Count(ctx, filter)
}

func (s *InMemoryCustomerStore) GetUsageRollupEligible(ctx context.Context, id string) (*bool, error) {
	if _, err := s.InMemoryStore.Get(ctx, id); err != nil {
		return nil, err
	}
	eligible, ok := s.realtimeEligible.Load(id)
	if !ok {
		return nil, nil
	}
	return lo.ToPtr(eligible.(bool)), nil
}

func (s *InMemoryCustomerStore) SetUsageRollupEligible(ctx context.Context, id string, eligible bool) error {
	if _, err := s.InMemoryStore.Get(ctx, id); err != nil {
		return nil
	}
	s.realtimeEligible.Store(id, eligible)
	return nil
}

func (s *InMemoryCustomerStore) ClearUsageRollupEligible(ctx context.Context, ids []string) error {
	for _, id := range ids {
		s.realtimeEligible.Delete(id)
	}
	return nil
}

// AssignDefaultBillingEntities needs the raw SQL join; it is covered by e2e only.
func (s *InMemoryCustomerStore) AssignDefaultBillingEntities(ctx context.Context, limit int) (int, error) {
	return 0, ierr.NewError("not supported by the in-memory customer store").Mark(ierr.ErrNotImplemented)
}

// searchedIDs mirrors the ent repository's search subquery: this tenant and environment's published or archived
// customers whose name or external id contains q.
func (s *InMemoryCustomerStore) searchedIDs(ctx context.Context, q string) []string {
	q = strings.ToLower(q)
	matches := func(ctx context.Context, c *customer.Customer, _ interface{}) bool {
		return c.TenantID == types.GetTenantID(ctx) && c.EnvironmentID == types.GetEnvironmentID(ctx) &&
			types.IsCustomerStatusReadable(c.Status) &&
			(strings.Contains(strings.ToLower(c.Name), q) || strings.Contains(strings.ToLower(c.ExternalID), q))
	}
	customers, _ := s.InMemoryStore.List(ctx, nil, matches, nil)
	return lo.Map(customers, func(c *customer.Customer, _ int) string { return c.ID })
}
