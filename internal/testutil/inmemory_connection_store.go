package testutil

import (
	"context"
	"strings"
	"sync"

	"github.com/flexprice/flexprice/internal/domain/connection"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

type InMemoryConnectionStore struct {
	store   *InMemoryStore[*connection.Connection]
	patchMu sync.Mutex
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

func (s *InMemoryConnectionStore) PatchMetadata(ctx context.Context, c *connection.Connection, patch map[string]interface{}, secret *types.ConnectionMetadata) error {
	// One lock across the read, merge and write, so concurrent patches merge like the SQL update instead of one
	// overwriting the other with a stale copy.
	s.patchMu.Lock()
	defer s.patchMu.Unlock()
	existing, err := s.store.Get(ctx, c.ID)
	if err != nil {
		return err
	}
	updated := copyConnection(existing)
	metadata := map[string]interface{}{}
	for k, v := range existing.Metadata {
		metadata[k] = v
	}
	for k, v := range patch {
		metadata[k] = v
	}
	updated.Metadata = metadata
	if secret != nil {
		updated.EncryptedSecretData = *secret
	}
	if err := s.store.Update(ctx, c.ID, updated); err != nil {
		return err
	}
	c.Metadata = metadata
	if secret != nil {
		c.EncryptedSecretData = *secret
	}
	return nil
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

	// Apply tenant filter
	tenantID := types.GetTenantID(ctx)
	if tenantID != "" && c.TenantID != tenantID {
		return false
	}

	// Apply environment filter
	if !CheckEnvironmentFilter(ctx, c.EnvironmentID) {
		return false
	}

	// Apply published status filter - only return published connections
	if c.Status != types.StatusPublished {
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

func (s *InMemoryConnectionStore) HoldsGrantForShare(ctx context.Context, id, grantHash string) (bool, error) {
	item, err := s.store.Get(ctx, id)
	if ierr.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	hash, _ := item.Metadata["grant_hash"].(string)
	return item.Status == types.StatusPublished && hash == grantHash, nil
}

// HoldsGrantForUpdate takes no lock; the store has no transactions.
func (s *InMemoryConnectionStore) HoldsGrantForUpdate(ctx context.Context, id, grantHash string) (bool, error) {
	return s.HoldsGrantForShare(ctx, id, grantHash)
}

// ListGrantHolders reads across tenants, as the repository does.
func (s *InMemoryConnectionStore) ListGrantHolders(ctx context.Context, grantHash string) ([]*connection.GrantHolder, error) {
	filterFn := func(_ context.Context, c *connection.Connection, _ interface{}) bool {
		hash, _ := c.Metadata["grant_hash"].(string)
		return c.ProviderType == types.SecretProviderNylas && c.Status == types.StatusPublished && hash == grantHash
	}
	connections, err := s.store.List(ctx, nil, filterFn, nil)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to find the mailbox").Mark(ierr.ErrDatabase)
	}
	return lo.Map(connections, func(c *connection.Connection, _ int) *connection.GrantHolder {
		return &connection.GrantHolder{ConnectionID: c.ID, TenantID: c.TenantID, EnvironmentID: c.EnvironmentID}
	}), nil
}

func (s *InMemoryConnectionStore) FindPublishedMailbox(ctx context.Context, address string) (string, error) {
	connections, err := s.ListAllPublished(ctx)
	if err != nil {
		return "", err
	}
	for _, c := range connections {
		stored, _ := c.Metadata["email_address"].(string)
		if c.ProviderType == types.SecretProviderNylas && strings.EqualFold(stored, address) {
			return c.ID, nil
		}
	}
	return "", ierr.NewError("mailbox not connected").WithHint("No connection holds this mailbox").Mark(ierr.ErrNotFound)
}

func (s *InMemoryConnectionStore) GrantHeldElsewhere(ctx context.Context, connectionID, grantHash string) (bool, error) {
	connections, err := s.ListPublishedByProvider(ctx, types.SecretProviderNylas)
	if err != nil {
		return false, err
	}
	for _, c := range connections {
		hash, _ := c.Metadata["grant_hash"].(string)
		if c.ID != connectionID && hash == grantHash {
			return true, nil
		}
	}
	return false, nil
}
