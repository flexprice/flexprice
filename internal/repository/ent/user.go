package ent

import (
	"context"
	"errors"

	"github.com/flexprice/flexprice/ent"
	entSchema "github.com/flexprice/flexprice/ent/schema"
	entUser "github.com/flexprice/flexprice/ent/user"
	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/clock"
	domainUser "github.com/flexprice/flexprice/internal/domain/user"
	emailutil "github.com/flexprice/flexprice/internal/email"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/lib/pq"
)

type userRepository struct {
	client     postgres.IClient
	logger     *logger.Logger
	redisCache cache.RedisCache
}

// NewUserRepository creates a new user repository
func NewUserRepository(client postgres.IClient, logger *logger.Logger, redisCache cache.RedisCache) domainUser.Repository {
	return &userRepository{
		client:     client,
		logger:     logger,
		redisCache: redisCache,
	}
}

// Create creates a new user
func (r *userRepository) Create(ctx context.Context, user *domainUser.User) error {
	user.Email = types.NormalizeEmail(user.Email)
	r.logger.Debug(ctx, "creating user", "user_id", user.ID, "email", user.Email, "tenant_id", user.TenantID)

	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "user", "create", map[string]interface{}{
		"user_id":   user.ID,
		"email":     user.Email,
		"tenant_id": user.TenantID,
	})
	defer FinishSpan(span)

	client := r.client.Writer(ctx)
	builder := client.User.
		Create().
		SetID(user.ID).
		SetType(string(user.Type)).
		SetRoles(user.Roles).
		SetTenantID(user.TenantID).
		SetStatus(string(user.Status)).
		SetCreatedBy(user.CreatedBy).
		SetUpdatedBy(user.UpdatedBy).
		SetCreatedAt(user.CreatedAt).
		SetUpdatedAt(user.UpdatedAt)

	// Set email only if it's not empty (service accounts have no email)
	if user.Email != "" {
		builder.SetEmail(user.Email)
	}
	if user.Name != "" {
		builder.SetName(user.Name)
	}
	if user.Metadata != nil {
		builder.SetMetadata(user.Metadata)
	}

	_, err := builder.Save(ctx)

	if err != nil {
		SetSpanError(span, err)
		var pqErr *pq.Error
		if ent.IsConstraintError(err) && errors.As(err, &pqErr) &&
			(pqErr.Constraint == entSchema.UserEmailLowerConstraint || pqErr.Constraint == entSchema.UserEmailConstraint) {
			return ierr.WithError(err).
				WithHint("A user with this email already exists").
				Mark(ierr.ErrAlreadyExists)
		}
		return ierr.WithError(err).
			WithHint("Failed to create user").
			WithReportableDetails(map[string]interface{}{
				"user_id":   user.ID,
				"email":     user.Email,
				"tenant_id": user.TenantID,
			}).
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	r.DeleteCache(ctx, user.ID)
	return nil
}

// Update updates an existing user.
func (r *userRepository) Update(ctx context.Context, user *domainUser.User) error {
	tenantID, ok := ctx.Value(types.CtxTenantID).(string)
	if !ok {
		return ierr.NewError("tenant ID not found in context").
			WithHint("Tenant ID is required in the context").
			Mark(ierr.ErrValidation)
	}

	span := StartRepositorySpan(ctx, "user", "update", map[string]interface{}{
		"user_id":   user.ID,
		"tenant_id": tenantID,
	})
	defer FinishSpan(span)

	client := r.client.Writer(ctx)
	updateQuery := client.User.Update().
		Where(
			entUser.ID(user.ID),
			entUser.TenantID(tenantID),
		).
		SetUpdatedBy(types.GetUserID(ctx)).
		SetUpdatedAt(clock.Now())

	if user.Metadata != nil {
		updateQuery = updateQuery.SetMetadata(user.Metadata)
	}
	if user.Name != "" {
		updateQuery = updateQuery.SetName(user.Name)
	}
	if user.Status != "" {
		updateQuery = updateQuery.SetStatus(string(user.Status))
	}

	if _, err := updateQuery.Save(ctx); err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return ierr.WithError(err).
				WithHint("User not found").
				WithReportableDetails(map[string]interface{}{
					"user_id":   user.ID,
					"tenant_id": tenantID,
				}).
				Mark(ierr.ErrNotFound)
		}

		return ierr.WithError(err).
			WithHint("Failed to update user").
			WithReportableDetails(map[string]interface{}{
				"user_id":   user.ID,
				"tenant_id": tenantID,
			}).
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	r.DeleteCache(ctx, user.ID)
	return nil
}

// UpdateRoles updates a user's roles only. Deliberately separate from Update
// so that a generic profile-update call can never touch privilege level.
func (r *userRepository) UpdateRoles(ctx context.Context, id string, roles []string) error {
	tenantID, ok := ctx.Value(types.CtxTenantID).(string)
	if !ok {
		return ierr.NewError("tenant ID not found in context").
			WithHint("Tenant ID is required in the context").
			Mark(ierr.ErrValidation)
	}

	span := StartRepositorySpan(ctx, "user", "update_roles", map[string]interface{}{
		"user_id":   id,
		"tenant_id": tenantID,
	})
	defer FinishSpan(span)

	client := r.client.Writer(ctx)
	affected, err := client.User.Update().
		Where(
			entUser.ID(id),
			entUser.TenantID(tenantID),
		).
		SetRoles(roles).
		SetUpdatedBy(types.GetUserID(ctx)).
		SetUpdatedAt(clock.Now()).
		Save(ctx)

	if err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).
			WithHint("Failed to update user roles").
			WithReportableDetails(map[string]interface{}{
				"user_id":   id,
				"tenant_id": tenantID,
			}).
			Mark(ierr.ErrDatabase)
	}

	if affected == 0 {
		return ierr.NewError("user not found").
			WithHint("User not found").
			WithReportableDetails(map[string]interface{}{
				"user_id":   id,
				"tenant_id": tenantID,
			}).
			Mark(ierr.ErrNotFound)
	}

	SetSpanSuccess(span)
	r.DeleteCache(ctx, id)
	return nil
}

// Delete soft-deletes a user by setting status to archived
func (r *userRepository) Delete(ctx context.Context, id string) error {
	tenantID, ok := ctx.Value(types.CtxTenantID).(string)
	if !ok {
		return ierr.NewError("tenant ID not found in context").
			WithHint("Tenant ID is required in the context").
			Mark(ierr.ErrValidation)
	}

	span := StartRepositorySpan(ctx, "user", "delete", map[string]interface{}{
		"user_id":   id,
		"tenant_id": tenantID,
	})
	defer FinishSpan(span)

	client := r.client.Writer(ctx)
	affected, err := client.User.Update().
		Where(
			entUser.ID(id),
			entUser.TenantID(tenantID),
			entUser.Status(string(types.StatusPublished)),
		).
		SetStatus(string(types.StatusArchived)).
		SetUpdatedBy(types.GetUserID(ctx)).
		SetUpdatedAt(clock.Now()).
		Save(ctx)

	if err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).
			WithHint("Failed to archive user").
			WithReportableDetails(map[string]interface{}{
				"user_id":   id,
				"tenant_id": tenantID,
			}).
			Mark(ierr.ErrDatabase)
	}

	if affected == 0 {
		return ierr.NewError("user not found").
			WithHint("User not found or already archived").
			WithReportableDetails(map[string]interface{}{
				"user_id":   id,
				"tenant_id": tenantID,
			}).
			Mark(ierr.ErrNotFound)
	}

	SetSpanSuccess(span)
	r.DeleteCache(ctx, id)
	return nil
}

// GetByID retrieves a user by ID
func (r *userRepository) GetByID(ctx context.Context, id string) (*domainUser.User, error) {
	tenantID, ok := ctx.Value(types.CtxTenantID).(string)
	if !ok {
		return nil, ierr.NewError("tenant ID not found in context").
			WithHint("Tenant ID is required in the context").
			Mark(ierr.ErrValidation)
	}

	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "user", "get_by_id", map[string]interface{}{
		"user_id":   id,
		"tenant_id": tenantID,
	})
	defer FinishSpan(span)

	if cached := r.GetCache(ctx, id); cached != nil {
		return cached, nil
	}

	client := r.client.Reader(ctx)
	user, err := client.User.
		Query().
		Where(
			entUser.ID(id),
			entUser.TenantID(tenantID),
		).
		Only(ctx)

	if err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).
				WithHint("User not found").
				WithReportableDetails(map[string]interface{}{
					"user_id":   id,
					"tenant_id": tenantID,
				}).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).
			WithHint("Failed to retrieve user").
			WithReportableDetails(map[string]interface{}{
				"user_id":   id,
				"tenant_id": tenantID,
			}).
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	result := domainUser.FromEnt(user)
	r.SetCache(ctx, result)
	return result, nil
}

// GetByEmail retrieves a user by email
func (r *userRepository) GetByEmail(ctx context.Context, email string) (*domainUser.User, error) {
	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "user", "get_by_email", map[string]interface{}{
		"email": emailutil.MaskAddress(email),
	})
	defer FinishSpan(span)

	client := r.client.Reader(ctx)

	// For login, we don't have tenant ID in context, so we just search by email
	query := client.User.Query().Where(
		entUser.EmailEqualFold(types.NormalizeEmail(email)),
		entUser.Status(string(types.StatusPublished)),
	)

	tenantID := types.GetTenantID(ctx)
	// If tenant ID is in context, add it to the query
	if tenantID != "" {
		query = query.Where(entUser.TenantID(tenantID))
	}

	user, err := query.Only(ctx)
	if err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).
				WithHint("User not found with the provided email").
				WithReportableDetails(map[string]interface{}{
					"email": emailutil.MaskAddress(email),
				}).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).
			WithHint("Failed to retrieve user by email").
			WithReportableDetails(map[string]interface{}{
				"email": emailutil.MaskAddress(email),
			}).
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domainUser.FromEnt(user), nil
}

// ListByFilter retrieves users by filter with pagination
func (r *userRepository) ListByFilter(ctx context.Context, filter *types.UserFilter) ([]*domainUser.User, int64, error) {
	// Get tenant ID from context
	tenantID, ok := ctx.Value(types.CtxTenantID).(string)
	if !ok {
		return nil, 0, ierr.NewError("tenant ID not found in context").
			WithHint("Authentication context is missing tenant ID").
			Mark(ierr.ErrValidation)
	}

	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "user", "list_by_filter", map[string]interface{}{
		"tenant_id": tenantID,
		"filter":    filter,
	})
	defer FinishSpan(span)

	client := r.client.Reader(ctx)
	query := client.User.
		Query().
		Where(
			entUser.TenantID(tenantID),
			entUser.Status(string(types.StatusPublished)),
		)

	// Apply type filter
	if filter.Type != nil && *filter.Type != "" {
		query = query.Where(entUser.Type(string(*filter.Type)))
	}

	// Apply user IDs filter
	if len(filter.UserIDs) > 0 {
		query = query.Where(entUser.IDIn(filter.UserIDs...))
	}

	// Note: Roles filter is not supported at database level for JSON arrays
	// Filter roles in-memory if needed

	// Get total count before pagination
	total, err := query.Count(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, 0, ierr.WithError(err).
			WithHint("Failed to count users").
			WithReportableDetails(map[string]interface{}{
				"tenant_id": tenantID,
			}).
			Mark(ierr.ErrDatabase)
	}

	// Apply pagination
	if filter.Limit != nil {
		query = query.Limit(int(*filter.Limit))
	}
	if filter.Offset != nil {
		query = query.Offset(int(*filter.Offset))
	}

	// Apply sorting
	if len(filter.Sort) > 0 {
		for _, sort := range filter.Sort {
			switch sort.Field {
			case "created_at":
				if sort.Direction == types.SortDirectionDesc {
					query = query.Order(ent.Desc(entUser.FieldCreatedAt))
				} else {
					query = query.Order(ent.Asc(entUser.FieldCreatedAt))
				}
			case "email":
				if sort.Direction == types.SortDirectionDesc {
					query = query.Order(ent.Desc(entUser.FieldEmail))
				} else {
					query = query.Order(ent.Asc(entUser.FieldEmail))
				}
			case "type":
				if sort.Direction == types.SortDirectionDesc {
					query = query.Order(ent.Desc(entUser.FieldType))
				} else {
					query = query.Order(ent.Asc(entUser.FieldType))
				}
			}
		}
	} else {
		// Default sort by created_at desc
		query = query.Order(ent.Desc(entUser.FieldCreatedAt))
	}

	users, err := query.All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, 0, ierr.WithError(err).
			WithHint("Failed to list users by filter").
			WithReportableDetails(map[string]interface{}{
				"tenant_id": tenantID,
			}).
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	domainUsers := make([]*domainUser.User, len(users))
	for i, u := range users {
		domainUsers[i] = domainUser.FromEnt(u)
	}

	return domainUsers, int64(total), nil
}

// Users are scoped to a tenant (not to an environment), so the cache key is
// keyed by tenant + user ID only, mirroring the GetByID query filter.
func (r *userRepository) SetCache(ctx context.Context, user *domainUser.User) {
	if inTransaction(ctx, r.client) {
		return
	}
	span, ctx := cache.StartRedisCacheSpan(ctx, "user", "set", map[string]interface{}{
		"user_id": user.ID,
	})
	defer cache.FinishSpan(span)

	cacheKey := cache.GenerateKey(nil, cache.PrefixUser, types.GetTenantID(ctx), user.ID)
	r.redisCache.Set(ctx, cacheKey, user, cache.ExpiryDefaultRedis)
}

func (r *userRepository) GetCache(ctx context.Context, id string) *domainUser.User {
	if inTransaction(ctx, r.client) {
		return nil
	}
	span, ctx := cache.StartRedisCacheSpan(ctx, "user", "get", map[string]interface{}{
		"user_id": id,
	})
	defer cache.FinishSpan(span)

	cacheKey := cache.GenerateKey(nil, cache.PrefixUser, types.GetTenantID(ctx), id)
	value, found := r.redisCache.Get(ctx, cacheKey)
	if !found {
		return nil
	}
	u, ok := cache.UnmarshalCacheValue[domainUser.User](value)
	if !ok {
		return nil
	}
	return u
}

func (r *userRepository) DeleteCache(ctx context.Context, id string) {
	cacheKey := cache.GenerateKey(nil, cache.PrefixUser, types.GetTenantID(ctx), id)
	afterCommit(ctx, func() {
		span, spanCtx := cache.StartRedisCacheSpan(ctx, "user", "delete", map[string]interface{}{
			"user_id": id,
		})
		defer cache.FinishSpan(span)

		r.redisCache.Delete(spanCtx, cacheKey)
	})
}
