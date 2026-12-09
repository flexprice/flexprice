package testutil

import (
	"context"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/domain/customerdeletion"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

// InMemoryCustomerDeletionStore implements customerdeletion.Repository
type InMemoryCustomerDeletionStore struct {
	// Stands in for Postgres atomicity
	mu         sync.Mutex
	requests   *InMemoryStore[*customerdeletion.CustomerDeletionRequest]
	categories *InMemoryStore[*customerdeletion.CustomerDeletionCategory]
}

func NewInMemoryCustomerDeletionStore() *InMemoryCustomerDeletionStore {
	return &InMemoryCustomerDeletionStore{
		requests:   NewInMemoryStore[*customerdeletion.CustomerDeletionRequest](),
		categories: NewInMemoryStore[*customerdeletion.CustomerDeletionCategory](),
	}
}

// Shallow copy still aliases nested values
func deepCopyJSONMap(m map[string]interface{}) map[string]interface{} {
	if m == nil {
		return nil
	}
	out := make(map[string]interface{}, len(m))
	for k, v := range m {
		out[k] = deepCopyJSONValue(v)
	}
	return out
}

func deepCopyJSONValue(v interface{}) interface{} {
	switch t := v.(type) {
	case map[string]interface{}:
		return deepCopyJSONMap(t)
	case []interface{}:
		out := make([]interface{}, len(t))
		for i, item := range t {
			out[i] = deepCopyJSONValue(item)
		}
		return out
	default:
		return deepCopyReflect(v)
	}
}

// deepCopyReflect catches typed containers like []string
func deepCopyReflect(v interface{}) interface{} {
	if v == nil {
		return nil
	}

	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Map:
		if rv.IsNil() {
			return v
		}
		out := reflect.MakeMapWithSize(rv.Type(), rv.Len())
		iter := rv.MapRange()
		for iter.Next() {
			out.SetMapIndex(iter.Key(), copiedValue(iter.Value(), deepCopyReflect(iter.Value().Interface())))
		}
		return out.Interface()
	case reflect.Slice:
		if rv.IsNil() {
			return v
		}
		out := reflect.MakeSlice(rv.Type(), rv.Len(), rv.Len())
		for i := 0; i < rv.Len(); i++ {
			out.Index(i).Set(copiedValue(rv.Index(i), deepCopyReflect(rv.Index(i).Interface())))
		}
		return out.Interface()
	default:
		return v
	}
}

// Nil copy would panic on Set
func copiedValue(original reflect.Value, copied interface{}) reflect.Value {
	if copied == nil {
		return reflect.Zero(original.Type())
	}
	return reflect.ValueOf(copied).Convert(original.Type())
}

func copyTimestamp(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	copied := *t
	return &copied
}

func copyDeletionRequest(r *customerdeletion.CustomerDeletionRequest) *customerdeletion.CustomerDeletionRequest {
	if r == nil {
		return nil
	}
	c := *r
	c.SuppressedAt = copyTimestamp(r.SuppressedAt)
	c.RedactedAt = copyTimestamp(r.RedactedAt)
	c.CooldownUntil = copyTimestamp(r.CooldownUntil)
	c.IrreversibleStartedAt = copyTimestamp(r.IrreversibleStartedAt)
	c.RetentionPolicy = deepCopyJSONMap(r.RetentionPolicy)
	return &c
}

func copyDeletionCategory(c *customerdeletion.CustomerDeletionCategory) *customerdeletion.CustomerDeletionCategory {
	if c == nil {
		return nil
	}
	cp := *c
	cp.VerifiedAt = copyTimestamp(c.VerifiedAt)
	cp.VerificationResult = deepCopyJSONMap(c.VerificationResult)
	return &cp
}

// Strict; leniency would hide leaks
func deletionScoped(ctx context.Context, tenantID, environmentID string) bool {
	return tenantID == types.GetTenantID(ctx) && environmentID == types.GetEnvironmentID(ctx)
}

func (s *InMemoryCustomerDeletionStore) Create(ctx context.Context, request *customerdeletion.CustomerDeletionRequest, categories []*customerdeletion.CustomerDeletionCategory) error {
	if request == nil {
		return ierr.NewError("deletion request is required").
			WithHint("A deletion request must be provided").
			Mark(ierr.ErrValidation)
	}

	if request.RequestedAt.IsZero() {
		return ierr.NewError("requested_at is required").
			WithHint("A deletion request must carry its request time").
			Mark(ierr.ErrValidation)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)

	request.TenantID = tenantID
	request.EnvironmentID = environmentID

	existing, err := s.requests.List(ctx, nil, func(ctx context.Context, r *customerdeletion.CustomerDeletionRequest, _ interface{}) bool {
		return deletionScoped(ctx, r.TenantID, r.EnvironmentID) &&
			r.CustomerID == request.CustomerID &&
			r.Status == types.StatusPublished &&
			customerdeletion.IsOpenState(r.State)
	}, nil)
	if err != nil {
		return err
	}
	if len(existing) > 0 {
		return ierr.NewError("customer deletion request already exists").
			WithHint("An open deletion request already exists for this customer").
			WithReportableDetails(map[string]any{
				"customer_id": request.CustomerID,
			}).
			Mark(ierr.ErrAlreadyExists)
	}

	pending := make([]*customerdeletion.CustomerDeletionCategory, 0, len(categories))
	seen := make(map[string]struct{}, len(categories))
	for _, category := range categories {
		if category == nil {
			continue
		}
		category.TenantID = tenantID
		category.EnvironmentID = environmentID
		category.RequestID = request.ID

		if _, dup := seen[category.ID]; dup {
			return ierr.NewError("duplicate customer deletion category id").
				WithHintf("Category ID %s appears twice in the same request", category.ID).
				WithReportableDetails(map[string]any{
					"request_id": request.ID,
					"id":         category.ID,
				}).
				Mark(ierr.ErrAlreadyExists)
		}
		seen[category.ID] = struct{}{}

		pairKey := category.RequestID + "|" + category.Category.String()
		if _, dup := seen[pairKey]; dup {
			return ierr.NewError("duplicate customer deletion category").
				WithHintf("Category %s appears twice in request %s", category.Category, request.ID).
				WithReportableDetails(map[string]any{
					"request_id": request.ID,
					"category":   category.Category.String(),
				}).
				Mark(ierr.ErrAlreadyExists)
		}
		seen[pairKey] = struct{}{}

		if _, err := s.categories.Get(ctx, category.ID); err == nil {
			return ierr.NewError("customer deletion category already exists").
				WithHintf("Category ID %s already exists", category.ID).
				WithReportableDetails(map[string]any{
					"request_id": request.ID,
					"id":         category.ID,
				}).
				Mark(ierr.ErrAlreadyExists)
		}
		pending = append(pending, copyDeletionCategory(category))
	}

	if err := s.requests.Create(ctx, request.ID, copyDeletionRequest(request)); err != nil {
		return err
	}

	for _, category := range pending {
		if err := s.categories.Create(ctx, category.ID, category); err != nil {
			return err
		}
	}

	return nil
}

func (s *InMemoryCustomerDeletionStore) GetByCustomerID(ctx context.Context, customerID string) (*customerdeletion.CustomerDeletionRequest, error) {
	return s.getBy(ctx, func(ctx context.Context, r *customerdeletion.CustomerDeletionRequest) bool {
		return r.CustomerID == customerID &&
			r.Status == types.StatusPublished &&
			customerdeletion.IsOpenState(r.State)
	}, "customer_id", customerID)
}

func (s *InMemoryCustomerDeletionStore) GetByExternalID(ctx context.Context, externalID string) (*customerdeletion.CustomerDeletionRequest, error) {
	items, err := s.requests.List(ctx, nil, func(ctx context.Context, r *customerdeletion.CustomerDeletionRequest, _ interface{}) bool {
		return deletionScoped(ctx, r.TenantID, r.EnvironmentID) &&
			r.Status == types.StatusPublished &&
			r.ExternalID == externalID
	}, nil)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, ierr.NewError("customer deletion request not found").
			WithHintf("No deletion request exists for external_id %s", externalID).
			WithReportableDetails(map[string]any{
				"external_id": externalID,
			}).
			Mark(ierr.ErrNotFound)
	}

	latest := items[0]
	for _, r := range items[1:] {
		if r.RequestedAt.After(latest.RequestedAt) {
			latest = r
		}
	}
	return copyDeletionRequest(latest), nil
}

func (s *InMemoryCustomerDeletionStore) getBy(ctx context.Context, match func(context.Context, *customerdeletion.CustomerDeletionRequest) bool, key, value string) (*customerdeletion.CustomerDeletionRequest, error) {
	items, err := s.requests.List(ctx, nil, func(ctx context.Context, r *customerdeletion.CustomerDeletionRequest, _ interface{}) bool {
		return deletionScoped(ctx, r.TenantID, r.EnvironmentID) && match(ctx, r)
	}, nil)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, ierr.NewError("customer deletion request not found").
			WithHintf("No deletion request exists for %s %s", key, value).
			WithReportableDetails(map[string]any{
				key: value,
			}).
			Mark(ierr.ErrNotFound)
	}
	if len(items) > 1 {
		return nil, ierr.NewError("customer deletion request not singular").
			WithHintf("More than one deletion request matches %s %s", key, value).
			WithReportableDetails(map[string]any{
				key: value,
			}).
			Mark(ierr.ErrDatabase)
	}
	return copyDeletionRequest(items[0]), nil
}

func (s *InMemoryCustomerDeletionStore) ListCategories(ctx context.Context, requestID string) ([]*customerdeletion.CustomerDeletionCategory, error) {
	items, err := s.categories.List(ctx, nil, func(ctx context.Context, c *customerdeletion.CustomerDeletionCategory, _ interface{}) bool {
		return deletionScoped(ctx, c.TenantID, c.EnvironmentID) &&
			c.Status == types.StatusPublished &&
			c.RequestID == requestID
	}, func(i, j *customerdeletion.CustomerDeletionCategory) bool {
		return i.Category < j.Category
	})
	if err != nil {
		return nil, err
	}
	out := make([]*customerdeletion.CustomerDeletionCategory, 0, len(items))
	for _, c := range items {
		out = append(out, copyDeletionCategory(c))
	}
	return out, nil
}

func (s *InMemoryCustomerDeletionStore) matches(ctx context.Context, r *customerdeletion.CustomerDeletionRequest, f *types.CustomerDeletionFilter) bool {
	if !deletionScoped(ctx, r.TenantID, r.EnvironmentID) || string(r.Status) != f.GetStatus() {
		return false
	}
	if len(f.States) > 0 && !slices.Contains(f.States, r.State) {
		return false
	}
	if len(f.CustomerIDs) > 0 && !slices.Contains(f.CustomerIDs, r.CustomerID) {
		return false
	}
	if f.SubjectRef != "" && r.SubjectRef != f.SubjectRef {
		return false
	}
	if f.TimeRangeFilter != nil {
		if f.StartTime != nil && r.RequestedAt.Before(*f.StartTime) {
			return false
		}
		if f.EndTime != nil && r.RequestedAt.After(*f.EndTime) {
			return false
		}
	}
	return true
}

// Mirrors ent sort fields so doubles match production order
func deletionLessFunc(filter *types.CustomerDeletionFilter) (func(i, j *customerdeletion.CustomerDeletionRequest) bool, error) {
	desc := filter.GetOrder() == types.OrderDesc
	var key func(r *customerdeletion.CustomerDeletionRequest) string
	switch filter.GetSort() {
	case "requested_at":
		key = func(r *customerdeletion.CustomerDeletionRequest) string {
			return r.RequestedAt.UTC().Format(time.RFC3339Nano)
		}
	case "created_at":
		key = func(r *customerdeletion.CustomerDeletionRequest) string {
			return r.CreatedAt.UTC().Format(time.RFC3339Nano)
		}
	case "updated_at":
		key = func(r *customerdeletion.CustomerDeletionRequest) string {
			return r.UpdatedAt.UTC().Format(time.RFC3339Nano)
		}
	case "state":
		key = func(r *customerdeletion.CustomerDeletionRequest) string { return string(r.State) }
	default:
		return nil, ierr.NewError("invalid sort field").
			WithHintf("Cannot sort deletion requests by %s", filter.GetSort()).
			Mark(ierr.ErrValidation)
	}
	return func(i, j *customerdeletion.CustomerDeletionRequest) bool {
		ki, kj := key(i), key(j)
		if ki == kj {
			return (i.ID < j.ID) != desc
		}
		return (ki < kj) != desc
	}, nil
}

func (s *InMemoryCustomerDeletionStore) List(ctx context.Context, filter *types.CustomerDeletionFilter) ([]*customerdeletion.CustomerDeletionRequest, error) {
	if filter == nil {
		filter = types.NewCustomerDeletionFilter()
	}
	less, err := deletionLessFunc(filter)
	if err != nil {
		return nil, err
	}
	items, err := s.requests.List(ctx, filter, func(ctx context.Context, r *customerdeletion.CustomerDeletionRequest, _ interface{}) bool {
		return s.matches(ctx, r, filter)
	}, less)
	if err != nil {
		return nil, err
	}
	out := make([]*customerdeletion.CustomerDeletionRequest, 0, len(items))
	for _, r := range items {
		out = append(out, copyDeletionRequest(r))
	}
	return out, nil
}

func (s *InMemoryCustomerDeletionStore) Count(ctx context.Context, filter *types.CustomerDeletionFilter) (int, error) {
	if filter == nil {
		filter = types.NewCustomerDeletionFilter()
	}
	return s.requests.Count(ctx, filter, func(ctx context.Context, r *customerdeletion.CustomerDeletionRequest, _ interface{}) bool {
		return s.matches(ctx, r, filter)
	})
}

func (s *InMemoryCustomerDeletionStore) ListCategoriesByRequestIDs(ctx context.Context, requestIDs []string) (map[string][]*customerdeletion.CustomerDeletionCategory, error) {
	grouped := make(map[string][]*customerdeletion.CustomerDeletionCategory, len(requestIDs))
	for _, id := range requestIDs {
		items, err := s.ListCategories(ctx, id)
		if err != nil {
			return nil, err
		}
		if len(items) > 0 {
			grouped[id] = items
		}
	}
	return grouped, nil
}

func (s *InMemoryCustomerDeletionStore) UpdateState(ctx context.Context, requestID string, from, to types.CustomerDeletionState) error {
	if !customerdeletion.CanTransition(from, to) {
		return ierr.NewError("illegal customer deletion state transition").
			WithHintf("Cannot transition a deletion request from %s to %s", from, to).
			WithReportableDetails(map[string]any{
				"request_id": requestID,
				"from":       from.String(),
				"to":         to.String(),
			}).
			Mark(ierr.ErrValidation)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	existing, err := s.requests.Get(ctx, requestID)
	if err != nil || !deletionScoped(ctx, existing.TenantID, existing.EnvironmentID) || existing.State != from {
		return ierr.NewError("customer deletion request state transition rejected").
			WithHintf("No request %s in state %s for this tenant and environment", requestID, from).
			WithReportableDetails(map[string]any{
				"request_id": requestID,
				"from":       from.String(),
				"to":         to.String(),
			}).
			Mark(ierr.ErrNotFound)
	}

	updated := copyDeletionRequest(existing)
	updated.State = to
	if customerdeletion.IsTerminalState(to) {
		updated.ExternalID = ""
	}
	return s.requests.Update(ctx, requestID, updated)
}

func (s *InMemoryCustomerDeletionStore) Counts(ctx context.Context) (requests, categories int) {
	requests, _ = s.requests.Count(ctx, nil, nil)
	categories, _ = s.categories.Count(ctx, nil, nil)
	return requests, categories
}

func (s *InMemoryCustomerDeletionStore) Clear() {
	s.requests.Clear()
	s.categories.Clear()
}
