package dto

import (
	"encoding/json"
	"strings"

	"github.com/flexprice/flexprice/internal/domain/connection"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
)

// CreateConnectionRequest represents the request to create a connection
type CreateConnectionRequest struct {
	// ID is an optional client-generated connection id (conn_ followed by a ULID); generated when empty.
	ID                  string                   `json:"id,omitempty"`
	Name                string                   `json:"name" validate:"required,max=255"`
	ProviderType        types.SecretProvider     `json:"provider_type" validate:"required"`
	EncryptedSecretData types.ConnectionMetadata `json:"encrypted_secret_data,omitempty"`
	// Metadata holds provider-specific non-secret settings.
	// For Paddle: use {"redirect_url": "https://..."} as the success URL where customers
	// are redirected after payment. Backend appends &_success=<redirect_url> to Paddle
	// checkout URLs before storing/sending them.
	// For Moyasar: use {"success_url": "...", "cancel_url": "..."} to control where
	// customers land after paying or cancelling on Moyasar's hosted invoice page.
	Metadata   map[string]interface{} `json:"metadata,omitempty"`
	SyncConfig *types.SyncConfig      `json:"sync_config,omitempty" validate:"omitempty,dive"`
	// BillingEntityID owns the connection; only accepted when billing entities are enabled. Storage providers have no owner.
	BillingEntityID *string `json:"billing_entity_id,omitempty"`
}

// ValidateConnectionID rejects a client-generated connection id that is not conn_ followed by a ULID.
func ValidateConnectionID(id string) error {
	if id == "" || types.IsPrefixedUUID(id, types.UUID_PREFIX_CONNECTION) {
		return nil
	}
	return ierr.NewError("invalid connection id").
		WithHint("id must be conn_ followed by a ULID").
		WithReportableDetails(map[string]any{"id": id}).
		Mark(ierr.ErrValidation)
}

// UnmarshalJSON custom unmarshaling to handle flat metadata structure
func (req *CreateConnectionRequest) UnmarshalJSON(data []byte) error {
	// First, unmarshal to a temporary struct to get the raw data
	var temp struct {
		ID                  string                 `json:"id,omitempty"`
		Name                string                 `json:"name"`
		ProviderType        types.SecretProvider   `json:"provider_type"`
		EncryptedSecretData map[string]interface{} `json:"encrypted_secret_data,omitempty"`
		Metadata            map[string]interface{} `json:"metadata,omitempty"`
		SyncConfig          *types.SyncConfig      `json:"sync_config,omitempty"`
		BillingEntityID     *string                `json:"billing_entity_id,omitempty"`
	}

	if err := json.Unmarshal(data, &temp); err != nil {
		return err
	}

	// Set the basic fields
	req.ID = temp.ID
	req.Name = temp.Name
	req.ProviderType = temp.ProviderType
	req.Metadata = temp.Metadata
	req.SyncConfig = temp.SyncConfig
	req.BillingEntityID = temp.BillingEntityID

	// Convert flat encrypted secret data to structured format based on provider_type
	if temp.EncryptedSecretData != nil {
		req.EncryptedSecretData = ConvertFlatMetadataToStructured(temp.EncryptedSecretData, temp.ProviderType)
	}

	return nil
}

// ConvertFlatMetadataToStructured maps a flat encrypted_secret_data object (same shape clients use on create)
// into types.ConnectionMetadata for the given provider.
func ConvertFlatMetadataToStructured(flatMetadata map[string]interface{}, providerType types.SecretProvider) types.ConnectionMetadata {
	switch providerType {
	case types.SecretProviderStripe:
		stripeMetadata := &types.StripeConnectionMetadata{}

		if pk, ok := flatMetadata["publishable_key"].(string); ok {
			stripeMetadata.PublishableKey = pk
		}
		if sk, ok := flatMetadata["secret_key"].(string); ok {
			stripeMetadata.SecretKey = sk
		}
		if ws, ok := flatMetadata["webhook_secret"].(string); ok {
			stripeMetadata.WebhookSecret = ws
		}
		if aid, ok := flatMetadata["account_id"].(string); ok {
			stripeMetadata.AccountID = aid
		}

		return types.ConnectionMetadata{
			Stripe: stripeMetadata,
		}

	case types.SecretProviderS3:
		s3Metadata := &types.S3ConnectionMetadata{}

		if accessKey, ok := flatMetadata["aws_access_key_id"].(string); ok {
			s3Metadata.AWSAccessKeyID = accessKey
		}
		if secretKey, ok := flatMetadata["aws_secret_access_key"].(string); ok {
			s3Metadata.AWSSecretAccessKey = secretKey
		}
		if sessionToken, ok := flatMetadata["aws_session_token"].(string); ok {
			s3Metadata.AWSSessionToken = sessionToken
		}

		return types.ConnectionMetadata{
			S3: s3Metadata,
		}

	case types.SecretProviderHubSpot:
		hubspotMetadata := &types.HubSpotConnectionMetadata{}

		if accessToken, ok := flatMetadata["access_token"].(string); ok {
			hubspotMetadata.AccessToken = accessToken
		}
		if clientSecret, ok := flatMetadata["client_secret"].(string); ok {
			hubspotMetadata.ClientSecret = clientSecret
		}
		if appID, ok := flatMetadata["app_id"].(string); ok {
			hubspotMetadata.AppID = appID
		}

		return types.ConnectionMetadata{
			HubSpot: hubspotMetadata,
		}

	case types.SecretProviderRazorpay:
		razorpayMetadata := &types.RazorpayConnectionMetadata{}

		if keyID, ok := flatMetadata["key_id"].(string); ok {
			razorpayMetadata.KeyID = keyID
		}
		if secretKey, ok := flatMetadata["secret_key"].(string); ok {
			razorpayMetadata.SecretKey = secretKey
		}
		if webhookSecret, ok := flatMetadata["webhook_secret"].(string); ok {
			razorpayMetadata.WebhookSecret = webhookSecret
		}

		return types.ConnectionMetadata{
			Razorpay: razorpayMetadata,
		}

	case types.SecretProviderChargebee:
		chargebeeMetadata := &types.ChargebeeConnectionMetadata{}

		if site, ok := flatMetadata["site"].(string); ok {
			chargebeeMetadata.Site = site
		}
		if apiKey, ok := flatMetadata["api_key"].(string); ok {
			chargebeeMetadata.APIKey = apiKey
		}
		if webhookSecret, ok := flatMetadata["webhook_secret"].(string); ok {
			chargebeeMetadata.WebhookSecret = webhookSecret
		}
		if webhookUsername, ok := flatMetadata["webhook_username"].(string); ok {
			chargebeeMetadata.WebhookUsername = webhookUsername
		}
		if webhookPassword, ok := flatMetadata["webhook_password"].(string); ok {
			chargebeeMetadata.WebhookPassword = webhookPassword
		}
		if gatewayAccountID, ok := flatMetadata["gateway_account_id"].(string); ok {
			chargebeeMetadata.GatewayAccountID = gatewayAccountID
		}

		return types.ConnectionMetadata{
			Chargebee: chargebeeMetadata,
		}

	case types.SecretProviderQuickBooks:
		qbMetadata := &types.QuickBooksConnectionMetadata{}

		// Required fields
		if clientID, ok := flatMetadata["client_id"].(string); ok {
			qbMetadata.ClientID = clientID
		}
		if clientSecret, ok := flatMetadata["client_secret"].(string); ok {
			qbMetadata.ClientSecret = clientSecret
		}
		if realmID, ok := flatMetadata["realm_id"].(string); ok {
			qbMetadata.RealmID = realmID
		}
		if environment, ok := flatMetadata["environment"].(string); ok {
			qbMetadata.Environment = strings.ToLower(strings.TrimSpace(environment))
		}

		// Required for initial token exchange (captured from OAuth redirect)
		if authCode, ok := flatMetadata["auth_code"].(string); ok {
			qbMetadata.AuthCode = authCode
		}
		if redirectURI, ok := flatMetadata["redirect_uri"].(string); ok {
			qbMetadata.RedirectURI = redirectURI
		}

		if accessToken, ok := flatMetadata["access_token"].(string); ok {
			qbMetadata.AccessToken = accessToken
		}
		if refreshToken, ok := flatMetadata["refresh_token"].(string); ok {
			qbMetadata.RefreshToken = refreshToken
		}

		// Optional config
		if incomeAccountID, ok := flatMetadata["income_account_id"].(string); ok {
			qbMetadata.IncomeAccountID = incomeAccountID
		}

		return types.ConnectionMetadata{
			QuickBooks: qbMetadata,
		}

	case types.SecretProviderNomod:
		nomodMetadata := &types.NomodConnectionMetadata{}

		if apiKey, ok := flatMetadata["api_key"].(string); ok {
			nomodMetadata.APIKey = apiKey
		}
		if webhookSecret, ok := flatMetadata["webhook_secret"].(string); ok {
			nomodMetadata.WebhookSecret = webhookSecret
		}

		return types.ConnectionMetadata{
			Nomod: nomodMetadata,
		}

	case types.SecretProviderTabs:
		tabsMetadata := &types.TabsConnectionMetadata{}

		if apiKey, ok := flatMetadata["api_key"].(string); ok {
			tabsMetadata.APIKey = apiKey
		}

		return types.ConnectionMetadata{
			Tabs: tabsMetadata,
		}

	case types.SecretProviderAWSMarketplace:
		awsMarketplaceSecrets := &types.AWSMarketplaceConnectionSecrets{}

		if roleArn, ok := flatMetadata["role_arn"].(string); ok {
			awsMarketplaceSecrets.RoleArn = roleArn
		}
		if externalID, ok := flatMetadata["external_id"].(string); ok {
			awsMarketplaceSecrets.ExternalID = externalID
		}

		return types.ConnectionMetadata{
			AWSMarketplace: awsMarketplaceSecrets,
		}

	case types.SecretProviderGCPMarketplace:
		gcpMarketplaceSecrets := &types.GCPMarketplaceConnectionSecrets{}

		if credentialsJSON, ok := flatMetadata["credentials_json"].(string); ok {
			gcpMarketplaceSecrets.CredentialsJSON = credentialsJSON
		}

		return types.ConnectionMetadata{
			GCPMarketplace: gcpMarketplaceSecrets,
		}

	case types.SecretProviderAzureMarketplace:
		azureMarketplaceSecrets := &types.AzureMarketplaceConnectionSecrets{}

		if tenantID, ok := flatMetadata["tenant_id"].(string); ok {
			azureMarketplaceSecrets.TenantID = tenantID
		}
		if clientID, ok := flatMetadata["client_id"].(string); ok {
			azureMarketplaceSecrets.ClientID = clientID
		}
		if clientSecret, ok := flatMetadata["client_secret"].(string); ok {
			azureMarketplaceSecrets.ClientSecret = clientSecret
		}

		return types.ConnectionMetadata{
			AzureMarketplace: azureMarketplaceSecrets,
		}

	case types.SecretProviderMoyasar:
		moyasarMetadata := &types.MoyasarConnectionMetadata{}

		if publishableKey, ok := flatMetadata["publishable_key"].(string); ok {
			moyasarMetadata.PublishableKey = publishableKey
		}
		if secretKey, ok := flatMetadata["secret_key"].(string); ok {
			moyasarMetadata.SecretKey = secretKey
		}
		if webhookSecret, ok := flatMetadata["webhook_secret"].(string); ok {
			moyasarMetadata.WebhookSecret = webhookSecret
		}

		return types.ConnectionMetadata{
			Moyasar: moyasarMetadata,
		}

	case types.SecretProviderPaddle:
		paddleMetadata := &types.PaddleConnectionMetadata{}

		if apiKey, ok := flatMetadata["api_key"].(string); ok {
			paddleMetadata.APIKey = apiKey
		}
		if webhookSecret, ok := flatMetadata["webhook_secret"].(string); ok {
			paddleMetadata.WebhookSecret = webhookSecret
		}
		if clientSideToken, ok := flatMetadata["client_side_token"].(string); ok {
			paddleMetadata.ClientSideToken = clientSideToken
		}

		return types.ConnectionMetadata{
			Paddle: paddleMetadata,
		}

	case types.SecretProviderWhop:
		whopMetadata := &types.WhopConnectionMetadata{}
		if v, ok := flatMetadata["api_key"].(string); ok {
			whopMetadata.APIKey = v
		}
		if v, ok := flatMetadata["company_id"].(string); ok {
			whopMetadata.CompanyID = v
		}
		if v, ok := flatMetadata["product_id"].(string); ok {
			whopMetadata.ProductID = v
		}
		if v, ok := flatMetadata["webhook_secret"].(string); ok {
			whopMetadata.WebhookSecret = v
		}
		return types.ConnectionMetadata{
			Whop: whopMetadata,
		}

	case types.SecretProviderZohoBooks:
		zohoMetadata := &types.ZohoBooksConnectionMetadata{}
		if v, ok := flatMetadata["client_id"].(string); ok {
			zohoMetadata.ClientID = v
		}
		if v, ok := flatMetadata["client_secret"].(string); ok {
			zohoMetadata.ClientSecret = v
		}
		if v, ok := flatMetadata["refresh_token"].(string); ok {
			zohoMetadata.RefreshToken = v
		}
		if v, ok := flatMetadata["access_token"].(string); ok {
			zohoMetadata.AccessToken = v
		}
		if v, ok := flatMetadata["auth_code"].(string); ok {
			zohoMetadata.AuthCode = v
		}
		if v, ok := flatMetadata["redirect_uri"].(string); ok {
			zohoMetadata.RedirectURI = v
		}
		if v, ok := flatMetadata["api_domain"].(string); ok {
			zohoMetadata.APIDomain = v
		}
		if v, ok := flatMetadata["accounts_server"].(string); ok {
			zohoMetadata.AccountsURL = v
		}
		if v, ok := flatMetadata["location"].(string); ok {
			zohoMetadata.Location = v
		}
		if v, ok := flatMetadata["organization_id"].(string); ok {
			zohoMetadata.OrganizationID = v
		}
		if v, ok := flatMetadata["organization_name"].(string); ok {
			zohoMetadata.OrganizationName = v
		}
		if v, ok := flatMetadata["scopes"].(string); ok {
			zohoMetadata.Scopes = v
		}
		if v, ok := flatMetadata["access_token_expires_at"].(string); ok {
			zohoMetadata.AccessTokenExpiresAt = v
		}
		if v, ok := flatMetadata["oauth_session_data"].(string); ok {
			zohoMetadata.OAuthSessionData = v
		}
		if v, ok := flatMetadata["webhook_secret"].(string); ok {
			zohoMetadata.WebhookSecret = v
		}
		return types.ConnectionMetadata{
			ZohoBooks: zohoMetadata,
		}

	default:
		// For other providers or unknown types, use generic format
		return types.ConnectionMetadata{
			Generic: &types.GenericConnectionMetadata{
				Data: flatMetadata,
			},
		}
	}
}

// UpdateConnectionRequest represents the request to update a connection
type UpdateConnectionRequest struct {
	Name                string                    `json:"name,omitempty" validate:"omitempty,max=255"`
	Metadata            map[string]interface{}    `json:"metadata,omitempty"`
	SyncConfig          *types.SyncConfig         `json:"sync_config,omitempty" validate:"omitempty,dive"`
	EncryptedSecretData *types.ConnectionMetadata `json:"encrypted_secret_data,omitempty"` // For updating webhook tokens, etc.
	// FlatEncryptedSecretData is set when the client sends a flat encrypted_secret_data object (create-style keys at top level).
	// It is merged using the connection's provider_type in the service layer. Not serialized.
	FlatEncryptedSecretData map[string]interface{} `json:"-"`
}

func updateRequestMetadataStructPopulated(cm types.ConnectionMetadata) bool {
	return cm.Stripe != nil || cm.S3 != nil || cm.HubSpot != nil || cm.Razorpay != nil ||
		cm.Chargebee != nil || cm.QuickBooks != nil || cm.Nomod != nil || cm.Moyasar != nil ||
		cm.Paddle != nil || cm.ZohoBooks != nil || cm.Whop != nil || cm.Tabs != nil || cm.AWSMarketplace != nil || cm.GCPMarketplace != nil || cm.Generic != nil || cm.Settings != nil
}

// UnmarshalJSON accepts either nested encrypted_secret_data (e.g. {"zoho_books":{"webhook_secret":"..."}})
// or a flat object (e.g. {"webhook_secret":"..."}) like CreateConnectionRequest.
func (req *UpdateConnectionRequest) UnmarshalJSON(data []byte) error {
	var temp struct {
		Name                string                 `json:"name"`
		Metadata            map[string]interface{} `json:"metadata,omitempty"`
		SyncConfig          *types.SyncConfig      `json:"sync_config,omitempty"`
		EncryptedSecretData json.RawMessage        `json:"encrypted_secret_data,omitempty"`
	}

	if err := json.Unmarshal(data, &temp); err != nil {
		return err
	}

	req.Name = temp.Name
	req.Metadata = temp.Metadata
	req.SyncConfig = temp.SyncConfig
	req.EncryptedSecretData = nil
	req.FlatEncryptedSecretData = nil

	if len(temp.EncryptedSecretData) == 0 {
		return nil
	}

	var structured types.ConnectionMetadata
	if err := json.Unmarshal(temp.EncryptedSecretData, &structured); err != nil {
		return err
	}
	if updateRequestMetadataStructPopulated(structured) {
		req.EncryptedSecretData = &structured
		return nil
	}

	var flat map[string]interface{}
	if err := json.Unmarshal(temp.EncryptedSecretData, &flat); err != nil {
		return err
	}
	if len(flat) > 0 {
		req.FlatEncryptedSecretData = flat
	}
	return nil
}

// ConnectionResponse represents the response for connection operations
type ConnectionResponse struct {
	ID            string                 `json:"id"`
	Name          string                 `json:"name"`
	ProviderType  types.SecretProvider   `json:"provider_type"`
	EnvironmentID string                 `json:"environment_id"`
	TenantID      string                 `json:"tenant_id"`
	Status        types.Status           `json:"status"`
	Metadata      map[string]interface{} `json:"metadata,omitempty"`
	SyncConfig    *types.SyncConfig      `json:"sync_config,omitempty"`
	// BillingEntityID is the owning billing entity; null when billing entities are off and for storage providers.
	BillingEntityID *string `json:"billing_entity_id"`
	CreatedAt       string  `json:"created_at"`
	UpdatedAt       string  `json:"updated_at"`
	CreatedBy       string  `json:"created_by"`
	UpdatedBy       string  `json:"updated_by"`
}

// ListConnectionsResponse represents the response for listing connections
type ListConnectionsResponse struct {
	Connections []ConnectionResponse `json:"connections"`
	Total       int                  `json:"total"`
	Limit       int                  `json:"limit"`
	Offset      int                  `json:"offset"`
}

// ConnectionSetupRequest asks for the values a provider needs from Flexprice before its connection
// can be created.
type ConnectionSetupRequest struct {
	ProviderType types.SecretProvider `json:"provider_type" validate:"required"`
}

func (r *ConnectionSetupRequest) Validate() error {
	if err := validator.ValidateRequest(r); err != nil {
		return err
	}
	return r.ProviderType.Validate()
}

// ConnectionSetupResponse carries the values Flexprice issued for the requested provider's
// connection, in that provider's block.
type ConnectionSetupResponse struct {
	ProviderType   types.SecretProvider              `json:"provider_type"`
	AWSMarketplace *types.AWSMarketplaceIssuedValues `json:"aws_marketplace,omitempty"`
}

// ToConnection converts CreateConnectionRequest to domain Connection
func (req *CreateConnectionRequest) ToConnection() *connection.Connection {
	return &connection.Connection{
		Name:                req.Name,
		ProviderType:        req.ProviderType,
		EncryptedSecretData: req.EncryptedSecretData,
		Metadata:            req.Metadata,
		SyncConfig:          req.SyncConfig,
	}
}

// ToConnectionResponse converts domain Connection to ConnectionResponse
func ToConnectionResponse(conn *connection.Connection) *ConnectionResponse {
	if conn == nil {
		return nil
	}

	return &ConnectionResponse{
		ID:              conn.ID,
		Name:            conn.Name,
		ProviderType:    conn.ProviderType,
		EnvironmentID:   conn.EnvironmentID,
		TenantID:        conn.TenantID,
		Status:          conn.Status,
		Metadata:        conn.Metadata,
		SyncConfig:      conn.GetSyncConfig(),
		BillingEntityID: conn.BillingEntityID,
		CreatedAt:       conn.CreatedAt.Format("2006-01-02T15:04:05Z07:00"),
		UpdatedAt:       conn.UpdatedAt.Format("2006-01-02T15:04:05Z07:00"),
		CreatedBy:       conn.CreatedBy,
		UpdatedBy:       conn.UpdatedBy,
	}
}

// ToConnectionResponses converts multiple domain Connections to ConnectionResponses
func ToConnectionResponses(connections []*connection.Connection) []ConnectionResponse {
	var responses []ConnectionResponse
	for _, conn := range connections {
		if resp := ToConnectionResponse(conn); resp != nil {
			responses = append(responses, *resp)
		}
	}
	return responses
}
