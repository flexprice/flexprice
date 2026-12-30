package testutil

import (
	"context"

	"github.com/flexprice/flexprice/internal/domain/connection"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

type InMemoryConnectionStore struct {
	store *InMemoryStore[*connection.Connection]
}

func NewInMemoryConnectionStore() *InMemoryConnectionStore {
	return &InMemoryConnectionStore{
		store: NewInMemoryStore[*connection.Connection](),
	}
}

func (s *InMemoryConnectionStore) Create(ctx context.Context, c *connection.Connection) error {
	return s.store.Create(ctx, c.ID, copyConnection(c))
}

func (s *InMemoryConnectionStore) Get(ctx context.Context, id string) (*connection.Connection, error) {
	item, err := s.store.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	// Only return published connections
	if item.Status != types.StatusPublished {
		return nil, ierr.NewError("connection not found").
			WithHintf("Connection with ID %s was not found", id).
			WithReportableDetails(map[string]any{
				"connection_id": id,
			}).
			Mark(ierr.ErrNotFound)
	}

	return copyConnection(item), nil
}

func (s *InMemoryConnectionStore) GetByProvider(ctx context.Context, provider types.SecretProvider) (*connection.Connection, error) {
	notFound := ierr.NewError("connection not found").
		WithHintf("Connection with provider %s was not found in this environment", provider).
		WithReportableDetails(map[string]any{
			"provider_type": provider,
			"tenant_id":     types.GetTenantID(ctx),
		}).
		Mark(ierr.ErrNotFound)

	connections, err := s.ListPublishedInScope(ctx)
	if err != nil {
		return nil, err
	}
	c, ok := lo.Find(connections, func(c *connection.Connection) bool { return c.ProviderType == provider })
	if !ok {
		return nil, notFound
	}
	return c, nil
}

func (s *InMemoryConnectionStore) ListPublishedByProvider(ctx context.Context, provider types.SecretProvider) ([]*connection.Connection, error) {
	// Match by provider + published status across all tenants/environments.
	filterFn := func(_ context.Context, c *connection.Connection, _ interface{}) bool {
		return c.ProviderType == provider && c.Status == types.StatusPublished
	}
	connections, err := s.store.List(ctx, nil, filterFn, nil)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to list connections").
			Mark(ierr.ErrDatabase)
	}
	return lo.Map(connections, func(c *connection.Connection, _ int) *connection.Connection {
		return copyConnection(c)
	}), nil
}

func (s *InMemoryConnectionStore) ListAllPublished(ctx context.Context) ([]*connection.Connection, error) {
	return s.List(ctx, types.NewNoLimitConnectionFilter())
}

func (s *InMemoryConnectionStore) ListPublishedInScope(ctx context.Context) ([]*connection.Connection, error) {
	connections, err := s.ListAllPublished(ctx)
	if err != nil {
		return nil, err
	}
	return connection.InScope(ctx, connections), nil
}

func (s *InMemoryConnectionStore) List(ctx context.Context, filter *types.ConnectionFilter) ([]*connection.Connection, error) {
	items, err := s.store.List(ctx, filter, connectionFilterFn, connectionSortFn)
	if err != nil {
		return nil, err
	}

	return lo.Map(items, func(c *connection.Connection, _ int) *connection.Connection {
		return copyConnection(c)
	}), nil
}

func (s *InMemoryConnectionStore) Count(ctx context.Context, filter *types.ConnectionFilter) (int, error) {
	return s.store.Count(ctx, filter, connectionFilterFn)
}

func (s *InMemoryConnectionStore) ListAll(ctx context.Context, filter *types.ConnectionFilter) ([]*connection.Connection, error) {
	f := *filter
	f.QueryFilter = types.NewNoLimitQueryFilter()
	return s.List(ctx, &f)
}

func (s *InMemoryConnectionStore) Update(ctx context.Context, c *connection.Connection) error {
	updated := copyConnection(c)
	if existing, err := s.store.Get(ctx, c.ID); err == nil {
		updated.BillingEntityID = existing.BillingEntityID
	}
	return s.store.Update(ctx, c.ID, updated)
}

func (s *InMemoryConnectionStore) UpdateBillingEntity(ctx context.Context, c *connection.Connection) error {
	existing, err := s.store.Get(ctx, c.ID)
	if err != nil {
		return err
	}
	updated := copyConnection(existing)
	updated.BillingEntityID = lo.EmptyableToPtr(lo.FromPtr(c.BillingEntityID))
	return s.store.Update(ctx, c.ID, updated)
}

func (s *InMemoryConnectionStore) Delete(ctx context.Context, connection *connection.Connection) error {
	return s.store.Delete(ctx, connection.ID)
}

func (s *InMemoryConnectionStore) Clear() {
	s.store.Clear()
}

// connectionFilterFn implements filtering logic for connections
func connectionFilterFn(ctx context.Context, c *connection.Connection, filter interface{}) bool {
	f, ok := filter.(*types.ConnectionFilter)
	if !ok {
		return false
	}

	// Apply tenant and environment filters, unless the filter reads across tenants
	tenantID := types.GetTenantID(ctx)
	if !f.AcrossTenants && ((tenantID != "" && c.TenantID != tenantID) || !CheckEnvironmentFilter(ctx, c.EnvironmentID)) {
		return false
	}

	if !connectionMatchesConditions(c, f.Filters) {
		return false
	}
	if hash, _ := c.Metadata[types.MailboxMetaGrantHash].(string); f.GrantHash != "" && hash != f.GrantHash {
		return false
	}

	if !f.FiltersStatus() && c.Status != types.StatusPublished {
		return false
	}

	// Apply provider type filter
	if f.ProviderType != "" && c.ProviderType != f.ProviderType {
		return false
	}

	// Apply connection ID filter
	if len(f.ConnectionIDs) > 0 && !lo.Contains(f.ConnectionIDs, c.ID) {
		return false
	}

	if f.BillingEntityID != "" && lo.FromPtr(c.BillingEntityID) != f.BillingEntityID {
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

	return true
}

// connectionSortFn implements sorting logic for connections
func connectionSortFn(i, j *connection.Connection) bool {
	// Default sort by created_at desc
	return i.CreatedAt.After(j.CreatedAt)
}

// ListByFilter retrieves connections based on filter
func (s *InMemoryConnectionStore) ListByFilter(ctx context.Context, filter *types.ConnectionFilter) ([]*connection.Connection, error) {
	return s.List(ctx, filter)
}

// CountByFilter counts connections based on filter
func (s *InMemoryConnectionStore) CountByFilter(ctx context.Context, filter *types.ConnectionFilter) (int, error) {
	return s.Count(ctx, filter)
}

func copyConnection(c *connection.Connection) *connection.Connection {
	if c == nil {
		return nil
	}

	return &connection.Connection{
		ID:                  c.ID,
		Name:                c.Name,
		ProviderType:        c.ProviderType,
		EncryptedSecretData: c.EncryptedSecretData,
		Metadata:            cloneConnectionMetadataMap(c.Metadata),
		SyncConfig:          cloneSyncConfig(c.SyncConfig),
		EnvironmentID:       c.EnvironmentID,
		BillingEntityID:     lo.EmptyableToPtr(lo.FromPtr(c.BillingEntityID)),
		BaseModel: types.BaseModel{
			TenantID:  c.TenantID,
			Status:    c.Status,
			CreatedAt: c.CreatedAt,
			UpdatedAt: c.UpdatedAt,
			CreatedBy: c.CreatedBy,
			UpdatedBy: c.UpdatedBy,
		},
	}
}

// cloneConnectionMetadataMap returns a shallow copy of the metadata map so that
// mutating the returned connection's map (adding/removing keys) cannot affect
// the stored fixture, or vice versa.
func cloneConnectionMetadataMap(m map[string]interface{}) map[string]interface{} {
	if m == nil {
		return nil
	}
	clone := make(map[string]interface{}, len(m))
	for k, v := range m {
		clone[k] = v
	}
	return clone
}

// cloneSyncConfig deep-copies a SyncConfig, including its nested EntitySyncConfig
// pointers, so the returned connection and the stored fixture don't alias mutable state.
func cloneSyncConfig(sc *types.SyncConfig) *types.SyncConfig {
	if sc == nil {
		return nil
	}

	clone := *sc
	clone.Plan = cloneEntitySyncConfig(sc.Plan)
	clone.Subscription = cloneEntitySyncConfig(sc.Subscription)
	clone.Invoice = cloneEntitySyncConfig(sc.Invoice)
	clone.Customer = cloneEntitySyncConfig(sc.Customer)
	clone.Payment = cloneEntitySyncConfig(sc.Payment)
	clone.Deal = cloneEntitySyncConfig(sc.Deal)
	clone.Quote = cloneEntitySyncConfig(sc.Quote)

	if sc.Storage != nil {
		storageClone := *sc.Storage
		clone.Storage = &storageClone
	}
	if sc.InvoiceSyncSettings != nil {
		settingsClone := *sc.InvoiceSyncSettings
		clone.InvoiceSyncSettings = &settingsClone
	}

	return &clone
}

func cloneEntitySyncConfig(c *types.EntitySyncConfig) *types.EntitySyncConfig {
	if c == nil {
		return nil
	}
	clone := *c
	return &clone
}

// GetForUpdate returns the connection of the tenant and environment in ctx, archived or not, as the repository does.
func (s *InMemoryConnectionStore) GetForUpdate(ctx context.Context, id string) (*connection.Connection, error) {
	item, err := s.store.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if item.TenantID != types.GetTenantID(ctx) || item.EnvironmentID != types.GetEnvironmentID(ctx) {
		return nil, ierr.NewError("connection not found").WithHintf("Connection with ID %s was not found", id).Mark(ierr.ErrNotFound)
	}
	return copyConnection(item), nil
}

// connectionMatchesConditions applies the id and status conditions services use: eq, in and not_in. An in with no
// values is skipped, as Postgres skips it.
func connectionMatchesConditions(c *connection.Connection, conditions []*types.FilterCondition) bool {
	for _, cond := range conditions {
		if cond == nil || cond.Value == nil {
			continue
		}

		var value string

		switch lo.FromPtr(cond.Field) {
		case "id":
			value = c.ID
		case "status":
			value = string(c.Status)
		default:
			continue
		}

		switch lo.FromPtr(cond.Operator) {
		case types.EQUAL:
			if lo.FromPtr(cond.Value.String) != value {
				return false
			}
		case types.IN:
			if len(cond.Value.Array) > 0 && !lo.Contains(cond.Value.Array, value) {
				return false
			}
		case types.NOT_IN:
			if lo.Contains(cond.Value.Array, value) {
				return false
			}
		}
	}
	return true
}
