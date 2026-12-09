package service

import (
	"context"
	"crypto/rand"
	"fmt"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/secret"
	"github.com/flexprice/flexprice/internal/domain/user"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/security"
	"github.com/flexprice/flexprice/internal/types"
)

// SecretService defines the interface for secret business logic
type SecretService interface {
	// API Key operations
	CreateAPIKey(ctx context.Context, req *dto.CreateAPIKeyRequest) (*secret.Secret, string, error)
	ListAPIKeys(ctx context.Context, filter *types.SecretFilter) (*dto.ListSecretsResponse, error)
	Delete(ctx context.Context, id string) error
	UpdateAPIKey(ctx context.Context, id string, req *dto.UpdateAPIKeyRequest) (*secret.Secret, error)

	// Integration operations
	CreateIntegration(ctx context.Context, req *dto.CreateIntegrationRequest) (*secret.Secret, error)
	ListIntegrations(ctx context.Context, filter *types.SecretFilter) (*dto.ListSecretsResponse, error)

	// Verification operations
	VerifyAPIKey(ctx context.Context, apiKey string) (*secret.Secret, error)
	getIntegrationCredentials(ctx context.Context, provider string) ([]map[string]string, error)

	ListLinkedIntegrations(ctx context.Context) ([]string, error)
}

type secretService struct {
	repo              secret.Repository
	userRepo          user.Repository
	encryptionService security.EncryptionService
	config            *config.Configuration
	logger            *logger.Logger
}

// NewSecretService creates a new secret service
func NewSecretService(
	repo secret.Repository,
	userRepo user.Repository,
	config *config.Configuration,
	logger *logger.Logger,
) SecretService {
	encryptionService, err := security.NewEncryptionService(config, logger)
	if err != nil {
		logger.Fatal(context.Background(), "failed to create encryption service", "error", err)
	}

	return &secretService{
		repo:              repo,
		userRepo:          userRepo,
		encryptionService: encryptionService,
		config:            config,
		logger:            logger,
	}
}

// Helper functions

// generatePrefix generates a prefix for an API key based on its type
func generatePrefix(keyType types.SecretType) string {
	switch keyType {
	case types.SecretTypePrivateKey:
		return "sk"
	case types.SecretTypePublishableKey:
		return "pk"
	default:
		return "key"
	}
}

// generateDisplayID generates a unique display ID for the secret
func generateDisplayID(apiKey string) string {
	return fmt.Sprintf("%s***%s", apiKey[:5], apiKey[len(apiKey)-2:])
}

// apiKeyAlphabet is Crockford base32. Each key character takes the low 5 bits of
// one CSPRNG byte, which is uniform because 256 is a multiple of 32.
const (
	apiKeyAlphabet   = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	apiKeyBodyLength = 26
)

// generateAPIKey returns 130 bits of CSPRNG output. Keys must not be ULIDs: a
// ULID minted in the same millisecond as the secret's object ID shares its
// timestamp and monotonic entropy, which the list endpoint exposes.
func generateAPIKey(prefix string) (string, error) {
	raw := make([]byte, apiKeyBodyLength)
	if _, err := rand.Read(raw); err != nil {
		return "", ierr.WithError(err).
			WithHint("Failed to generate API key").
			Mark(ierr.ErrInternal)
	}
	body := make([]byte, apiKeyBodyLength)
	for i, b := range raw {
		body[i] = apiKeyAlphabet[b&31]
	}
	return fmt.Sprintf("%s_%s", prefix, body), nil
}

func (s *secretService) CreateAPIKey(ctx context.Context, req *dto.CreateAPIKeyRequest) (*secret.Secret, string, error) {
	if err := req.Validate(); err != nil {
		return nil, "", err
	}
	if err := s.requireAllowlistSupport(req.AllowedCIDRs); err != nil {
		return nil, "", err
	}

	// Generate API key
	prefix := generatePrefix(req.Type)
	apiKey, err := generateAPIKey(prefix)
	if err != nil {
		return nil, "", err
	}

	// Hash the entire API key for storage
	hashedKey := s.encryptionService.Hash(apiKey)

	// A key is minted for the authenticated caller by default. Naming another
	// principal hands that principal's stored roles to a fresh secret, so it is
	// an administrative act: only a super_admin user may do it, and never a
	// service account acting through its own key.
	userID := types.GetUserID(ctx)
	if req.ServiceAccountID != "" {
		if !types.IsSuperAdminUser(ctx) {
			return nil, "", ierr.NewError("only super_admin users can create keys for another principal").
				WithHint("Ask a tenant super_admin to mint or rotate service-account API keys").
				Mark(ierr.ErrPermissionDenied)
		}
		userID = req.ServiceAccountID
	}

	// Fetch user to get roles and type
	user, err := s.userRepo.GetByID(ctx, userID)
	if err != nil {
		return nil, "", ierr.WithError(err).
			WithHint("User not found").
			WithReportableDetails(map[string]interface{}{
				"user_id": userID,
			}).
			Mark(ierr.ErrNotFound)
	}

	if user.Status != types.StatusPublished {
		return nil, "", ierr.NewError("user is not active").
			WithHint("API keys can only be created for active users").
			Mark(ierr.ErrPermissionDenied)
	}

	// If service_account_id was explicitly provided, verify it's a service_account
	if req.ServiceAccountID != "" && user.Type != types.UserTypeServiceAccount {
		return nil, "", ierr.NewError("provided service_account_id must be a service_account").
			WithHint("Only service account user IDs can be explicitly provided").
			WithReportableDetails(map[string]interface{}{
				"user_id":   userID,
				"user_type": user.Type,
			}).
			Mark(ierr.ErrValidation)
	}

	// Get roles and user type from fetched user
	roles := user.Roles
	userType := string(user.Type)

	s.logger.Debug(ctx, "Creating API key with roles", "user_id", userID, "roles", roles, "user_type", userType)

	// Create secret entity
	secretEntity := &secret.Secret{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SECRET),
		Name:          req.Name,
		Type:          req.Type,
		EnvironmentID: types.GetEnvironmentID(ctx),
		Provider:      types.SecretProviderFlexPrice,
		Value:         hashedKey,
		DisplayID:     generateDisplayID(apiKey),
		ExpiresAt:     req.ExpiresAt,
		Roles:         roles,
		UserType:      userType,
		UserID:        userID,
		AllowedCIDRs:  req.AllowedCIDRs,
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}

	// Save to repository
	if err := s.repo.Create(ctx, secretEntity); err != nil {
		return nil, "", err
	}

	// DEBUG: Log the final secret entity with roles
	s.logger.Debug(ctx, "API Key created successfully",
		"secret_id", secretEntity.ID,
		"roles", secretEntity.Roles,
		"user_type", secretEntity.UserType,
		"user_id", userID,
	)

	return secretEntity, apiKey, nil
}

func (s *secretService) ListAPIKeys(ctx context.Context, filter *types.SecretFilter) (*dto.ListSecretsResponse, error) {
	if filter == nil {
		filter = &types.SecretFilter{
			QueryFilter: types.NewDefaultQueryFilter(),
		}
	}

	// Set type filter for API keys
	filter.Type = lo.ToPtr(types.SecretTypePrivateKey)
	filter.Provider = lo.ToPtr(types.SecretProviderFlexPrice)
	filter.Status = lo.ToPtr(types.StatusPublished)

	// Only an administrator sees the whole environment's keys. Everyone else is
	// pinned to their own, overriding any user_id the caller supplied so the
	// filter cannot be used to read around the scoping.
	if !types.IsSuperAdminUser(ctx) {
		filter.UserID = lo.ToPtr(types.GetUserID(ctx))
	}

	secrets, err := s.repo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	count, err := s.repo.Count(ctx, filter)
	if err != nil {
		return nil, err
	}

	items := dto.ToSecretResponseList(secrets)

	serviceAccountIDs := lo.Uniq(lo.FilterMap(items, func(item *dto.SecretResponse, _ int) (string, bool) {
		return item.UserID, item.UserType == types.UserTypeServiceAccount && item.UserID != ""
	}))
	if len(serviceAccountIDs) > 0 {
		serviceAccounts, _, err := s.userRepo.ListByFilter(ctx, &types.UserFilter{
			QueryFilter: types.NewNoLimitPublishedQueryFilter(),
			UserIDs:     serviceAccountIDs,
			Type:        lo.ToPtr(types.UserTypeServiceAccount),
		})
		if err == nil {
			nameByID := lo.SliceToMap(serviceAccounts, func(u *user.User) (string, string) {
				return u.ID, u.Name
			})
			lo.ForEach(items, func(item *dto.SecretResponse, _ int) {
				item.ServiceAccountName = nameByID[item.UserID]
			})
		}
	}

	return &dto.ListSecretsResponse{
		Items:      items,
		Pagination: types.NewPaginationResponse(count, filter.GetLimit(), filter.GetOffset()),
	}, nil
}

func (s *secretService) CreateIntegration(ctx context.Context, req *dto.CreateIntegrationRequest) (*secret.Secret, error) {
	// Validate required fields
	if req.Name == "" {
		return nil, ierr.NewError("validation failed: name is required").
			WithHint("Name is required").
			Mark(ierr.ErrValidation)
	}
	if len(req.Credentials) == 0 {
		return nil, ierr.NewError("validation failed: credentials are required").
			Mark(ierr.ErrValidation)
	}
	if req.Provider == types.SecretProviderFlexPrice {
		return nil, ierr.NewError("validation failed: invalid provider").
			WithHint("Invalid provider").
			Mark(ierr.ErrValidation)
	}

	// Encrypt each credential
	encryptedCreds := make(map[string]string)
	for key, value := range req.Credentials {
		encrypted, err := s.encryptionService.Encrypt(value)
		if err != nil {
			return nil, err
		}
		encryptedCreds[key] = encrypted
	}

	// Generate a display ID for the integration
	displayID := types.GenerateUUIDWithPrefix("int")[:5]

	// Create secret entity
	secretEntity := &secret.Secret{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SECRET),
		Name:          req.Name,
		Type:          types.SecretTypeIntegration,
		Provider:      req.Provider,
		Value:         "", // Empty for integrations
		DisplayID:     displayID,
		ProviderData:  encryptedCreds,
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}

	// Save to repository
	if err := s.repo.Create(ctx, secretEntity); err != nil {
		return nil, err
	}

	return secretEntity, nil
}

func (s *secretService) ListIntegrations(ctx context.Context, filter *types.SecretFilter) (*dto.ListSecretsResponse, error) {
	if filter == nil {
		filter = &types.SecretFilter{
			QueryFilter: types.NewDefaultQueryFilter(),
		}
	}

	// Set type filter for integrations
	filter.Type = lo.ToPtr(types.SecretTypeIntegration)
	filter.Status = lo.ToPtr(types.StatusPublished)

	secrets, err := s.repo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	count, err := s.repo.Count(ctx, filter)
	if err != nil {
		return nil, err
	}

	return &dto.ListSecretsResponse{
		Items:      dto.ToSecretResponseList(secrets),
		Pagination: types.NewPaginationResponse(count, filter.GetLimit(), filter.GetOffset()),
	}, nil
}

func (s *secretService) Delete(ctx context.Context, id string) error {
	// Revoking a credential the caller does not own is administrative: without
	// this a writer could disable another principal's key by guessing its id.
	if !types.IsSuperAdminUser(ctx) {
		existing, err := s.repo.Get(ctx, id)
		if err != nil {
			return err
		}
		// Integration secrets are tenant-wide and carry no owning principal, so
		// only API keys minted for someone else are withheld.
		if existing.UserID != "" && existing.UserID != types.GetUserID(ctx) {
			return ierr.NewError("cannot delete a secret owned by another principal").
				WithHint("Ask a tenant super_admin to revoke this API key").
				Mark(ierr.ErrPermissionDenied)
		}
	}

	if err := s.repo.Delete(ctx, id); err != nil {
		return err
	}
	return nil
}

func (s *secretService) UpdateAPIKey(ctx context.Context, id string, req *dto.UpdateAPIKeyRequest) (*secret.Secret, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if err := s.requireAllowlistSupport(req.AllowedCIDRs); err != nil {
		return nil, err
	}

	existing, err := s.repo.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if existing.Status != types.StatusPublished {
		return nil, ierr.NewError("API key not found").
			WithHint("Only active API keys can be updated").
			Mark(ierr.ErrNotFound)
	}
	if existing.Type != types.SecretTypePrivateKey {
		return nil, ierr.NewError("allowed_cidrs is only supported for private keys").
			WithHint("Only private API keys accept allowed_cidrs").
			Mark(ierr.ErrValidation)
	}
	if !types.IsSuperAdminUser(ctx) && existing.UserID != "" && existing.UserID != types.GetUserID(ctx) {
		return nil, ierr.NewError("cannot update a secret owned by another principal").
			WithHint("Ask a tenant super_admin to update this API key").
			Mark(ierr.ErrPermissionDenied)
	}

	return s.repo.UpdateAllowedCIDRs(ctx, id, req.AllowedCIDRs)
}

func (s *secretService) VerifyAPIKey(ctx context.Context, apiKey string) (*secret.Secret, error) {
	if apiKey == "" {
		return nil, ierr.NewError("validation failed: API key is required").
			WithHint("API key is required").
			Mark(ierr.ErrValidation)
	}

	// Hash the entire API key for verification
	hashedKey := s.encryptionService.Hash(apiKey)

	// Get secret by value
	secretEntity, err := s.repo.GetAPIKeyByValue(ctx, hashedKey)
	if err != nil {
		return nil, ierr.NewError("invalid API key").
			WithHint("Invalid API key").
			Mark(ierr.ErrValidation)
	}

	// Check if expired
	if secretEntity.IsExpired() {
		return nil, ierr.NewError("API key has expired").
			WithHint("API key has expired").
			Mark(ierr.ErrValidation)
	}

	// Check if secret is active
	if !secretEntity.IsActive() {
		return nil, ierr.NewError("API key is not active").
			WithHint("API key is not active").
			Mark(ierr.ErrValidation)
	}

	// Check if secret is an API key
	if !secretEntity.IsAPIKey() {
		return nil, ierr.NewError("invalid API key type").
			WithHint("Invalid API key type").
			Mark(ierr.ErrValidation)
	}

	// Check if the secret has expired
	if secretEntity.ExpiresAt != nil && secretEntity.ExpiresAt.Before(clock.Now()) {
		return nil, ierr.NewError("secret has expired").
			WithHint("Secret has expired").
			Mark(ierr.ErrValidation)
	}

	if secretEntity.UserID != "" {
		owner, err := s.userRepo.GetByID(types.SetTenantID(ctx, secretEntity.TenantID), secretEntity.UserID)
		switch {
		case ierr.IsNotFound(err):
			s.logger.Info(ctx, "api key owner not found", "secret_id", secretEntity.ID, "tenant_id", secretEntity.TenantID)
		case err != nil || owner.Status != types.StatusPublished:
			return nil, ierr.NewError("API key owner is not active").
				WithHint("Invalid API key").
				Mark(ierr.ErrValidation)
		}
	}

	// Update last used timestamp
	// TODO: Uncomment this when we have a way to efficiently update the last used timestamp
	// if err := s.repo.UpdateLastUsed(ctx, secretEntity.ID); err != nil {
	// 	s.logger.Info(ctx, "failed to update last used timestamp", "error", err)
	// }

	return secretEntity, nil
}

// getIntegrationCredentials returns all integration credentials for a provider
func (s *secretService) getIntegrationCredentials(ctx context.Context, provider string) ([]map[string]string, error) {
	filter := &types.SecretFilter{
		QueryFilter: types.NewNoLimitPublishedQueryFilter(),
		Type:        lo.ToPtr(types.SecretTypeIntegration),
		Provider:    lo.ToPtr(types.SecretProvider(provider)),
	}

	secrets, err := s.repo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	if len(secrets) == 0 {
		return nil, ierr.NewError(fmt.Sprintf("%s integration not configured", provider)).
			Mark(ierr.ErrNotFound)
	}

	// Decrypt credentials for all integrations
	allCredentials := make([]map[string]string, len(secrets))
	for i, secretEntity := range secrets {
		decryptedCreds := make(map[string]string)
		for key, encryptedValue := range secretEntity.ProviderData {
			decrypted, err := s.encryptionService.Decrypt(encryptedValue)
			if err != nil {
				return nil, err
			}
			decryptedCreds[key] = decrypted
		}
		allCredentials[i] = decryptedCreds
	}

	return allCredentials, nil
}

// ListLinkedIntegrations returns a list of unique providers which have a valid linked integration secret
func (s *secretService) ListLinkedIntegrations(ctx context.Context) ([]string, error) {
	filter := &types.SecretFilter{
		QueryFilter: types.NewNoLimitPublishedQueryFilter(),
		Type:        lo.ToPtr(types.SecretTypeIntegration),
	}

	secrets, err := s.repo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	// Extract unique providers
	providerMap := make(map[string]bool)
	for _, secret := range secrets {
		providerMap[string(secret.Provider)] = true
	}

	// Convert map keys to slice
	providers := make([]string, 0, len(providerMap))
	for provider := range providerMap {
		providers = append(providers, provider)
	}

	return providers, nil
}

// Unenforceable allowlists would block every request.
func (s *secretService) requireAllowlistSupport(cidrs []string) error {
	if len(cidrs) == 0 || len(s.config.Server.TrustedProxies) > 0 {
		return nil
	}
	return ierr.NewError("IP allowlists are not available on this deployment").
		WithHint("Set server.trusted_proxies to the load balancer CIDRs to enable IP allowlists").
		Mark(ierr.ErrValidation)
}
