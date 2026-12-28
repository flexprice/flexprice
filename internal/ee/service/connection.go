package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/domain/connection"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/security"
	"github.com/flexprice/flexprice/internal/temporal/exportschedule"
	temporalService "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
)

// awsMarketplaceRoleVerificationDuration is how long the STS session used to verify a role ARN at
// connection-creation time is valid for. These credentials are used once (AssumeRole succeeding is
// itself the check) and discarded immediately, so this is the shortest session AWS permits: STS
// rejects any durationSeconds below 900 with a ValidationError, so 15m is the floor, not a choice.
const awsMarketplaceRoleVerificationDuration = 15 * time.Minute

// connectionIssuedValuesTTL is how long values issued at setup stay usable for creating their
// connection. It covers the tenant's work on the provider side, such as creating an AWS IAM role,
// including an approval requested before a weekend and granted after it. Reopening setup does not
// extend it, so a pending value always has a fixed end.
const connectionIssuedValuesTTL = 72 * time.Hour

const connectionExistsHint = "A published connection for provider '%s' already exists"

// ConnectionService defines the interface for connection operations
type ConnectionService interface {
	CreateConnection(ctx context.Context, req dto.CreateConnectionRequest) (*dto.ConnectionResponse, error)
	GetConnection(ctx context.Context, id string) (*dto.ConnectionResponse, error)
	GetConnections(ctx context.Context, filter *types.ConnectionFilter) (*dto.ListConnectionsResponse, error)
	UpdateConnection(ctx context.Context, id string, req dto.UpdateConnectionRequest) (*dto.ConnectionResponse, error)
	DeleteConnection(ctx context.Context, id string) error
	SetupConnection(ctx context.Context, req dto.ConnectionSetupRequest) (*dto.ConnectionSetupResponse, error)
}

type connectionService struct {
	ServiceParams
	encryptionService security.EncryptionService
}

// NewConnectionService creates a new connection service
func NewConnectionService(
	params ServiceParams,
	encryptionService security.EncryptionService,
) ConnectionService {
	return &connectionService{
		ServiceParams:     params,
		encryptionService: encryptionService,
	}
}

// encryptMetadata encrypts the structured encrypted secret data
func (s *connectionService) encryptMetadata(encryptedSecretData types.ConnectionMetadata, providerType types.SecretProvider) (types.ConnectionMetadata, error) {
	encryptedMetadata := encryptedSecretData

	switch providerType {
	case types.SecretProviderNylas:
		if encryptedSecretData.Nylas != nil {
			grantID, err := s.encryptionService.Encrypt(encryptedSecretData.Nylas.GrantID)
			if err != nil {
				return types.ConnectionMetadata{}, err
			}
			encryptedMetadata.Nylas = &types.NylasConnectionMetadata{GrantID: grantID}
		}
	case types.SecretProviderStripe:
		if encryptedSecretData.Stripe != nil {
			encryptedPublishableKey, err := s.encryptionService.Encrypt(encryptedSecretData.Stripe.PublishableKey)
			if err != nil {
				return types.ConnectionMetadata{}, err
			}
			encryptedSecretKey, err := s.encryptionService.Encrypt(encryptedSecretData.Stripe.SecretKey)
			if err != nil {
				return types.ConnectionMetadata{}, err
			}
			encryptedWebhookSecret, err := s.encryptionService.Encrypt(encryptedSecretData.Stripe.WebhookSecret)
			if err != nil {
				return types.ConnectionMetadata{}, err
			}

			encryptedMetadata.Stripe = &types.StripeConnectionMetadata{
				PublishableKey: encryptedPublishableKey,
				SecretKey:      encryptedSecretKey,
				WebhookSecret:  encryptedWebhookSecret,
				AccountID:      encryptedSecretData.Stripe.AccountID, // Account ID is not sensitive
			}
		}

	case types.SecretProviderS3:
		if encryptedSecretData.S3 != nil {
			encryptedAccessKeyID, err := s.encryptionService.Encrypt(encryptedSecretData.S3.AWSAccessKeyID)
			if err != nil {
				return types.ConnectionMetadata{}, err
			}
			encryptedSecretAccessKey, err := s.encryptionService.Encrypt(encryptedSecretData.S3.AWSSecretAccessKey)
			if err != nil {
				return types.ConnectionMetadata{}, err
			}

			// Encrypt session token if provided (for temporary credentials)
			var encryptedSessionToken string
			if encryptedSecretData.S3.AWSSessionToken != "" {
				encryptedSessionToken, err = s.encryptionService.Encrypt(encryptedSecretData.S3.AWSSessionToken)
				if err != nil {
					return types.ConnectionMetadata{}, err
				}
			}

			encryptedMetadata.S3 = &types.S3ConnectionMetadata{
				AWSAccessKeyID:     encryptedAccessKeyID,
				AWSSecretAccessKey: encryptedSecretAccessKey,
				AWSSessionToken:    encryptedSessionToken,
			}
		}

	case types.SecretProviderHubSpot:
		if encryptedSecretData.HubSpot != nil {
			encryptedAccessToken, err := s.encryptionService.Encrypt(encryptedSecretData.HubSpot.AccessToken)
			if err != nil {
				return types.ConnectionMetadata{}, err
			}
			encryptedClientSecret, err := s.encryptionService.Encrypt(encryptedSecretData.HubSpot.ClientSecret)
			if err != nil {
				return types.ConnectionMetadata{}, err
			}

			encryptedMetadata.HubSpot = &types.HubSpotConnectionMetadata{
				AccessToken:  encryptedAccessToken,
				ClientSecret: encryptedClientSecret,
				AppID:        encryptedSecretData.HubSpot.AppID, // App ID is not sensitive
			}
		}

	case types.SecretProviderChargebee:
		if encryptedSecretData.Chargebee != nil {
			encryptedAPIKey, err := s.encryptionService.Encrypt(encryptedSecretData.Chargebee.APIKey)
			if err != nil {
				return types.ConnectionMetadata{}, err
			}

			// Encrypt webhook secret if provided
			var encryptedWebhookSecret string
			if encryptedSecretData.Chargebee.WebhookSecret != "" {
				encryptedWebhookSecret, err = s.encryptionService.Encrypt(encryptedSecretData.Chargebee.WebhookSecret)
				if err != nil {
					return types.ConnectionMetadata{}, err
				}
			}

			// Encrypt webhook username if provided
			var encryptedWebhookUsername string
			if encryptedSecretData.Chargebee.WebhookUsername != "" {
				encryptedWebhookUsername, err = s.encryptionService.Encrypt(encryptedSecretData.Chargebee.WebhookUsername)
				if err != nil {
					return types.ConnectionMetadata{}, err
				}
			}

			// Encrypt webhook password if provided
			var encryptedWebhookPassword string
			if encryptedSecretData.Chargebee.WebhookPassword != "" {
				encryptedWebhookPassword, err = s.encryptionService.Encrypt(encryptedSecretData.Chargebee.WebhookPassword)
				if err != nil {
					return types.ConnectionMetadata{}, err
				}
			}

			encryptedMetadata.Chargebee = &types.ChargebeeConnectionMetadata{
				Site:             encryptedSecretData.Chargebee.Site, // Site name is not sensitive
				APIKey:           encryptedAPIKey,
				WebhookSecret:    encryptedWebhookSecret,
				WebhookUsername:  encryptedWebhookUsername,
				WebhookPassword:  encryptedWebhookPassword,
				GatewayAccountID: encryptedSecretData.Chargebee.GatewayAccountID, // Not a secret
			}
		}

	case types.SecretProviderRazorpay:
		if encryptedSecretData.Razorpay != nil {
			encryptedKeyID, err := s.encryptionService.Encrypt(encryptedSecretData.Razorpay.KeyID)
			if err != nil {
				return types.ConnectionMetadata{}, err
			}
			encryptedSecretKey, err := s.encryptionService.Encrypt(encryptedSecretData.Razorpay.SecretKey)
			if err != nil {
				return types.ConnectionMetadata{}, err
			}

			// Encrypt webhook secret if provided (optional)
			var encryptedWebhookSecret string
			if encryptedSecretData.Razorpay.WebhookSecret != "" {
				encryptedWebhookSecret, err = s.encryptionService.Encrypt(encryptedSecretData.Razorpay.WebhookSecret)
				if err != nil {
					return types.ConnectionMetadata{}, err
				}
			}

			encryptedMetadata.Razorpay = &types.RazorpayConnectionMetadata{
				KeyID:         encryptedKeyID,
				SecretKey:     encryptedSecretKey,
				WebhookSecret: encryptedWebhookSecret,
			}
		}

	case types.SecretProviderQuickBooks:
		if encryptedSecretData.QuickBooks == nil {
			s.Logger.Info(context.Background(), "QuickBooks metadata is nil, cannot encrypt", "provider_type", providerType)
			return types.ConnectionMetadata{}, ierr.NewError("QuickBooks metadata is required").
				WithHint("QuickBooks connection requires encrypted_secret_data with client_id, client_secret, realm_id, and environment").
				Mark(ierr.ErrValidation)
		}
		// Encrypt client credentials
		encryptedClientID, err := s.encryptionService.Encrypt(encryptedSecretData.QuickBooks.ClientID)
		if err != nil {
			return types.ConnectionMetadata{}, err
		}
		encryptedClientSecret, err := s.encryptionService.Encrypt(encryptedSecretData.QuickBooks.ClientSecret)
		if err != nil {
			return types.ConnectionMetadata{}, err
		}

		// Encrypt optional auth_code if provided (for initial setup)
		var encryptedAuthCode string
		if encryptedSecretData.QuickBooks.AuthCode != "" {
			encryptedAuthCode, err = s.encryptionService.Encrypt(encryptedSecretData.QuickBooks.AuthCode)
			if err != nil {
				return types.ConnectionMetadata{}, err
			}
		}

		// Encrypt tokens if already present (for connection updates or manual token provision)
		var encryptedAccessToken, encryptedRefreshToken string
		if encryptedSecretData.QuickBooks.AccessToken != "" {
			encryptedAccessToken, err = s.encryptionService.Encrypt(encryptedSecretData.QuickBooks.AccessToken)
			if err != nil {
				return types.ConnectionMetadata{}, err
			}
		}
		if encryptedSecretData.QuickBooks.RefreshToken != "" {
			encryptedRefreshToken, err = s.encryptionService.Encrypt(encryptedSecretData.QuickBooks.RefreshToken)
			if err != nil {
				return types.ConnectionMetadata{}, err
			}
		}

		// Encrypt webhook verifier token if provided (optional, for webhook security)
		var encryptedWebhookVerifierToken string
		if encryptedSecretData.QuickBooks.WebhookVerifierToken != "" {
			encryptedWebhookVerifierToken, err = s.encryptionService.Encrypt(encryptedSecretData.QuickBooks.WebhookVerifierToken)
			if err != nil {
				return types.ConnectionMetadata{}, err
			}
		}

		encryptedMetadata.QuickBooks = &types.QuickBooksConnectionMetadata{
			ClientID:             encryptedClientID,
			ClientSecret:         encryptedClientSecret,
			AuthCode:             encryptedAuthCode,
			RedirectURI:          encryptedSecretData.QuickBooks.RedirectURI,
			AccessToken:          encryptedAccessToken,
			RefreshToken:         encryptedRefreshToken,
			RealmID:              encryptedSecretData.QuickBooks.RealmID,
			Environment:          encryptedSecretData.QuickBooks.Environment,
			IncomeAccountID:      encryptedSecretData.QuickBooks.IncomeAccountID,
			WebhookVerifierToken: encryptedWebhookVerifierToken,
		}

	case types.SecretProviderNomod:
		if encryptedSecretData.Nomod == nil {
			s.Logger.Info(context.Background(), "Nomod metadata is nil, cannot encrypt", "provider_type", providerType)
			return types.ConnectionMetadata{}, ierr.NewError("Nomod metadata is required").
				WithHint("Nomod connection requires encrypted_secret_data with api_key").
				Mark(ierr.ErrValidation)
		}
		// Encrypt API key
		encryptedAPIKey, err := s.encryptionService.Encrypt(encryptedSecretData.Nomod.APIKey)
		if err != nil {
			return types.ConnectionMetadata{}, err
		}

		nomodMeta := &types.NomodConnectionMetadata{
			APIKey: encryptedAPIKey,
		}

		// Encrypt webhook secret if provided
		if encryptedSecretData.Nomod.WebhookSecret != "" {
			encryptedWebhookSecret, err := s.encryptionService.Encrypt(encryptedSecretData.Nomod.WebhookSecret)
			if err != nil {
				return types.ConnectionMetadata{}, err
			}
			nomodMeta.WebhookSecret = encryptedWebhookSecret
		}

		encryptedMetadata.Nomod = nomodMeta

	case types.SecretProviderMoyasar:
		if encryptedSecretData.Moyasar == nil {
			s.Logger.Info(context.Background(), "Moyasar metadata is nil, cannot encrypt", "provider_type", providerType)
			return types.ConnectionMetadata{}, ierr.NewError("Moyasar metadata is required").
				WithHint("Moyasar connection requires encrypted_secret_data with secret_key").
				Mark(ierr.ErrValidation)
		}
		// Encrypt secret key (required)
		encryptedSecretKey, err := s.encryptionService.Encrypt(encryptedSecretData.Moyasar.SecretKey)
		if err != nil {
			return types.ConnectionMetadata{}, err
		}

		moyasarMeta := &types.MoyasarConnectionMetadata{
			SecretKey: encryptedSecretKey,
		}

		// Encrypt publishable key if provided (optional)
		if encryptedSecretData.Moyasar.PublishableKey != "" {
			encryptedPublishableKey, err := s.encryptionService.Encrypt(encryptedSecretData.Moyasar.PublishableKey)
			if err != nil {
				return types.ConnectionMetadata{}, err
			}
			moyasarMeta.PublishableKey = encryptedPublishableKey
		}

		// Encrypt webhook secret if provided (optional)
		if encryptedSecretData.Moyasar.WebhookSecret != "" {
			encryptedWebhookSecret, err := s.encryptionService.Encrypt(encryptedSecretData.Moyasar.WebhookSecret)
			if err != nil {
				return types.ConnectionMetadata{}, err
			}
			moyasarMeta.WebhookSecret = encryptedWebhookSecret
		}

		encryptedMetadata.Moyasar = moyasarMeta

	case types.SecretProviderPaddle:
		if encryptedSecretData.Paddle == nil {
			s.Logger.Info(context.Background(), "Paddle metadata is nil, cannot encrypt", "provider_type", providerType)
			return types.ConnectionMetadata{}, ierr.NewError("Paddle metadata is required").
				WithHint("Paddle connection requires encrypted_secret_data with api_key and webhook_secret").
				Mark(ierr.ErrValidation)
		}
		encryptedAPIKey, err := s.encryptionService.Encrypt(encryptedSecretData.Paddle.APIKey)
		if err != nil {
			return types.ConnectionMetadata{}, err
		}
		encryptedWebhookSecret, err := s.encryptionService.Encrypt(encryptedSecretData.Paddle.WebhookSecret)
		if err != nil {
			return types.ConnectionMetadata{}, err
		}
		encryptedMetadata.Paddle = &types.PaddleConnectionMetadata{
			APIKey:        encryptedAPIKey,
			WebhookSecret: encryptedWebhookSecret,
		}
		if encryptedSecretData.Paddle.ClientSideToken != "" {
			encryptedClientSideToken, err := s.encryptionService.Encrypt(encryptedSecretData.Paddle.ClientSideToken)
			if err != nil {
				return types.ConnectionMetadata{}, err
			}
			encryptedMetadata.Paddle.ClientSideToken = encryptedClientSideToken
		}

	case types.SecretProviderWhop:
		if encryptedSecretData.Whop == nil {
			s.Logger.Info(context.Background(), "Whop metadata is nil, cannot encrypt", "provider_type", providerType)
			return types.ConnectionMetadata{}, ierr.NewError("Whop metadata is required").
				WithHint("Whop connection requires encrypted_secret_data with api_key and company_id").
				Mark(ierr.ErrValidation)
		}
		encryptedAPIKey, err := s.encryptionService.Encrypt(encryptedSecretData.Whop.APIKey)
		if err != nil {
			return types.ConnectionMetadata{}, err
		}
		encryptedCompanyID, err := s.encryptionService.Encrypt(encryptedSecretData.Whop.CompanyID)
		if err != nil {
			return types.ConnectionMetadata{}, err
		}
		whopMeta := &types.WhopConnectionMetadata{
			APIKey:    encryptedAPIKey,
			CompanyID: encryptedCompanyID,
			ProductID: encryptedSecretData.Whop.ProductID, // not sensitive, stored plain
		}
		// Encrypt webhook secret if provided
		if encryptedSecretData.Whop.WebhookSecret != "" {
			encryptedWebhookSecret, encErr := s.encryptionService.Encrypt(encryptedSecretData.Whop.WebhookSecret)
			if encErr != nil {
				return types.ConnectionMetadata{}, encErr
			}
			whopMeta.WebhookSecret = encryptedWebhookSecret
		}
		encryptedMetadata.Whop = whopMeta

	case types.SecretProviderTabs:
		if encryptedSecretData.Tabs == nil {
			s.Logger.Info(context.Background(), "Tabs metadata is nil, cannot encrypt", "provider_type", providerType)
			return types.ConnectionMetadata{}, ierr.NewError("Tabs metadata is required").
				WithHint("Tabs connection requires encrypted_secret_data with api_key").
				Mark(ierr.ErrValidation)
		}
		encryptedAPIKey, err := s.encryptionService.Encrypt(encryptedSecretData.Tabs.APIKey)
		if err != nil {
			return types.ConnectionMetadata{}, err
		}
		encryptedMetadata.Tabs = &types.TabsConnectionMetadata{
			APIKey: encryptedAPIKey,
		}

	case types.SecretProviderAWSMarketplace:
		if encryptedSecretData.AWSMarketplace == nil {
			s.Logger.Info(context.Background(), "AWS Marketplace metadata is nil, cannot encrypt", "provider_type", providerType)
			return types.ConnectionMetadata{}, ierr.NewError("AWS Marketplace metadata is required").
				WithHint("AWS Marketplace connection requires encrypted_secret_data with role_arn and external_id").
				Mark(ierr.ErrValidation)
		}
		encryptedRoleArn, err := s.encryptionService.Encrypt(encryptedSecretData.AWSMarketplace.RoleArn)
		if err != nil {
			return types.ConnectionMetadata{}, err
		}
		encryptedExternalID, err := s.encryptionService.Encrypt(encryptedSecretData.AWSMarketplace.ExternalID)
		if err != nil {
			return types.ConnectionMetadata{}, err
		}
		encryptedMetadata.AWSMarketplace = &types.AWSMarketplaceConnectionSecrets{
			RoleArn:    encryptedRoleArn,
			ExternalID: encryptedExternalID,
		}

	case types.SecretProviderGCPMarketplace:
		if encryptedSecretData.GCPMarketplace == nil {
			s.Logger.Info(context.Background(), "GCP Marketplace metadata is nil, cannot encrypt", "provider_type", providerType)
			return types.ConnectionMetadata{}, ierr.NewError("GCP Marketplace metadata is required").
				WithHint("GCP Marketplace connection requires encrypted_secret_data with credentials_json").
				Mark(ierr.ErrValidation)
		}
		encryptedCredentialsJSON, err := s.encryptionService.Encrypt(encryptedSecretData.GCPMarketplace.CredentialsJSON)
		if err != nil {
			return types.ConnectionMetadata{}, err
		}
		encryptedMetadata.GCPMarketplace = &types.GCPMarketplaceConnectionSecrets{
			CredentialsJSON: encryptedCredentialsJSON,
		}

	case types.SecretProviderAzureMarketplace:
		if encryptedSecretData.AzureMarketplace == nil {
			s.Logger.Info(context.Background(), "Azure Marketplace metadata is nil, cannot encrypt", "provider_type", providerType)
			return types.ConnectionMetadata{}, ierr.NewError("Azure Marketplace metadata is required").
				WithHint("Azure Marketplace connection requires encrypted_secret_data with tenant_id, client_id and client_secret").
				Mark(ierr.ErrValidation)
		}
		encryptedTenantID, err := s.encryptionService.Encrypt(encryptedSecretData.AzureMarketplace.TenantID)
		if err != nil {
			return types.ConnectionMetadata{}, err
		}
		encryptedClientID, err := s.encryptionService.Encrypt(encryptedSecretData.AzureMarketplace.ClientID)
		if err != nil {
			return types.ConnectionMetadata{}, err
		}
		encryptedClientSecret, err := s.encryptionService.Encrypt(encryptedSecretData.AzureMarketplace.ClientSecret)
		if err != nil {
			return types.ConnectionMetadata{}, err
		}
		encryptedMetadata.AzureMarketplace = &types.AzureMarketplaceConnectionSecrets{
			TenantID:     encryptedTenantID,
			ClientID:     encryptedClientID,
			ClientSecret: encryptedClientSecret,
		}

	case types.SecretProviderZohoBooks:
		if encryptedSecretData.ZohoBooks == nil {
			s.Logger.Info(context.Background(), "Zoho Books metadata is nil, cannot encrypt", "provider_type", providerType)
			return types.ConnectionMetadata{}, ierr.NewError("Zoho Books metadata is required").
				WithHint("Zoho Books connection requires encrypted_secret_data with zoho_books fields").
				Mark(ierr.ErrValidation)
		}
		z := encryptedSecretData.ZohoBooks
		out := &types.ZohoBooksConnectionMetadata{
			RedirectURI:          z.RedirectURI,
			APIDomain:            z.APIDomain,
			AccountsURL:          z.AccountsURL,
			Location:             z.Location,
			OrganizationID:       z.OrganizationID,
			OrganizationName:     z.OrganizationName,
			Scopes:               z.Scopes,
			AccessTokenExpiresAt: z.AccessTokenExpiresAt,
			OAuthSessionData:     z.OAuthSessionData,
		}
		if z.ClientID != "" {
			v, encErr := s.encryptionService.Encrypt(z.ClientID)
			if encErr != nil {
				return types.ConnectionMetadata{}, encErr
			}
			out.ClientID = v
		}
		if z.ClientSecret != "" {
			v, encErr := s.encryptionService.Encrypt(z.ClientSecret)
			if encErr != nil {
				return types.ConnectionMetadata{}, encErr
			}
			out.ClientSecret = v
		}
		if z.RefreshToken != "" {
			v, encErr := s.encryptionService.Encrypt(z.RefreshToken)
			if encErr != nil {
				return types.ConnectionMetadata{}, encErr
			}
			out.RefreshToken = v
		}
		if z.AccessToken != "" {
			v, encErr := s.encryptionService.Encrypt(z.AccessToken)
			if encErr != nil {
				return types.ConnectionMetadata{}, encErr
			}
			out.AccessToken = v
		}
		if z.AuthCode != "" {
			v, encErr := s.encryptionService.Encrypt(z.AuthCode)
			if encErr != nil {
				return types.ConnectionMetadata{}, encErr
			}
			out.AuthCode = v
		}
		if z.WebhookSecret != "" {
			v, encErr := s.encryptionService.Encrypt(z.WebhookSecret)
			if encErr != nil {
				return types.ConnectionMetadata{}, encErr
			}
			out.WebhookSecret = v
		}
		encryptedMetadata.ZohoBooks = out

	default:
		// For other providers or unknown types, use generic format
		if encryptedSecretData.Generic != nil {
			encryptedData := make(map[string]interface{})
			for key, value := range encryptedSecretData.Generic.Data {
				if strValue, ok := value.(string); ok {
					encryptedValue, err := s.encryptionService.Encrypt(strValue)
					if err != nil {
						return types.ConnectionMetadata{}, err
					}
					encryptedData[key] = encryptedValue
				} else {
					encryptedData[key] = value
				}
			}
			encryptedMetadata.Generic = &types.GenericConnectionMetadata{
				Data: encryptedData,
			}
		}
	}

	return encryptedMetadata, nil
}

func (s *connectionService) CreateConnection(ctx context.Context, req dto.CreateConnectionRequest) (*dto.ConnectionResponse, error) {
	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)

	// The name is left out: a mailbox connection is named after its email address.
	s.Logger.Debug(ctx, "creating connection",
		"provider_type", req.ProviderType,
	)

	// Validate the request
	if err := req.ProviderType.Validate(); err != nil {
		return nil, err
	}

	if err := req.SyncConfig.ValidateForProvider(req.ProviderType); err != nil {
		return nil, err
	}

	if err := dto.ValidateConnectionID(req.ID); err != nil {
		return nil, err
	}

	// Convert DTO to domain model
	conn := req.ToConnection()
	if _, err := conn.MarketplaceUsage(); err != nil {
		return nil, err
	}

	// Set required fields
	conn.ID = req.ID
	if conn.ID == "" {
		conn.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CONNECTION)
	}
	conn.TenantID = tenantID
	conn.EnvironmentID = environmentID
	conn.Status = types.StatusPublished
	conn.CreatedAt = clock.Now()
	conn.UpdatedAt = clock.Now()
	conn.CreatedBy = types.GetUserID(ctx)
	conn.UpdatedBy = types.GetUserID(ctx)

	// AWS Marketplace: verify the tenant's role_arn/external_id actually work before the
	// connection is ever persisted. AssumeRole succeeding is the whole check — the credentials
	// themselves are discarded immediately after, using a short verification-only session
	// (awsMarketplaceRoleVerificationDuration) rather than the longer duration Cron B uses to
	// actually report usage.
	if conn.ProviderType == types.SecretProviderAWSMarketplace {
		if conn.EncryptedSecretData.AWSMarketplace == nil {
			return nil, ierr.NewError("aws_marketplace connection requires role_arn").
				WithHint("encrypted_secret_data.aws_marketplace with role_arn is required").
				Mark(ierr.ErrValidation)
		}
		// A retry of a create that already succeeded must say so. Its issued values are gone, so
		// without this check it would tell the tenant to configure new ones, and doing that breaks
		// the live connection's role. A tenant has one AWS Marketplace connection per environment.
		if err := requireNoDuplicateConnection(ctx, s.ConnectionRepo, conn.ProviderType, nil); err != nil {
			return nil, err
		}
		// Any external_id in the request is ignored: only the value this environment was issued
		// at setup may be used, so a tenant cannot assume a role set up for another tenant.
		issued, err := s.getConnectionIssuedValues(ctx, types.SecretProviderAWSMarketplace)
		if err != nil {
			return nil, err
		}
		conn.EncryptedSecretData.AWSMarketplace.ExternalID = issued.AWSMarketplace.ExternalID
		if err := conn.EncryptedSecretData.AWSMarketplace.Validate(); err != nil {
			return nil, err
		}
		// Region selects the AWS Marketplace Metering Service regional endpoint BatchMeterUsage
		// targets at report time. It must match the region AWS enabled SaaS metering for this product.
		if conn.SyncConfig == nil || conn.SyncConfig.AWSMarketplace == nil || conn.SyncConfig.AWSMarketplace.Region == "" {
			return nil, ierr.NewError("aws_marketplace connection requires region").
				WithHint("sync_config.aws_marketplace.region is required").
				Mark(ierr.ErrValidation)
		}
		awsIntegration, err := s.IntegrationFactory.GetAWSMarketplaceIntegration(ctx)
		if err != nil {
			return nil, err
		}
		// Bounded so a slow/unreachable AWS credential chain (e.g. the SDK falling through to an
		// unreachable EC2 instance-metadata endpoint when Flexprice's own AWS credentials aren't
		// configured via env vars) can't hang this request indefinitely — there's no other timeout
		// anywhere in this path otherwise.
		verifyCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		_, err = awsIntegration.Client.AssumeRole(
			verifyCtx,
			conn.EncryptedSecretData.AWSMarketplace.RoleArn,
			conn.EncryptedSecretData.AWSMarketplace.ExternalID,
			awsMarketplaceRoleVerificationDuration,
		)
		cancel()
		if err != nil {
			// err is already redacted of the role ARN and external ID by AssumeRole; everything else
			// AWS reported is preserved so the failure reason is visible here.
			s.Logger.Error(ctx, "aws marketplace connection verification failed",
				"tenant_id", tenantID, "environment_id", environmentID,
				"region", conn.SyncConfig.AWSMarketplace.Region,
				"error", err)
			return nil, ierr.WithError(err).
				WithHint("Could not assume the provided AWS IAM role. Verify the role ARN, and that the role's trust policy requires the external ID Flexprice provides for this environment.").
				Mark(ierr.ErrValidation)
		}
		s.Logger.Info(ctx, "aws marketplace connection verified",
			"tenant_id", tenantID, "environment_id", environmentID, "connection_id", conn.ID,
			"region", conn.SyncConfig.AWSMarketplace.Region)
	}

	// GCP Marketplace: verify the tenant's Workload Identity Federation credentials actually work
	// before the connection is ever persisted. WifSession forces the full AWS -> GCP STS ->
	// service-account-impersonation exchange as its verification — succeeding is the whole check,
	// mirroring the AWS AssumeRole block above.
	if conn.ProviderType == types.SecretProviderGCPMarketplace {
		if conn.EncryptedSecretData.GCPMarketplace == nil {
			return nil, ierr.NewError("gcp_marketplace connection requires credentials_json").
				WithHint("encrypted_secret_data.gcp_marketplace with credentials_json is required").
				Mark(ierr.ErrValidation)
		}
		if err := conn.EncryptedSecretData.GCPMarketplace.Validate(); err != nil {
			return nil, err
		}
		gcpIntegration, err := s.IntegrationFactory.GetGCPMarketplaceIntegration(ctx)
		if err != nil {
			return nil, err
		}
		// Bounded for the same reason the AWS verification above is: a slow/unreachable credential
		// chain must not hang this request indefinitely.
		verifyCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		_, err = gcpIntegration.Client.WifSession(
			verifyCtx,
			conn.EncryptedSecretData.GCPMarketplace.CredentialsJSON,
		)
		cancel()
		if err != nil {
			return nil, err
		}
	}

	// Azure Marketplace: verify the tenant's Entra app credentials actually work before the
	// connection is ever persisted. A client_credentials token request is the whole check — whether
	// this app is also the one registered on the tenant's own offer's Technical Configuration page is
	// the tenant's responsibility to get right, not something Flexprice checks at connection time.
	if conn.ProviderType == types.SecretProviderAzureMarketplace {
		if conn.EncryptedSecretData.AzureMarketplace == nil {
			return nil, ierr.NewError("azure_marketplace connection requires tenant_id, client_id and client_secret").
				WithHint("encrypted_secret_data.azure_marketplace with tenant_id, client_id and client_secret is required").
				Mark(ierr.ErrValidation)
		}
		if err := conn.EncryptedSecretData.AzureMarketplace.Validate(); err != nil {
			return nil, err
		}
		azureIntegration, err := s.IntegrationFactory.GetAzureMarketplaceIntegration(ctx)
		if err != nil {
			return nil, err
		}
		verifyCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		_, err = azureIntegration.Client.GetToken(
			verifyCtx,
			conn.EncryptedSecretData.AzureMarketplace.TenantID,
			conn.EncryptedSecretData.AzureMarketplace.ClientID,
			conn.EncryptedSecretData.AzureMarketplace.ClientSecret,
		)
		cancel()
		if err != nil {
			return nil, err
		}
	}

	// Chargebee: require webhook Basic Auth credentials at creation time so new
	// connections cannot be created in the fail-open state the handler used to
	// accept. Legacy connections predating this check can add credentials via
	// UpdateConnection (webhook_username + webhook_password must be supplied
	// together).
	if conn.ProviderType == types.SecretProviderChargebee {
		if conn.EncryptedSecretData.Chargebee == nil {
			return nil, ierr.NewError("chargebee connection requires site, api_key, webhook_username and webhook_password").
				WithHint("encrypted_secret_data.chargebee with site, api_key, webhook_username and webhook_password is required").
				Mark(ierr.ErrValidation)
		}
		if err := conn.EncryptedSecretData.Chargebee.Validate(); err != nil {
			return nil, err
		}
	}

	// Whop: require the webhook signing secret at creation time. The Whop webhook
	// route is unauthenticated and takes tenant and environment from the URL, so a
	// connection without a secret leaves no way to tell a real delivery from a
	// forged one — and those deliveries mark invoices paid. Legacy connections
	// predating this check can add the secret via UpdateConnection.
	if conn.ProviderType == types.SecretProviderWhop {
		if conn.EncryptedSecretData.Whop == nil {
			return nil, ierr.NewError("whop connection requires api_key, company_id and webhook_secret").
				WithHint("encrypted_secret_data.whop with api_key, company_id and webhook_secret is required").
				Mark(ierr.ErrValidation)
		}
		if err := conn.EncryptedSecretData.Whop.Validate(); err != nil {
			return nil, err
		}
	}

	// Zoho Books: validate the metadata on direct creation too. The OAuth flow
	// gates accounts_server and api_domain behind a CSRF state token, but those
	// same fields can be supplied straight to this endpoint, and they become the
	// host for every later token refresh and API call. Validating here means
	// both routes converge on the same checks.
	if conn.ProviderType == types.SecretProviderZohoBooks && conn.EncryptedSecretData.ZohoBooks != nil {
		if err := conn.EncryptedSecretData.ZohoBooks.Validate(); err != nil {
			return nil, err
		}
	}

	if conn.ProviderType == types.SecretProviderQuickBooks && conn.EncryptedSecretData.QuickBooks != nil {
		if err := conn.EncryptedSecretData.QuickBooks.Validate(); err != nil {
			return nil, err
		}
	}

	if err := s.applyManagedStorageConfig(ctx, conn); err != nil {
		return nil, err
	}

	// Encrypt metadata
	s.Logger.Debug(ctx, "encrypting metadata",
		"provider_type", conn.ProviderType,
		"has_quickbooks", conn.EncryptedSecretData.QuickBooks != nil,
		"has_stripe", conn.EncryptedSecretData.Stripe != nil,
		"has_chargebee", conn.EncryptedSecretData.Chargebee != nil,
		"has_s3", conn.EncryptedSecretData.S3 != nil)
	encryptedMetadata, err := s.encryptMetadata(conn.EncryptedSecretData, conn.ProviderType)
	if err != nil {
		s.Logger.Error(ctx, "failed to encrypt metadata", "error", err)
		return nil, err
	}
	conn.EncryptedSecretData = encryptedMetadata

	// Validate reachability before persisting.
	if err := s.validateStorageReachable(ctx, conn); err != nil {
		return nil, err
	}

	beService := NewBillingEntityService(s.ServiceParams)
	if err := beService.WithMode(ctx, func(txCtx context.Context, mode types.BillingEntityMode) error {
		owner, err := beService.ResolveConnectionOwner(txCtx, mode, conn.ProviderType, req.BillingEntityID, req.ID != "")
		if err != nil {
			return err
		}
		if err := requireNoDuplicateConnection(txCtx, s.ConnectionRepo, conn.ProviderType, owner); err != nil {
			return err
		}
		if conn.ProviderType == types.SecretProviderNylas {
			if err := requireNewMailbox(txCtx, s.ServiceParams, utils.MapString(conn.Metadata, "email_address")); err != nil {
				return err
			}
		}
		conn.BillingEntityID = owner
		return s.ConnectionRepo.Create(txCtx, conn)
	}); err != nil {
		s.Logger.Error(ctx, "failed to create connection", "error", err)
		return nil, err
	}

	s.Logger.Info(ctx, "connection created successfully", "connection_id", conn.ID)

	// The issued values now live on this connection. Dropping them means the next setup issues new
	// ones, so a recreated connection never reuses a value that may have leaked. The connection is
	// already saved, so a client that disconnects now must not stop the delete.
	if conn.ProviderType == types.SecretProviderAWSMarketplace {
		s.RedisCache.ForceCacheDelete(context.WithoutCancel(ctx), cache.GenerateKey(ctx, cache.PrefixConnectionIssuedValues, conn.ProviderType))
	}

	// For QuickBooks connections with auth_code, exchange it immediately for tokens
	// OAuth 2.0 auth codes expire quickly (typically 10 minutes), so we must exchange them ASAP
	if conn.ProviderType == types.SecretProviderQuickBooks && s.IntegrationFactory != nil {
		exchangeCtx := ctx
		if conn.BillingEntityID != nil {
			exchangeCtx = types.SetBillingEntityID(ctx, *conn.BillingEntityID)
		}
		qbIntegration, err := s.IntegrationFactory.GetQuickBooksIntegration(exchangeCtx)
		if err != nil {
			s.Logger.Error(ctx, "failed to get QuickBooks integration after connection creation",
				"connection_id", conn.ID,
				"error", err)
			// Don't fail connection creation, but log the error
		} else {
			// Try to ensure valid access token (will exchange auth_code if present)
			if err := qbIntegration.Client.EnsureValidAccessToken(exchangeCtx); err != nil {
				s.Logger.Error(ctx, "failed to exchange QuickBooks auth code for tokens",
					"connection_id", conn.ID,
					"error", err)
				// Don't fail connection creation, but log the error
				// User will need to re-authenticate
			} else {
				s.Logger.Info(ctx, "successfully exchanged QuickBooks auth code for tokens",
					"connection_id", conn.ID)
			}
		}
	}

	return dto.ToConnectionResponse(conn), nil
}

func (s *connectionService) validateStorageReachable(ctx context.Context, conn *connection.Connection) error {
	if !connection.IsStorageProvider(conn.ProviderType) {
		return nil
	}
	if s.IntegrationFactory == nil {
		return nil
	}

	// Customer-owned S3 carries only keys; each export is probed against its own bucket.
	isManaged := conn.IsFlexpriceManagedStorage()
	if conn.ProviderType == types.SecretProviderS3 && !isManaged {
		return s.IntegrationFactory.ValidateS3Credentials(conn)
	}

	var bucket string
	if conn.SyncConfig != nil && conn.SyncConfig.Storage != nil {
		bucket = conn.SyncConfig.Storage.Bucket
	}

	storageProvider, err := s.IntegrationFactory.GetStorageProviderForConnection(ctx, conn)
	if err != nil {
		s.Logger.Error(ctx, "failed to build storage provider for connection validation",
			"connection_id", conn.ID,
			"provider_type", conn.ProviderType,
			"error", err)
		return ierr.WithError(err).
			WithHintf("Could not validate the %s connection for bucket %q.", conn.ProviderType, bucket).
			Mark(ierr.ErrValidation)
	}

	// Bound a slow bucket probe.
	verifyCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	err = storageProvider.ValidateConnection(verifyCtx)
	cancel()
	if err != nil {
		// Allow: export creds may be object-scoped.
		s.Logger.Info(ctx, "storage connection reachability probe failed; allowing connection (bucket-level probe may lack permission an object-scoped export credential does not need)",
			"connection_id", conn.ID,
			"provider_type", conn.ProviderType,
			"bucket", bucket,
			"error", err)
	}

	return nil
}

// checkExportDestination accepts published customer S3 connections only.
func checkExportDestination(conn *connection.Connection) error {
	if conn.Status != types.StatusPublished {
		return ierr.NewError("connection is not active").
			WithHint("Choose a published storage connection").
			WithReportableDetails(map[string]interface{}{"connection_id": conn.ID}).
			Mark(ierr.ErrValidation)
	}
	if conn.IsFlexpriceManagedStorage() {
		return ierr.NewError("Flexprice-managed storage cannot be a destination").
			WithHint("Remove destinations to export to Flexprice storage.").
			WithReportableDetails(map[string]interface{}{"connection_id": conn.ID}).
			Mark(ierr.ErrValidation)
	}
	if conn.ProviderType == types.SecretProviderGCS {
		return ierr.NewError("custom GCS storage is not supported").
			WithHint("Only Flexprice-managed GCS storage is supported").
			Mark(ierr.ErrValidation)
	}
	if conn.ProviderType != types.SecretProviderS3 {
		return ierr.NewError("This connection is not a storage connection.").
			WithHint("Choose an S3 storage connection.").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// SetupConnection issues the values a provider's connection needs from Flexprice before it can be
// created. Until they expire every call returns the same values, so whatever the tenant already
// configured on the provider side stays valid while setup is reopened.
func (s *connectionService) SetupConnection(ctx context.Context, req dto.ConnectionSetupRequest) (*dto.ConnectionSetupResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	var issued types.ConnectionIssuedValues
	switch req.ProviderType {
	case types.SecretProviderAWSMarketplace:
		// The value has to be unguessable, so it is CSPRNG output, not a ULID, and carries no tenant
		// or environment ID.
		externalID, err := generateSecureRandomHex(32)
		if err != nil {
			return nil, err
		}
		issued.AWSMarketplace = &types.AWSMarketplaceIssuedValues{ExternalID: externalID}
	default:
		return nil, ierr.NewErrorf("provider %s needs no connection setup", req.ProviderType).
			WithHintf("Provider '%s' has no values issued by Flexprice. Create the connection directly.", req.ProviderType).
			Mark(ierr.ErrValidation)
	}

	// The issued values must be readable from whichever replica serves the create call, which a
	// per-process cache cannot promise.
	if s.RedisCache == nil || !s.RedisCache.IsEnabled() {
		return nil, ierr.NewError("connection setup requires redis").
			WithHint("Connection setup is not available on this deployment because Redis is not enabled.").
			Mark(ierr.ErrSystem)
	}

	encoded, err := json.Marshal(issued)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Could not prepare the connection setup. Please try again.").
			Mark(ierr.ErrSystem)
	}

	// SetNX keeps values already issued, so a reopened setup or a racing call gets those back
	// instead of replacing them.
	issuedKey := cache.GenerateKey(ctx, cache.PrefixConnectionIssuedValues, req.ProviderType)
	stored, err := s.RedisCache.TrySetNX(ctx, issuedKey, string(encoded), connectionIssuedValuesTTL)
	if err != nil {
		s.Logger.Error(ctx, "failed to store connection issued values", "provider_type", req.ProviderType, "error", err)
		return nil, ierr.WithError(err).
			WithHint("Could not prepare the connection setup. Please try again.").
			Mark(ierr.ErrSystem)
	}

	if !stored {
		existing, err := s.getConnectionIssuedValues(ctx, req.ProviderType)
		if err != nil {
			return nil, err
		}
		issued = *existing
	}

	return &dto.ConnectionSetupResponse{
		ProviderType:   req.ProviderType,
		AWSMarketplace: issued.AWSMarketplace,
	}, nil
}

// getConnectionIssuedValues returns the values SetupConnection issued for the provider, or a
// validation error when setup was never opened or the values have expired. A Redis failure is a
// system error, so the tenant retries instead of replacing values already configured with the
// provider.
func (s *connectionService) getConnectionIssuedValues(ctx context.Context, provider types.SecretProvider) (*types.ConnectionIssuedValues, error) {
	if s.RedisCache == nil || !s.RedisCache.IsEnabled() {
		return nil, ierr.NewError("connection setup requires redis").
			WithHint("Connection setup is not available on this deployment because Redis is not enabled.").
			Mark(ierr.ErrSystem)
	}

	value, found, err := s.RedisCache.ForceCacheGetWithError(ctx, cache.GenerateKey(ctx, cache.PrefixConnectionIssuedValues, provider))
	if err != nil {
		s.Logger.Error(ctx, "failed to read connection issued values", "provider_type", provider, "error", err)
		return nil, ierr.WithError(err).
			WithHint("Could not read the connection setup. Please try again in a few minutes before changing anything with the provider.").
			Mark(ierr.ErrSystem)
	}
	encoded, isString := value.(string)
	if !found || !isString {
		return nil, ierr.NewErrorf("no issued connection values for provider %s", provider).
			WithHint("The setup for this connection has expired or was never started. Open the connection setup again to get new values, configure them with the provider, then create the connection.").
			Mark(ierr.ErrValidation)
	}

	var issued types.ConnectionIssuedValues
	if err := json.Unmarshal([]byte(encoded), &issued); err != nil {
		return nil, ierr.WithError(err).
			WithHint("Could not read the connection setup. Open the connection setup again.").
			Mark(ierr.ErrSystem)
	}
	return &issued, nil
}

func (s *connectionService) GetConnection(ctx context.Context, id string) (*dto.ConnectionResponse, error) {
	s.Logger.Debug(ctx, "getting connection", "connection_id", id)

	conn, err := s.ConnectionRepo.Get(ctx, id)
	if err != nil {
		s.Logger.Error(ctx, "failed to get connection", "error", err, "connection_id", id)
		return nil, err
	}

	return dto.ToConnectionResponse(conn), nil
}

func (s *connectionService) GetConnections(ctx context.Context, filter *types.ConnectionFilter) (*dto.ListConnectionsResponse, error) {
	s.Logger.Debug(ctx, "getting connections", "filter", filter)

	if err := NewBillingEntityService(s.ServiceParams).ValidateFilter(ctx, filter.BillingEntityID); err != nil {
		return nil, err
	}

	connections, err := s.ConnectionRepo.List(ctx, filter)
	if err != nil {
		s.Logger.Error(ctx, "failed to get connections", "error", err)
		return nil, err
	}

	total, err := s.ConnectionRepo.Count(ctx, filter)
	if err != nil {
		s.Logger.Error(ctx, "failed to count connections", "error", err)
		return nil, err
	}

	responses := dto.ToConnectionResponses(connections)
	return &dto.ListConnectionsResponse{
		Connections: responses,
		Total:       total,
		Limit:       filter.GetLimit(),
		Offset:      filter.GetOffset(),
	}, nil
}

// Forces bucket/prefix to prevent cross-tenant access.
func (s *connectionService) applyManagedStorageConfig(ctx context.Context, conn *connection.Connection) error {
	if !conn.IsFlexpriceManagedStorage() {
		return nil
	}

	keyPrefix := fmt.Sprintf("%s/%s", conn.TenantID, conn.EnvironmentID)

	switch conn.ProviderType {
	case types.SecretProviderS3:
		if err := s.Config.FlexpriceS3Exports.Validate(); err != nil {
			return err
		}
		conn.SyncConfig.Storage.Bucket = s.Config.FlexpriceS3Exports.Bucket
		conn.SyncConfig.Storage.Region = s.Config.FlexpriceS3Exports.Region
		conn.SyncConfig.Storage.KeyPrefix = keyPrefix
		s.Logger.Info(ctx, "configured flexprice-managed S3 destination",
			"connection_id", conn.ID,
			"bucket", conn.SyncConfig.Storage.Bucket,
			"region", conn.SyncConfig.Storage.Region,
			"key_prefix", conn.SyncConfig.Storage.KeyPrefix,
			"credential_source", s.Config.FlexpriceS3Exports.ResolvedCredentialSource(),
			"tenant_id", conn.TenantID,
			"environment_id", conn.EnvironmentID)
	case types.SecretProviderGCS:
		if err := s.Config.FlexpriceGCSExports.Validate(); err != nil {
			return err
		}
		conn.SyncConfig.Storage.Bucket = s.Config.FlexpriceGCSExports.Bucket
		// GCS has no region.
		conn.SyncConfig.Storage.Region = ""
		conn.SyncConfig.Storage.KeyPrefix = keyPrefix
		s.Logger.Info(ctx, "configured flexprice-managed GCS destination",
			"connection_id", conn.ID,
			"bucket", conn.SyncConfig.Storage.Bucket,
			"key_prefix", conn.SyncConfig.Storage.KeyPrefix,
			"tenant_id", conn.TenantID,
			"environment_id", conn.EnvironmentID)
	}

	return nil
}

// refuseMailboxConnection keeps a mailbox's address and grant to its provider's sign-in, so it cannot be edited.
func refuseMailboxConnection(conn *connection.Connection) error {
	if conn.ProviderType != types.SecretProviderNylas {
		return nil
	}

	return ierr.NewError("mailbox connections cannot be edited").
		WithHint("Reconnect or disconnect a mailbox from Integrations > Email").
		Mark(ierr.ErrValidation)
}

// deleteMailbox removes a mailbox, which revokes its Nylas grant, so like connecting one it is for a super_admin.
func (s *connectionService) deleteMailbox(ctx context.Context, id string) error {
	if !types.IsSuperAdminUser(ctx) {
		return ierr.NewError("only super_admin users can disconnect a mailbox").
			WithHint("Ask a tenant super_admin to disconnect this mailbox").
			Mark(ierr.ErrPermissionDenied)
	}

	return NewEmailSenderService(s.ServiceParams).DeleteEmailSender(ctx, id)
}

func (s *connectionService) UpdateConnection(ctx context.Context, id string, req dto.UpdateConnectionRequest) (*dto.ConnectionResponse, error) {
	s.Logger.Debug(ctx, "updating connection", "connection_id", id)

	// Get existing connection
	conn, err := s.ConnectionRepo.Get(ctx, id)
	if err != nil {
		s.Logger.Error(ctx, "failed to get connection for update", "error", err, "connection_id", id)
		return nil, err
	}
	if err := refuseMailboxConnection(conn); err != nil {
		return nil, err
	}

	if err := req.SyncConfig.ValidateForProvider(conn.ProviderType); err != nil {
		return nil, err
	}

	changed := false
	if req.Name != "" && req.Name != conn.Name {
		conn.Name = req.Name
		changed = true
	}

	if req.Metadata != nil {
		// TODO(FLE-3119): Prevent double billing when switching marketplace usage policies.
		conn.Metadata = req.Metadata
		if _, err := conn.MarketplaceUsage(); err != nil {
			return nil, err
		}
		changed = true
	}

	if req.SyncConfig != nil {
		syncChanged, err := jsonChanged(conn.SyncConfig, req.SyncConfig)
		if err != nil {
			return nil, err
		}
		conn.SyncConfig = req.SyncConfig
		changed = changed || syncChanged
	}

	secretsBefore, err := json.Marshal(conn.EncryptedSecretData)
	if err != nil {
		return nil, err
	}

	// Re-apply to block cross-tenant redirect.
	if err := s.applyManagedStorageConfig(ctx, conn); err != nil {
		return nil, err
	}

	// Update encrypted_secret_data if provided (e.g., webhook_verifier_token)
	// Only process if there's actual provider-specific data (not just an empty wrapper struct)
	if req.EncryptedSecretData != nil && req.EncryptedSecretData.QuickBooks != nil {
		// Encrypt and merge the new secret data with existing data
		encryptedMetadata, err := s.encryptMetadata(*req.EncryptedSecretData, conn.ProviderType)
		if err != nil {
			s.Logger.Error(ctx, "failed to encrypt connection metadata during update", "error", err, "connection_id", id)
			return nil, err
		}

		// Merge with existing encrypted_secret_data for QuickBooks
		// This ensures we don't overwrite existing tokens (access_token, refresh_token, etc.)
		if conn.ProviderType == types.SecretProviderQuickBooks {
			existingData := conn.EncryptedSecretData
			if existingData.QuickBooks == nil {
				existingData.QuickBooks = &types.QuickBooksConnectionMetadata{}
			}
			if encryptedMetadata.QuickBooks != nil && encryptedMetadata.QuickBooks.WebhookVerifierToken != "" {
				// Only update webhook_verifier_token, don't overwrite access_token, refresh_token, etc.
				existingData.QuickBooks.WebhookVerifierToken = encryptedMetadata.QuickBooks.WebhookVerifierToken
			}
			conn.EncryptedSecretData = existingData
		}
	}

	// Accept flat encrypted_secret_data (create-style keys) for providers that support
	// partial secret updates below.
	if req.EncryptedSecretData == nil && len(req.FlatEncryptedSecretData) > 0 {
		structured := dto.ConvertFlatMetadataToStructured(req.FlatEncryptedSecretData, conn.ProviderType)
		req.EncryptedSecretData = &structured
	}

	// Zoho Books: merge webhook_secret only (plaintext from API → encrypted at rest)
	if req.EncryptedSecretData != nil && req.EncryptedSecretData.ZohoBooks != nil && req.EncryptedSecretData.ZohoBooks.WebhookSecret != "" {
		if conn.ProviderType != types.SecretProviderZohoBooks {
			return nil, ierr.NewError("webhook_secret update is only valid for zoho_books connections").
				Mark(ierr.ErrValidation)
		}
		if conn.EncryptedSecretData.ZohoBooks == nil {
			return nil, ierr.NewError("Zoho Books connection metadata is missing").
				Mark(ierr.ErrValidation)
		}
		encWS, encErr := s.encryptionService.Encrypt(req.EncryptedSecretData.ZohoBooks.WebhookSecret)
		if encErr != nil {
			s.Logger.Error(ctx, "failed to encrypt Zoho webhook secret", "error", encErr, "connection_id", id)
			return nil, encErr
		}
		conn.EncryptedSecretData.ZohoBooks.WebhookSecret = encWS
	}

	// Whop: merge webhook_secret only (plaintext from API → encrypted at rest)
	if req.EncryptedSecretData != nil && req.EncryptedSecretData.Whop != nil && req.EncryptedSecretData.Whop.WebhookSecret != "" {
		if conn.ProviderType != types.SecretProviderWhop {
			return nil, ierr.NewError("webhook_secret update is only valid for whop connections").
				Mark(ierr.ErrValidation)
		}
		if conn.EncryptedSecretData.Whop == nil {
			return nil, ierr.NewError("Whop connection metadata is missing").
				Mark(ierr.ErrValidation)
		}
		encWS, encErr := s.encryptionService.Encrypt(req.EncryptedSecretData.Whop.WebhookSecret)
		if encErr != nil {
			s.Logger.Error(ctx, "failed to encrypt Whop webhook secret", "error", encErr, "connection_id", id)
			return nil, encErr
		}
		conn.EncryptedSecretData.Whop.WebhookSecret = encWS
	}

	// Stripe: merge only the keys provided.
	if req.EncryptedSecretData != nil && req.EncryptedSecretData.Stripe != nil {
		if conn.ProviderType != types.SecretProviderStripe {
			return nil, ierr.NewError("stripe secret update is only valid for stripe connections").
				Mark(ierr.ErrValidation)
		}
		if conn.EncryptedSecretData.Stripe == nil {
			conn.EncryptedSecretData.Stripe = &types.StripeConnectionMetadata{}
		}
		stored := conn.EncryptedSecretData.Stripe
		incoming := req.EncryptedSecretData.Stripe
		for _, field := range []struct {
			value  string
			target *string
		}{
			{incoming.SecretKey, &stored.SecretKey},
			{incoming.PublishableKey, &stored.PublishableKey},
			{incoming.WebhookSecret, &stored.WebhookSecret},
		} {
			if field.value == "" {
				continue
			}
			encrypted, encErr := s.encryptionService.Encrypt(field.value)
			if encErr != nil {
				s.Logger.Error(ctx, "failed to encrypt Stripe secret", "error", encErr, "connection_id", id)
				return nil, encErr
			}
			*field.target = encrypted
		}
		if incoming.AccountID != "" {
			stored.AccountID = incoming.AccountID
		}
	}

	// Chargebee: merge webhook_username and webhook_password so legacy
	// connections predating the mandatory-creds-at-create check can migrate
	// without delete-and-recreate. Both fields must be provided together — a
	// mismatched pair would leave the connection in a broken state that the
	// webhook handler rejects with 401.
	if req.EncryptedSecretData != nil && req.EncryptedSecretData.Chargebee != nil &&
		(req.EncryptedSecretData.Chargebee.WebhookUsername != "" || req.EncryptedSecretData.Chargebee.WebhookPassword != "") {
		if conn.ProviderType != types.SecretProviderChargebee {
			return nil, ierr.NewError("chargebee webhook credential update is only valid for chargebee connections").
				Mark(ierr.ErrValidation)
		}
		if req.EncryptedSecretData.Chargebee.WebhookUsername == "" || req.EncryptedSecretData.Chargebee.WebhookPassword == "" {
			return nil, ierr.NewError("webhook_username and webhook_password must be provided together").
				WithHint("Update both webhook_username and webhook_password in the same request").
				Mark(ierr.ErrValidation)
		}
		if conn.EncryptedSecretData.Chargebee == nil {
			return nil, ierr.NewError("Chargebee connection metadata is missing").
				Mark(ierr.ErrValidation)
		}
		encUser, encErr := s.encryptionService.Encrypt(req.EncryptedSecretData.Chargebee.WebhookUsername)
		if encErr != nil {
			s.Logger.Error(ctx, "failed to encrypt Chargebee webhook username", "error", encErr, "connection_id", id)
			return nil, encErr
		}
		encPass, encErr := s.encryptionService.Encrypt(req.EncryptedSecretData.Chargebee.WebhookPassword)
		if encErr != nil {
			s.Logger.Error(ctx, "failed to encrypt Chargebee webhook password", "error", encErr, "connection_id", id)
			return nil, encErr
		}
		conn.EncryptedSecretData.Chargebee.WebhookUsername = encUser
		conn.EncryptedSecretData.Chargebee.WebhookPassword = encPass
	}

	// S3: the key pair rotates as one unit; an omitted session token is cleared.
	if req.EncryptedSecretData != nil && req.EncryptedSecretData.S3 != nil {
		if conn.ProviderType != types.SecretProviderS3 {
			return nil, ierr.NewError("s3 secret update is only valid for s3 connections").
				Mark(ierr.ErrValidation)
		}
		incoming := req.EncryptedSecretData.S3
		if incoming.AWSAccessKeyID == "" || incoming.AWSSecretAccessKey == "" {
			return nil, ierr.NewError("aws_access_key_id and aws_secret_access_key must be provided together").
				WithHint("Send both AWS keys to rotate S3 credentials").
				Mark(ierr.ErrValidation)
		}
		encrypted, encErr := s.encryptMetadata(types.ConnectionMetadata{S3: incoming}, types.SecretProviderS3)
		if encErr != nil {
			s.Logger.Error(ctx, "failed to encrypt S3 credentials", "error", encErr, "connection_id", id)
			return nil, encErr
		}
		conn.EncryptedSecretData.S3 = encrypted.S3
	}

	secretsChanged, err := jsonChanged(json.RawMessage(secretsBefore), conn.EncryptedSecretData)
	if err != nil {
		return nil, err
	}
	if !changed && !secretsChanged {
		return dto.ToConnectionResponse(conn), nil
	}

	conn.UpdatedAt = clock.Now()
	conn.UpdatedBy = types.GetUserID(ctx)

	// Validate reachability before persisting.
	if err := s.validateStorageReachable(ctx, conn); err != nil {
		return nil, err
	}

	if err := s.ConnectionRepo.Update(ctx, conn); err != nil {
		s.Logger.Error(ctx, "failed to update connection", "error", err, "connection_id", id)
		return nil, err
	}

	s.Logger.Info(ctx, "connection updated successfully", "connection_id", conn.ID)
	return dto.ToConnectionResponse(conn), nil
}

// jsonChanged reports whether a and b serialise to different JSON.
func jsonChanged(a, b any) (bool, error) {
	before, err := json.Marshal(a)
	if err != nil {
		return false, err
	}
	after, err := json.Marshal(b)
	if err != nil {
		return false, err
	}
	return !bytes.Equal(before, after), nil
}

func (s *connectionService) DeleteConnection(ctx context.Context, id string) error {
	s.Logger.Debug(ctx, "deleting connection", "connection_id", id)

	// Get existing connection
	conn, err := s.ConnectionRepo.Get(ctx, id)
	if err != nil {
		s.Logger.Error(ctx, "failed to get connection for deletion", "error", err, "connection_id", id)
		return err
	}
	if conn.ProviderType == types.SecretProviderNylas {
		return s.deleteMailbox(ctx, id)
	}

	scheduledTaskService := NewScheduledTaskService(
		s.ScheduledTaskRepo,
		s.TaskRepo,
		s.ConnectionRepo,
		exportschedule.NewScheduler(temporalService.GetGlobalTemporalClient(), s.Logger),
		s.Logger,
		s.Config,
		s.StorageResolver,
		s.RBAC,
		nil,
		nil,
		nil,
	)

	if err := scheduledTaskService.RemoveConnection(ctx, conn.ID); err != nil {
		s.Logger.Error(ctx, "failed to remove connection from exports", "error", err, "connection_id", id)
		return err
	}

	conn.UpdatedAt = clock.Now()
	conn.UpdatedBy = types.GetUserID(ctx)

	if err := s.ConnectionRepo.Delete(ctx, conn); err != nil {
		s.Logger.Error(ctx, "failed to delete connection", "error", err, "connection_id", id)
		return err
	}

	s.Logger.Info(ctx, "connection deleted successfully", "connection_id", conn.ID)
	return nil
}

func errConnectionExists(ctx context.Context, existing *connection.Connection, owner *string) error {
	hint := fmt.Sprintf(connectionExistsHint, existing.ProviderType) + " in this environment"
	details := map[string]any{
		"provider_type":          existing.ProviderType,
		"tenant_id":              types.GetTenantID(ctx),
		"environment_id":         types.GetEnvironmentID(ctx),
		"existing_connection_id": existing.ID,
	}
	if owner != nil {
		hint = fmt.Sprintf(connectionExistsHint, existing.ProviderType) + " for this billing entity"
		details["billing_entity_id"] = *owner
	}
	return ierr.NewError("connection already exists").
		WithHint(hint).
		WithReportableDetails(details).
		Mark(ierr.ErrAlreadyExists)
}

func errStorageHasNoEntity(provider types.SecretProvider) error {
	return ierr.NewError("storage connections have no billing entity").
		WithHintf("%s connections are shared by all billing entities and cannot belong to one", provider).
		Mark(ierr.ErrValidation)
}
