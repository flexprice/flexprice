package ent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/connection"
	"github.com/flexprice/flexprice/ent/predicate"
	"github.com/flexprice/flexprice/ent/schema"
	"github.com/flexprice/flexprice/internal/cache"
	domainConnection "github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/dsl"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/lib/pq"
	"github.com/samber/lo"
)

const connectionPrimaryKey = "connections_pkey"

// connectionOwnerProviderOld is the owner index's name between migrations 20261222110000, which renames it, and
// 20261222110020, which drops it; until then it still refuses a second connection per owner and provider.
const connectionOwnerProviderOld = schema.ConnectionOwnerProviderUnique + "_old"

// isOwnerProviderConflict reports a unique violation of the per-owner provider index, under either name.
func isOwnerProviderConflict(constraint string) bool {
	return constraint == schema.ConnectionOwnerProviderUnique || constraint == connectionOwnerProviderOld
}

type connectionRepository struct {
	client     postgres.IClient
	log        *logger.Logger
	queryOpts  ConnectionQueryOptions
	redisCache cache.RedisCache
}

func NewConnectionRepository(client postgres.IClient, log *logger.Logger, redisCache cache.RedisCache) domainConnection.Repository {
	return &connectionRepository{
		client:     client,
		log:        log,
		queryOpts:  ConnectionQueryOptions{},
		redisCache: redisCache,
	}
}

func (r *connectionRepository) Create(ctx context.Context, c *domainConnection.Connection) error {
	client := r.client.Writer(ctx)

	// The name is left out: a mailbox connection is named after its email address.
	r.log.Debug(ctx, "creating connection",
		"connection_id", c.ID,
		"tenant_id", c.TenantID,
	)

	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "connection", "create", map[string]interface{}{
		"connection_id": c.ID,
	})
	defer FinishSpan(span)

	// Set environment ID from context if not already set
	if c.EnvironmentID == "" {
		c.EnvironmentID = types.GetEnvironmentID(ctx)
	}

	// Convert structured encrypted secret data to map format for database storage
	encryptedSecretDataMap := convertConnectionMetadataToMap(c.EncryptedSecretData, c.ProviderType)

	connection, err := client.Connection.Create().
		SetID(c.ID).
		SetTenantID(c.TenantID).
		SetName(c.Name).
		SetProviderType(string(c.ProviderType)).
		SetEncryptedSecretData(encryptedSecretDataMap).
		SetMetadata(c.Metadata).
		SetSyncConfig(c.SyncConfig).
		SetNillableBillingEntityID(c.BillingEntityID).
		SetStatus(string(c.Status)).
		SetCreatedAt(c.CreatedAt).
		SetUpdatedAt(c.UpdatedAt).
		SetCreatedBy(c.CreatedBy).
		SetUpdatedBy(c.UpdatedBy).
		SetEnvironmentID(c.EnvironmentID).
		Save(ctx)

	if err != nil {
		SetSpanError(span, err)

		if ent.IsConstraintError(err) {
			hint := "Failed to create connection"
			var pqErr *pq.Error
			if errors.As(err, &pqErr) {
				switch {
				case pqErr.Constraint == connectionPrimaryKey:
					hint = "A connection with this id already exists"
				case isOwnerProviderConflict(pqErr.Constraint):
					hint = fmt.Sprintf("A published connection for provider '%s' already exists for this billing entity", c.ProviderType)
				}
			}
			return ierr.WithError(err).
				WithHint(hint).
				WithReportableDetails(map[string]any{
					"connection_id": c.ID,
					"name":          c.Name,
					"provider_type": c.ProviderType,
				}).
				Mark(ierr.ErrAlreadyExists)
		}
		return ierr.WithError(err).
			WithHint("Failed to create connection").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	*c = *domainConnection.FromEnt(connection)
	r.deleteAllPublishedCache(ctx)
	return nil
}

// Get is used for providers that support multiple connections per environment.
// this method returns the connection by the given connection ID.
func (r *connectionRepository) Get(ctx context.Context, id string) (*domainConnection.Connection, error) {
	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "connection", "get", map[string]interface{}{
		"connection_id": id,
	})
	defer FinishSpan(span)

	// Try to get from cache first
	if cachedConnection := r.GetCache(ctx, id); cachedConnection != nil {
		return cachedConnection, nil
	}

	client := r.client.Reader(ctx)
	r.log.Debug(ctx, "getting connection", "connection_id", id)

	c, err := client.Connection.Query().
		Where(
			connection.ID(id),
			connection.TenantID(types.GetTenantID(ctx)),
			connection.EnvironmentID(types.GetEnvironmentID(ctx)),
			connection.Status(string(types.StatusPublished)),
		).
		Only(ctx)

	if err != nil {
		SetSpanError(span, err)

		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).
				WithHintf("Connection with ID %s was not found", id).
				WithReportableDetails(map[string]any{
					"connection_id": id,
				}).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).
			WithHint("Failed to get connection").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	domainConn := domainConnection.FromEnt(c)

	// Cache the result
	r.SetCache(ctx, domainConn)

	return domainConn, nil
}

// GetByProvider is used for providers that does not support multiple connections per environment.
// this method returns the first result only and should NOT be used if the provider supports multiple connections per environment.
func (r *connectionRepository) GetByProvider(ctx context.Context, provider types.SecretProvider) (*domainConnection.Connection, error) {
	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "connection", "get_by_provider", map[string]interface{}{
		"provider_type": provider,
	})
	defer FinishSpan(span)

	r.log.Debug(ctx, "getting connection by provider",
		"provider_type", provider)

	notFound := ierr.NewError("connection not found").
		WithHintf("Connection with provider %s was not found in this environment", provider).
		Mark(ierr.ErrNotFound)

	connections, err := r.ListAllPublished(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, err
	}

	isProvider := func(c *domainConnection.Connection) bool { return c.ProviderType == provider }
	if c, ok := lo.Find(domainConnection.InScope(ctx, connections), isProvider); ok {
		SetSpanSuccess(span)
		return c, nil
	}

	if lo.ContainsBy(connections, isProvider) {
		r.log.Info(ctx, "no connection for billing entity",
			"tenant_id", types.GetTenantID(ctx),
			"billing_entity_id", types.GetBillingEntityID(ctx),
			"provider_type", provider)
	}

	SetSpanError(span, notFound)
	return nil, notFound
}

// ListPublishedByProvider returns every published connection for a provider across all tenants and
// environments. It intentionally skips the tenant and environment filters that List applies, so a
// scheduled job running without a tenant context can discover the connections to process; the
// caller sets tenant/environment context from each returned connection before using it.
func (r *connectionRepository) ListPublishedByProvider(ctx context.Context, provider types.SecretProvider) ([]*domainConnection.Connection, error) {
	span := StartRepositorySpan(ctx, "connection", "list_published_by_provider", map[string]interface{}{
		"provider_type": provider,
	})
	defer FinishSpan(span)

	connections, err := r.client.Reader(ctx).Connection.Query().
		Where(
			connection.ProviderType(string(provider)),
			connection.Status(string(types.StatusPublished)),
		).
		All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list connections by provider").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)

	result := make([]*domainConnection.Connection, 0, len(connections))
	for _, c := range connections {
		result = append(result, domainConnection.FromEnt(c))
	}
	return result, nil
}

// ListAllPublished returns every published connection for the tenant/environment in ctx, across
// all providers. Read-through/write-through cached as a single list entry, since callers use this
// to check "is provider X connected" before dispatching work rather than to read one connection.
func (r *connectionRepository) ListAllPublished(ctx context.Context) ([]*domainConnection.Connection, error) {
	span, ctx := cache.StartRedisCacheSpan(ctx, "connection", "list_all_published", nil)
	defer cache.FinishSpan(span)

	cacheKey := cache.GenerateKey(ctx, cache.PrefixPublishedConnections)
	if value, found := r.redisCache.Get(ctx, cacheKey); found {
		if connections, ok := cache.UnmarshalCacheValue[[]*domainConnection.Connection](value); ok {
			return *connections, nil
		}
	}

	connections, err := r.List(ctx, types.NewNoLimitConnectionFilter())
	if err != nil {
		return nil, err
	}

	r.redisCache.Set(ctx, cacheKey, connections, cache.ExpiryDefaultRedis)
	return connections, nil
}

func (r *connectionRepository) ListPublishedInScope(ctx context.Context) ([]*domainConnection.Connection, error) {
	connections, err := r.ListAllPublished(ctx)
	if err != nil {
		return nil, err
	}
	return domainConnection.InScope(ctx, connections), nil
}

func (r *connectionRepository) List(ctx context.Context, filter *types.ConnectionFilter) ([]*domainConnection.Connection, error) {
	client := r.client.Reader(ctx)

	query := client.Connection.Query()
	query = r.queryOpts.ApplyTenantFilter(ctx, query)
	query = r.queryOpts.ApplyEnvironmentFilter(ctx, query)
	query = r.queryOpts.ApplyStatusFilter(query, string(types.StatusPublished))

	query, err := r.queryOpts.applyEntityQueryOptions(ctx, filter, query)
	if err != nil {
		return nil, err
	}

	connections, err := query.All(ctx)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to list connections").
			Mark(ierr.ErrDatabase)
	}

	var result []*domainConnection.Connection
	for _, c := range connections {
		result = append(result, domainConnection.FromEnt(c))
	}

	return result, nil
}

// convertConnectionMetadataToMap converts structured encrypted secret data to map format for database storage
func convertConnectionMetadataToMap(encryptedSecretData types.ConnectionMetadata, providerType types.SecretProvider) map[string]interface{} {
	switch providerType {
	case types.SecretProviderStripe:
		if encryptedSecretData.Stripe != nil {
			return map[string]interface{}{
				"publishable_key": encryptedSecretData.Stripe.PublishableKey,
				"secret_key":      encryptedSecretData.Stripe.SecretKey,
				"webhook_secret":  encryptedSecretData.Stripe.WebhookSecret,
				"account_id":      encryptedSecretData.Stripe.AccountID,
			}
		}
	case types.SecretProviderS3:
		if encryptedSecretData.S3 != nil {
			result := map[string]interface{}{
				"aws_access_key_id":     encryptedSecretData.S3.AWSAccessKeyID,
				"aws_secret_access_key": encryptedSecretData.S3.AWSSecretAccessKey,
			}
			// Add session token if present (for temporary credentials)
			if encryptedSecretData.S3.AWSSessionToken != "" {
				result["aws_session_token"] = encryptedSecretData.S3.AWSSessionToken
			}
			return result
		}
	case types.SecretProviderHubSpot:
		if encryptedSecretData.HubSpot != nil {
			result := map[string]interface{}{
				"access_token":  encryptedSecretData.HubSpot.AccessToken,
				"client_secret": encryptedSecretData.HubSpot.ClientSecret,
			}
			// Add app_id if present
			if encryptedSecretData.HubSpot.AppID != "" {
				result["app_id"] = encryptedSecretData.HubSpot.AppID
			}
			return result
		}
	case types.SecretProviderChargebee:
		if encryptedSecretData.Chargebee != nil {
			result := map[string]interface{}{
				"site":    encryptedSecretData.Chargebee.Site,
				"api_key": encryptedSecretData.Chargebee.APIKey,
			}
			// Add webhook_secret if present
			if encryptedSecretData.Chargebee.WebhookSecret != "" {
				result["webhook_secret"] = encryptedSecretData.Chargebee.WebhookSecret
			}
			// Add webhook_username if present
			if encryptedSecretData.Chargebee.WebhookUsername != "" {
				result["webhook_username"] = encryptedSecretData.Chargebee.WebhookUsername
			}
			// Add webhook_password if present
			if encryptedSecretData.Chargebee.WebhookPassword != "" {
				result["webhook_password"] = encryptedSecretData.Chargebee.WebhookPassword
			}
			if encryptedSecretData.Chargebee.GatewayAccountID != "" {
				result["gateway_account_id"] = encryptedSecretData.Chargebee.GatewayAccountID
			}
			return result
		}
	case types.SecretProviderRazorpay:
		if encryptedSecretData.Razorpay != nil {
			result := map[string]interface{}{
				"key_id":     encryptedSecretData.Razorpay.KeyID,
				"secret_key": encryptedSecretData.Razorpay.SecretKey,
			}
			// Add webhook_secret if present (optional)
			if encryptedSecretData.Razorpay.WebhookSecret != "" {
				result["webhook_secret"] = encryptedSecretData.Razorpay.WebhookSecret
			}
			return result
		}
	case types.SecretProviderQuickBooks:
		if encryptedSecretData.QuickBooks != nil {
			result := map[string]interface{}{
				"client_id":     encryptedSecretData.QuickBooks.ClientID,
				"client_secret": encryptedSecretData.QuickBooks.ClientSecret,
				"realm_id":      encryptedSecretData.QuickBooks.RealmID,
				"environment":   encryptedSecretData.QuickBooks.Environment,
			}
			if encryptedSecretData.QuickBooks.OAuthSessionData != "" {
				result["oauth_session_data"] = encryptedSecretData.QuickBooks.OAuthSessionData
			}
			if encryptedSecretData.QuickBooks.AuthCode != "" {
				result["auth_code"] = encryptedSecretData.QuickBooks.AuthCode
			}
			if encryptedSecretData.QuickBooks.RedirectURI != "" {
				result["redirect_uri"] = encryptedSecretData.QuickBooks.RedirectURI
			}
			if encryptedSecretData.QuickBooks.AccessToken != "" {
				result["access_token"] = encryptedSecretData.QuickBooks.AccessToken
			}
			if encryptedSecretData.QuickBooks.RefreshToken != "" {
				result["refresh_token"] = encryptedSecretData.QuickBooks.RefreshToken
			}
			if encryptedSecretData.QuickBooks.IncomeAccountID != "" {
				result["income_account_id"] = encryptedSecretData.QuickBooks.IncomeAccountID
			}
			if encryptedSecretData.QuickBooks.WebhookVerifierToken != "" {
				result["webhook_verifier_token"] = encryptedSecretData.QuickBooks.WebhookVerifierToken
			}
			return result
		}
	case types.SecretProviderNomod:
		if encryptedSecretData.Nomod != nil {
			data := map[string]interface{}{
				"api_key": encryptedSecretData.Nomod.APIKey,
			}
			if encryptedSecretData.Nomod.WebhookSecret != "" {
				data["webhook_secret"] = encryptedSecretData.Nomod.WebhookSecret
			}
			return data
		}
	case types.SecretProviderMoyasar:
		if encryptedSecretData.Moyasar != nil {
			data := map[string]interface{}{
				"secret_key": encryptedSecretData.Moyasar.SecretKey,
			}
			if encryptedSecretData.Moyasar.PublishableKey != "" {
				data["publishable_key"] = encryptedSecretData.Moyasar.PublishableKey
			}
			if encryptedSecretData.Moyasar.WebhookSecret != "" {
				data["webhook_secret"] = encryptedSecretData.Moyasar.WebhookSecret
			}
			return data
		}
	case types.SecretProviderPaddle:
		if encryptedSecretData.Paddle != nil {
			data := map[string]interface{}{
				"api_key": encryptedSecretData.Paddle.APIKey,
			}
			if encryptedSecretData.Paddle.WebhookSecret != "" {
				data["webhook_secret"] = encryptedSecretData.Paddle.WebhookSecret
			}
			if encryptedSecretData.Paddle.ClientSideToken != "" {
				data["client_side_token"] = encryptedSecretData.Paddle.ClientSideToken
			}
			return data
		}
	case types.SecretProviderWhop:
		if encryptedSecretData.Whop != nil {
			data := map[string]interface{}{
				"api_key":    encryptedSecretData.Whop.APIKey,
				"company_id": encryptedSecretData.Whop.CompanyID,
			}
			if encryptedSecretData.Whop.ProductID != "" {
				data["product_id"] = encryptedSecretData.Whop.ProductID
			}
			if encryptedSecretData.Whop.WebhookSecret != "" {
				data["webhook_secret"] = encryptedSecretData.Whop.WebhookSecret
			}
			return data
		}
	case types.SecretProviderTabs:
		if encryptedSecretData.Tabs != nil {
			return map[string]interface{}{
				"api_key": encryptedSecretData.Tabs.APIKey,
			}
		}
	case types.SecretProviderAWSMarketplace:
		if encryptedSecretData.AWSMarketplace != nil {
			return map[string]interface{}{
				"role_arn":    encryptedSecretData.AWSMarketplace.RoleArn,
				"external_id": encryptedSecretData.AWSMarketplace.ExternalID,
			}
		}
	case types.SecretProviderGCPMarketplace:
		if encryptedSecretData.GCPMarketplace != nil {
			return map[string]interface{}{
				"credentials_json": encryptedSecretData.GCPMarketplace.CredentialsJSON,
			}
		}
	case types.SecretProviderAzureMarketplace:
		if encryptedSecretData.AzureMarketplace != nil {
			return map[string]interface{}{
				"tenant_id":     encryptedSecretData.AzureMarketplace.TenantID,
				"client_id":     encryptedSecretData.AzureMarketplace.ClientID,
				"client_secret": encryptedSecretData.AzureMarketplace.ClientSecret,
			}
		}
	case types.SecretProviderZohoBooks:
		if encryptedSecretData.ZohoBooks != nil {
			result := map[string]interface{}{
				"client_id":       encryptedSecretData.ZohoBooks.ClientID,
				"client_secret":   encryptedSecretData.ZohoBooks.ClientSecret,
				"organization_id": encryptedSecretData.ZohoBooks.OrganizationID,
			}
			if encryptedSecretData.ZohoBooks.RefreshToken != "" {
				result["refresh_token"] = encryptedSecretData.ZohoBooks.RefreshToken
			}
			if encryptedSecretData.ZohoBooks.AccessToken != "" {
				result["access_token"] = encryptedSecretData.ZohoBooks.AccessToken
			}
			if encryptedSecretData.ZohoBooks.AuthCode != "" {
				result["auth_code"] = encryptedSecretData.ZohoBooks.AuthCode
			}
			if encryptedSecretData.ZohoBooks.RedirectURI != "" {
				result["redirect_uri"] = encryptedSecretData.ZohoBooks.RedirectURI
			}
			if encryptedSecretData.ZohoBooks.APIDomain != "" {
				result["api_domain"] = encryptedSecretData.ZohoBooks.APIDomain
			}
			if encryptedSecretData.ZohoBooks.AccountsURL != "" {
				result["accounts_server"] = encryptedSecretData.ZohoBooks.AccountsURL
			}
			if encryptedSecretData.ZohoBooks.Location != "" {
				result["location"] = encryptedSecretData.ZohoBooks.Location
			}
			if encryptedSecretData.ZohoBooks.OrganizationName != "" {
				result["organization_name"] = encryptedSecretData.ZohoBooks.OrganizationName
			}
			if encryptedSecretData.ZohoBooks.Scopes != "" {
				result["scopes"] = encryptedSecretData.ZohoBooks.Scopes
			}
			if encryptedSecretData.ZohoBooks.AccessTokenExpiresAt != "" {
				result["access_token_expires_at"] = encryptedSecretData.ZohoBooks.AccessTokenExpiresAt
			}
			if encryptedSecretData.ZohoBooks.OAuthSessionData != "" {
				result["oauth_session_data"] = encryptedSecretData.ZohoBooks.OAuthSessionData
			}
			if encryptedSecretData.ZohoBooks.WebhookSecret != "" {
				result["webhook_secret"] = encryptedSecretData.ZohoBooks.WebhookSecret
			}
			return result
		}
	case types.SecretProviderNylas:
		if encryptedSecretData.Nylas != nil {
			return map[string]interface{}{"grant_id": encryptedSecretData.Nylas.GrantID}
		}
	default:
		// For other providers or unknown types, use generic format
		if encryptedSecretData.Generic != nil {
			return encryptedSecretData.Generic.Data
		}
	}
	return make(map[string]interface{})
}

func (r *connectionRepository) Count(ctx context.Context, filter *types.ConnectionFilter) (int, error) {
	client := r.client.Reader(ctx)

	query := client.Connection.Query()
	query = r.queryOpts.ApplyTenantFilter(ctx, query)
	query = r.queryOpts.ApplyEnvironmentFilter(ctx, query)
	query = r.queryOpts.ApplyStatusFilter(query, string(types.StatusPublished))

	query, err := r.queryOpts.applyEntityQueryOptions(ctx, filter, query)
	if err != nil {
		return 0, err
	}

	count, err := query.Count(ctx)
	if err != nil {
		return 0, ierr.WithError(err).
			WithHint("Failed to count connections").
			Mark(ierr.ErrDatabase)
	}

	return count, nil
}

func (r *connectionRepository) Update(ctx context.Context, c *domainConnection.Connection) error {
	client := r.client.Writer(ctx)

	r.log.Debug(ctx, "updating connection",
		"connection_id", c.ID,
		"tenant_id", c.TenantID,
	)

	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "connection", "update", map[string]interface{}{
		"connection_id": c.ID,
	})
	defer FinishSpan(span)

	// Convert structured encrypted secret data to map format for database storage
	encryptedSecretDataMap := convertConnectionMetadataToMap(c.EncryptedSecretData, c.ProviderType)

	connection, err := client.Connection.UpdateOneID(c.ID).
		Where(
			connection.TenantID(c.TenantID),
			connection.EnvironmentID(c.EnvironmentID),
		).
		SetName(c.Name).
		SetEncryptedSecretData(encryptedSecretDataMap).
		SetMetadata(c.Metadata).
		SetSyncConfig(c.SyncConfig).
		SetUpdatedAt(c.UpdatedAt).
		SetUpdatedBy(c.UpdatedBy).
		Save(ctx)

	if err != nil {
		SetSpanError(span, err)

		if ent.IsNotFound(err) {
			return ierr.WithError(err).
				WithHintf("Connection with ID %s was not found", c.ID).
				WithReportableDetails(map[string]any{
					"connection_id": c.ID,
				}).
				Mark(ierr.ErrNotFound)
		}

		return ierr.WithError(err).
			WithHint("Failed to update connection").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	*c = *domainConnection.FromEnt(connection)

	// Invalidate cache to ensure fresh data on next read
	afterCommit(ctx, func() { r.DeleteCache(ctx, c) })
	r.deleteAllPublishedCache(ctx)

	return nil
}

func (r *connectionRepository) UpdateBillingEntity(ctx context.Context, c *domainConnection.Connection) error {
	span := StartRepositorySpan(ctx, "connection", "update_billing_entity", map[string]interface{}{
		"connection_id": c.ID,
	})
	defer FinishSpan(span)

	updated, err := r.client.Writer(ctx).Connection.UpdateOneID(c.ID).
		Where(
			connection.TenantID(c.TenantID),
			connection.EnvironmentID(c.EnvironmentID),
		).
		SetNillableBillingEntityID(c.BillingEntityID).
		SetUpdatedAt(c.UpdatedAt).
		SetUpdatedBy(c.UpdatedBy).
		Save(ctx)
	if err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return ierr.WithError(err).
				WithHintf("Connection with ID %s was not found", c.ID).
				WithReportableDetails(map[string]any{"connection_id": c.ID}).
				Mark(ierr.ErrNotFound)
		}
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && isOwnerProviderConflict(pqErr.Constraint) {
			return ierr.WithError(err).
				WithHintf("A published connection for provider '%s' already exists for this billing entity", c.ProviderType).
				WithReportableDetails(map[string]any{
					"connection_id":     c.ID,
					"billing_entity_id": lo.FromPtr(c.BillingEntityID),
					"provider_type":     c.ProviderType,
				}).
				Mark(ierr.ErrAlreadyExists)
		}
		return ierr.WithError(err).
			WithHint("Failed to update connection billing entity").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	*c = *domainConnection.FromEnt(updated)
	afterCommit(ctx, func() { r.DeleteCache(ctx, c) })
	r.deleteAllPublishedCache(ctx)
	return nil
}

func (r *connectionRepository) PatchMetadata(ctx context.Context, c *domainConnection.Connection, patch map[string]interface{}, secret *types.ConnectionMetadata) error {
	span, ctx := startRepositorySpanWithContext(ctx, "connection", "patch_metadata", map[string]interface{}{"connection_id": c.ID})
	defer FinishSpan(span)

	patchJSON, err := json.Marshal(patch)
	if err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).WithHint("Failed to update connection").Mark(ierr.ErrValidation)
	}
	var secretJSON []byte
	if secret != nil {
		if secretJSON, err = json.Marshal(convertConnectionMetadataToMap(*secret, c.ProviderType)); err != nil {
			SetSpanError(span, err)
			return ierr.WithError(err).WithHint("Failed to update connection").Mark(ierr.ErrValidation)
		}
	}
	rows, err := r.client.Writer(ctx).QueryContext(ctx, `
		UPDATE connections
		SET metadata = coalesce(metadata, '{}'::jsonb) || $1::jsonb,
		    encrypted_secret_data = coalesce($2::jsonb, encrypted_secret_data),
		    updated_at = now(), updated_by = $3
		WHERE id = $4 AND tenant_id = $5 AND environment_id = $6 AND status = 'published'
		RETURNING metadata`,
		string(patchJSON), nullableJSON(secretJSON), types.GetUserID(ctx), c.ID, c.TenantID, c.EnvironmentID)
	if err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).WithHint("Failed to update connection").Mark(ierr.ErrDatabase)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			SetSpanError(span, err)
			return ierr.WithError(err).WithHint("Failed to update connection").Mark(ierr.ErrDatabase)
		}
		err := ierr.NewError("connection not found").
			WithHintf("Connection with ID %s was not found", c.ID).
			Mark(ierr.ErrNotFound)
		SetSpanError(span, err)
		return err
	}
	var stored []byte
	if err := rows.Scan(&stored); err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).WithHint("Failed to update connection").Mark(ierr.ErrDatabase)
	}
	metadata := map[string]interface{}{}
	if err := json.Unmarshal(stored, &metadata); err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).WithHint("Failed to read connection metadata").Mark(ierr.ErrDatabase)
	}
	c.Metadata = metadata
	if secret != nil {
		c.EncryptedSecretData = *secret
	}
	SetSpanSuccess(span)
	afterCommit(ctx, func() { r.DeleteCache(ctx, c) })
	r.deleteAllPublishedCache(ctx)
	return nil
}

// nullableJSON passes an empty document as SQL NULL.
func nullableJSON(b []byte) interface{} {
	if len(b) == 0 {
		return nil
	}
	return string(b)
}

func (r *connectionRepository) Delete(ctx context.Context, c *domainConnection.Connection) error {
	client := r.client.Writer(ctx)

	r.log.Debug(ctx, "deleting connection",
		"connection_id", c.ID,
		"tenant_id", c.TenantID,
	)

	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "connection", "delete", map[string]interface{}{
		"connection_id": c.ID,
	})
	defer FinishSpan(span)

	_, err := client.Connection.Update().
		Where(
			connection.ID(c.ID),
			connection.TenantID(c.TenantID),
			connection.EnvironmentID(c.EnvironmentID),
		).
		SetStatus(string(types.StatusArchived)).
		SetUpdatedAt(c.UpdatedAt).
		SetUpdatedBy(c.UpdatedBy).
		Save(ctx)

	if err != nil {
		SetSpanError(span, err)

		if ent.IsNotFound(err) {
			return ierr.WithError(err).
				WithHintf("Connection with ID %s was not found", c.ID).
				WithReportableDetails(map[string]any{
					"connection_id": c.ID,
				}).
				Mark(ierr.ErrNotFound)
		}
		return ierr.WithError(err).
			WithHint("Failed to delete connection").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	afterCommit(ctx, func() { r.DeleteCache(ctx, c) })
	r.deleteAllPublishedCache(ctx)
	return nil
}

// ConnectionQuery type alias for better readability
type ConnectionQuery = *ent.ConnectionQuery

// ConnectionQueryOptions implements BaseQueryOptions for connection queries
type ConnectionQueryOptions struct{}

func (o ConnectionQueryOptions) ApplyTenantFilter(ctx context.Context, query ConnectionQuery) ConnectionQuery {
	return query.Where(connection.TenantIDEQ(types.GetTenantID(ctx)))
}

func (o ConnectionQueryOptions) ApplyEnvironmentFilter(ctx context.Context, query ConnectionQuery) ConnectionQuery {
	environmentID := types.GetEnvironmentID(ctx)
	if environmentID != "" {
		return query.Where(connection.EnvironmentIDEQ(environmentID))
	}
	return query
}

func (o ConnectionQueryOptions) ApplyStatusFilter(query ConnectionQuery, status string) ConnectionQuery {
	if status == "" {
		return query.Where(connection.StatusEQ(string(types.StatusPublished)))
	}
	return query.Where(connection.Status(status))
}

func (o ConnectionQueryOptions) ApplySortFilter(query ConnectionQuery, field string, order string) ConnectionQuery {
	if field != "" {
		if order == types.OrderDesc {
			query = query.Order(ent.Desc(o.GetFieldName(field)))
		} else {
			query = query.Order(ent.Asc(o.GetFieldName(field)))
		}
	}
	return query
}

func (o ConnectionQueryOptions) ApplyPaginationFilter(query ConnectionQuery, limit int, offset int) ConnectionQuery {
	if limit > 0 {
		query = query.Limit(limit)
	}
	if offset > 0 {
		query = query.Offset(offset)
	}
	return query
}

// GetFieldName returns the ent field name for connection; delegates to ent's ValidColumn so new schema fields are supported automatically.
func (o ConnectionQueryOptions) GetFieldName(field string) string {
	if connection.ValidColumn(field) {
		return field
	}
	return ""
}

func (o ConnectionQueryOptions) GetFieldResolver(field string) (string, error) {
	fieldName := o.GetFieldName(field)
	if fieldName == "" {
		return "", ierr.NewErrorf("unknown field name '%s' in connection query", field).
			Mark(ierr.ErrValidation)
	}
	return fieldName, nil
}

func (o ConnectionQueryOptions) applyEntityQueryOptions(_ context.Context, f *types.ConnectionFilter, query ConnectionQuery) (ConnectionQuery, error) {
	var err error
	if f == nil {
		return query, nil
	}

	if f.ProviderType != "" {
		query = query.Where(connection.ProviderTypeEQ(string(f.ProviderType)))
	}

	if len(f.ConnectionIDs) > 0 {
		query = query.Where(connection.IDIn(f.ConnectionIDs...))
	}

	if f.BillingEntityID != "" {
		query = query.Where(connection.BillingEntityID(f.BillingEntityID))
	}

	if f.Filters != nil {
		query, err = dsl.ApplyFilters[ConnectionQuery, predicate.Connection](
			query,
			f.Filters,
			o.GetFieldResolver,
			func(p dsl.Predicate) predicate.Connection { return predicate.Connection(p) },
		)
		if err != nil {
			return nil, err
		}
	}

	// Apply sorts using the generic function
	if f.Sort != nil {
		query, err = dsl.ApplySorts[ConnectionQuery, connection.OrderOption](
			query,
			f.Sort,
			o.GetFieldResolver,
			func(o dsl.OrderFunc) connection.OrderOption { return connection.OrderOption(o) },
		)
		if err != nil {
			return nil, err
		}
	}

	return query, nil
}

func (r *connectionRepository) SetCache(ctx context.Context, connection *domainConnection.Connection) {
	span, ctx := cache.StartRedisCacheSpan(ctx, "connection", "set", map[string]interface{}{
		"connection_id": connection.ID,
	})
	defer cache.FinishSpan(span)

	cacheKey := cache.GenerateKey(ctx, cache.PrefixConnection, connection.ID)
	r.redisCache.Set(ctx, cacheKey, connection, cache.ExpiryDefaultRedis)
}

func (r *connectionRepository) GetCache(ctx context.Context, id string) *domainConnection.Connection {
	span, ctx := cache.StartRedisCacheSpan(ctx, "connection", "get", map[string]interface{}{
		"connection_id": id,
	})
	defer cache.FinishSpan(span)

	cacheKey := cache.GenerateKey(ctx, cache.PrefixConnection, id)
	value, found := r.redisCache.Get(ctx, cacheKey)
	if !found {
		return nil
	}
	c, ok := cache.UnmarshalCacheValue[domainConnection.Connection](value)
	if !ok {
		return nil
	}
	return c
}

func (r *connectionRepository) DeleteCache(ctx context.Context, connection *domainConnection.Connection) {
	span, ctx := cache.StartRedisCacheSpan(ctx, "connection", "delete", map[string]interface{}{
		"connection_id": connection.ID,
	})
	defer cache.FinishSpan(span)

	cacheKey := cache.GenerateKey(ctx, cache.PrefixConnection, connection.ID)
	r.redisCache.Delete(ctx, cacheKey)
}

// deleteAllPublishedCache invalidates the cached ListAllPublished result for the tenant/environment
// in ctx. Called on any create/update/delete so a newly connected, updated, or disconnected
// integration is reflected immediately instead of waiting out the cache TTL.
func (r *connectionRepository) deleteAllPublishedCache(ctx context.Context) {
	afterCommit(ctx, func() {
		r.redisCache.Delete(ctx, cache.GenerateKey(ctx, cache.PrefixPublishedConnections))
	})
}

func (r *connectionRepository) HoldsGrantForShare(ctx context.Context, id, grantHash string) (bool, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "connection", "holds_grant_for_share", map[string]interface{}{"connection_id": id})
	defer FinishSpan(span)

	rows, err := r.client.Writer(ctx).QueryContext(ctx, `
		SELECT status = 'published' AND metadata->>'grant_hash' = $4 FROM connections
		WHERE id = $1 AND tenant_id = $2 AND environment_id = $3 FOR SHARE`,
		id, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), grantHash)
	if err != nil {
		SetSpanError(span, err)
		return false, ierr.WithError(err).WithHint("Failed to read the connection").Mark(ierr.ErrDatabase)
	}
	defer rows.Close()
	holds := false
	if rows.Next() {
		if err := rows.Scan(&holds); err != nil {
			SetSpanError(span, err)
			return false, ierr.WithError(err).WithHint("Failed to read the connection").Mark(ierr.ErrDatabase)
		}
	}
	if err := rows.Err(); err != nil {
		SetSpanError(span, err)
		return false, ierr.WithError(err).WithHint("Failed to read the connection").Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	return holds, nil
}

func (r *connectionRepository) HoldsGrantForUpdate(ctx context.Context, id, grantHash string) (bool, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "connection", "holds_grant_for_update", map[string]interface{}{"connection_id": id})
	defer FinishSpan(span)

	rows, err := r.client.Writer(ctx).QueryContext(ctx, `
		SELECT 1 FROM connections
		WHERE id = $1 AND tenant_id = $2 AND environment_id = $3 AND status = 'published' AND metadata->>'grant_hash' = $4
		FOR UPDATE`,
		id, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), grantHash)
	if err != nil {
		SetSpanError(span, err)
		return false, ierr.WithError(err).WithHint("Failed to lock the connection").Mark(ierr.ErrDatabase)
	}
	defer rows.Close()
	holds := rows.Next()
	if err := rows.Err(); err != nil {
		SetSpanError(span, err)
		return false, ierr.WithError(err).WithHint("Failed to lock the connection").Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	return holds, nil
}

// ListGrantHolders is a cross-tenant read, listed in AGENTS.md: the grant hash is the only scope a Nylas notification
// carries. It reads the writer, so a grant stored moments ago is found.
func (r *connectionRepository) ListGrantHolders(ctx context.Context, grantHash string) ([]*domainConnection.GrantHolder, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "connection", "list_grant_holders", nil)
	defer FinishSpan(span)

	rows, err := r.client.Writer(ctx).QueryContext(ctx, `
		SELECT id, tenant_id, environment_id FROM connections
		WHERE provider_type = 'nylas' AND status = 'published' AND metadata->>'grant_hash' = $1`,
		grantHash)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("Failed to find the mailbox").Mark(ierr.ErrDatabase)
	}
	var holders []*domainConnection.GrantHolder
	err = scanRows(rows, func() error {
		var h domainConnection.GrantHolder
		if err := rows.Scan(&h.ConnectionID, &h.TenantID, &h.EnvironmentID); err != nil {
			return err
		}
		holders = append(holders, &h)
		return nil
	})
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("Failed to find the mailbox").Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	return holders, nil
}

func (r *connectionRepository) FindPublishedMailbox(ctx context.Context, address string) (string, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "connection", "find_published_mailbox", nil)
	defer FinishSpan(span)

	rows, err := r.client.Writer(ctx).QueryContext(ctx, `
		SELECT id FROM connections
		WHERE tenant_id = $1 AND environment_id = $2 AND provider_type = 'nylas' AND status = 'published'
		  AND lower(metadata->>'email_address') = lower($3)
		LIMIT 1`, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), address)
	if err != nil {
		SetSpanError(span, err)
		return "", ierr.WithError(err).WithHint("Failed to check the mailbox").Mark(ierr.ErrDatabase)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			SetSpanError(span, err)
			return "", ierr.WithError(err).WithHint("Failed to check the mailbox").Mark(ierr.ErrDatabase)
		}
		SetSpanSuccess(span)
		return "", ierr.NewError("mailbox not connected").WithHint("No connection holds this mailbox").Mark(ierr.ErrNotFound)
	}
	var id string
	if err := rows.Scan(&id); err != nil {
		SetSpanError(span, err)
		return "", ierr.WithError(err).WithHint("Failed to check the mailbox").Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	return id, nil
}

// GrantHeldElsewhere deliberately spans tenants: Nylas issues one grant per mailbox per app, so a grant connected in
// two environments must not be revoked while either still holds it.
func (r *connectionRepository) GrantHeldElsewhere(ctx context.Context, connectionID, grantHash string) (bool, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "connection", "grant_held_elsewhere", map[string]interface{}{"connection_id": connectionID})
	defer FinishSpan(span)

	rows, err := r.client.Writer(ctx).QueryContext(ctx, `
		SELECT 1 FROM connections
		WHERE provider_type = 'nylas' AND status = 'published' AND metadata->>'grant_hash' = $1 AND id <> $2
		LIMIT 1`,
		grantHash, connectionID)
	if err != nil {
		SetSpanError(span, err)
		return false, ierr.WithError(err).WithHint("Failed to check the mailbox grant").Mark(ierr.ErrDatabase)
	}
	defer rows.Close()
	held := rows.Next()
	if err := rows.Err(); err != nil {
		SetSpanError(span, err)
		return false, ierr.WithError(err).WithHint("Failed to check the mailbox grant").Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	return held, nil
}
