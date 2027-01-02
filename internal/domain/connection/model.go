package connection

import (
	"time"

	"github.com/flexprice/flexprice/ent"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

// Connection represents an integration connection in the system
type Connection struct {
	ID                  string                   `db:"id" json:"id"`
	Name                string                   `db:"name" json:"name"`
	ProviderType        types.SecretProvider     `db:"provider_type" json:"provider_type"`
	EncryptedSecretData types.ConnectionMetadata `db:"encrypted_secret_data" json:"encrypted_secret_data"`
	Metadata            map[string]interface{}   `db:"metadata" json:"metadata"`
	SyncConfig          *types.SyncConfig        `db:"sync_config" json:"sync_config,omitempty"`
	EnvironmentID       string                   `db:"environment_id" json:"environment_id"`
	BillingEntityID     *string                  `db:"billing_entity_id" json:"billing_entity_id,omitempty"`
	types.BaseModel
}

// IsFlexpriceManagedStorage reports a Flexprice-managed storage connection.
func (c *Connection) IsFlexpriceManagedStorage() bool {
	return c != nil && c.SyncConfig != nil && c.SyncConfig.Storage != nil && c.SyncConfig.Storage.IsFlexpriceManaged
}

// StripeConnection represents Stripe-specific connection metadata
type StripeConnection struct {
	PublishableKey string `json:"publishable_key"`
	SecretKey      string `json:"secret_key"`
	WebhookSecret  string `json:"webhook_secret"`
	AccountID      string `json:"account_id,omitempty"`
}

// GetStripeConfig extracts Stripe configuration from connection metadata
func (c *Connection) GetStripeConfig() (*StripeConnection, error) {
	if c.ProviderType != types.SecretProviderStripe {
		return nil, ierr.NewError("connection is not a Stripe connection").
			WithHint("Connection provider type must be Stripe").
			Mark(ierr.ErrValidation)
	}

	if c.EncryptedSecretData.Stripe == nil {
		return nil, ierr.NewError("stripe metadata is not configured").
			WithHint("Stripe metadata is required for Stripe connections").
			Mark(ierr.ErrValidation)
	}

	config := &StripeConnection{
		PublishableKey: c.EncryptedSecretData.Stripe.PublishableKey,
		SecretKey:      c.EncryptedSecretData.Stripe.SecretKey,
		WebhookSecret:  c.EncryptedSecretData.Stripe.WebhookSecret,
		AccountID:      c.EncryptedSecretData.Stripe.AccountID,
	}

	return config, nil
}

// IsInvoiceSyncEnabled checks if invoice sync is enabled for this connection
func (c *Connection) IsInvoiceSyncEnabled() bool {
	if c.Metadata == nil {
		return false // Default to false if metadata is not set
	}

	// Check if invoice_sync_enable is set to true
	if enable, ok := c.Metadata["invoice_sync_enable"].(bool); ok {
		return enable
	}

	return false // Default to false if not set or not a boolean
}

// convertMapToConnectionMetadata converts old map format to new structured format
func convertMapToConnectionMetadata(metadata map[string]interface{}, providerType types.SecretProvider) types.ConnectionMetadata {
	switch providerType {
	case types.SecretProviderStripe:
		stripeMetadata := &types.StripeConnectionMetadata{}
		if pk, ok := metadata["publishable_key"].(string); ok {
			stripeMetadata.PublishableKey = pk
		}
		if sk, ok := metadata["secret_key"].(string); ok {
			stripeMetadata.SecretKey = sk
		}
		if ws, ok := metadata["webhook_secret"].(string); ok {
			stripeMetadata.WebhookSecret = ws
		}
		if aid, ok := metadata["account_id"].(string); ok {
			stripeMetadata.AccountID = aid
		}
		return types.ConnectionMetadata{
			Stripe: stripeMetadata,
		}
	case types.SecretProviderS3:
		s3Metadata := &types.S3ConnectionMetadata{}
		if accessKey, ok := metadata["aws_access_key_id"].(string); ok {
			s3Metadata.AWSAccessKeyID = accessKey
		}
		if secretKey, ok := metadata["aws_secret_access_key"].(string); ok {
			s3Metadata.AWSSecretAccessKey = secretKey
		}
		if sessionToken, ok := metadata["aws_session_token"].(string); ok {
			s3Metadata.AWSSessionToken = sessionToken
		}
		return types.ConnectionMetadata{
			S3: s3Metadata,
		}
	case types.SecretProviderHubSpot:
		hubspotMetadata := &types.HubSpotConnectionMetadata{}
		if accessToken, ok := metadata["access_token"].(string); ok {
			hubspotMetadata.AccessToken = accessToken
		}
		if clientSecret, ok := metadata["client_secret"].(string); ok {
			hubspotMetadata.ClientSecret = clientSecret
		}
		if appID, ok := metadata["app_id"].(string); ok {
			hubspotMetadata.AppID = appID
		}
		return types.ConnectionMetadata{
			HubSpot: hubspotMetadata,
		}
	case types.SecretProviderRazorpay:
		razorpayMetadata := &types.RazorpayConnectionMetadata{}
		if keyID, ok := metadata["key_id"].(string); ok {
			razorpayMetadata.KeyID = keyID
		}
		if secretKey, ok := metadata["secret_key"].(string); ok {
			razorpayMetadata.SecretKey = secretKey
		}
		if webhookSecret, ok := metadata["webhook_secret"].(string); ok {
			razorpayMetadata.WebhookSecret = webhookSecret
		}
		return types.ConnectionMetadata{
			Razorpay: razorpayMetadata,
		}
	case types.SecretProviderChargebee:
		chargebeeMetadata := &types.ChargebeeConnectionMetadata{}
		if site, ok := metadata["site"].(string); ok {
			chargebeeMetadata.Site = site
		}
		if apiKey, ok := metadata["api_key"].(string); ok {
			chargebeeMetadata.APIKey = apiKey
		}
		if webhookSecret, ok := metadata["webhook_secret"].(string); ok {
			chargebeeMetadata.WebhookSecret = webhookSecret
		}
		if webhookUsername, ok := metadata["webhook_username"].(string); ok {
			chargebeeMetadata.WebhookUsername = webhookUsername
		}
		if webhookPassword, ok := metadata["webhook_password"].(string); ok {
			chargebeeMetadata.WebhookPassword = webhookPassword
		}
		if gatewayAccountID, ok := metadata["gateway_account_id"].(string); ok {
			chargebeeMetadata.GatewayAccountID = gatewayAccountID
		}
		return types.ConnectionMetadata{
			Chargebee: chargebeeMetadata,
		}
	case types.SecretProviderQuickBooks:
		qbMetadata := &types.QuickBooksConnectionMetadata{}
		if clientID, ok := metadata["client_id"].(string); ok {
			qbMetadata.ClientID = clientID
		}
		if clientSecret, ok := metadata["client_secret"].(string); ok {
			qbMetadata.ClientSecret = clientSecret
		}
		if realmID, ok := metadata["realm_id"].(string); ok {
			qbMetadata.RealmID = realmID
		}
		if environment, ok := metadata["environment"].(string); ok {
			qbMetadata.Environment = environment
		}
		if authCode, ok := metadata["auth_code"].(string); ok {
			qbMetadata.AuthCode = authCode
		}
		if redirectURI, ok := metadata["redirect_uri"].(string); ok {
			qbMetadata.RedirectURI = redirectURI
		}
		if oauthSessionData, ok := metadata["oauth_session_data"].(string); ok {
			qbMetadata.OAuthSessionData = oauthSessionData
		}
		if accessToken, ok := metadata["access_token"].(string); ok {
			qbMetadata.AccessToken = accessToken
		}
		if refreshToken, ok := metadata["refresh_token"].(string); ok {
			qbMetadata.RefreshToken = refreshToken
		}
		if incomeAccountID, ok := metadata["income_account_id"].(string); ok {
			qbMetadata.IncomeAccountID = incomeAccountID
		}
		if webhookVerifierToken, ok := metadata["webhook_verifier_token"].(string); ok {
			qbMetadata.WebhookVerifierToken = webhookVerifierToken
		}
		return types.ConnectionMetadata{
			QuickBooks: qbMetadata,
		}
	case types.SecretProviderNomod:
		nomodMetadata := &types.NomodConnectionMetadata{}
		if apiKey, ok := metadata["api_key"].(string); ok {
			nomodMetadata.APIKey = apiKey
		}
		if webhookSecret, ok := metadata["webhook_secret"].(string); ok {
			nomodMetadata.WebhookSecret = webhookSecret
		}
		return types.ConnectionMetadata{
			Nomod: nomodMetadata,
		}
	case types.SecretProviderMoyasar:
		moyasarMetadata := &types.MoyasarConnectionMetadata{}
		if secretKey, ok := metadata["secret_key"].(string); ok {
			moyasarMetadata.SecretKey = secretKey
		}
		if publishableKey, ok := metadata["publishable_key"].(string); ok {
			moyasarMetadata.PublishableKey = publishableKey
		}
		if webhookSecret, ok := metadata["webhook_secret"].(string); ok {
			moyasarMetadata.WebhookSecret = webhookSecret
		}
		return types.ConnectionMetadata{
			Moyasar: moyasarMetadata,
		}
	case types.SecretProviderPaddle:
		paddleMetadata := &types.PaddleConnectionMetadata{}
		if apiKey, ok := metadata["api_key"].(string); ok {
			paddleMetadata.APIKey = apiKey
		}
		if webhookSecret, ok := metadata["webhook_secret"].(string); ok {
			paddleMetadata.WebhookSecret = webhookSecret
		}
		if clientSideToken, ok := metadata["client_side_token"].(string); ok {
			paddleMetadata.ClientSideToken = clientSideToken
		}
		return types.ConnectionMetadata{
			Paddle: paddleMetadata,
		}
	case types.SecretProviderWhop:
		whopMetadata := &types.WhopConnectionMetadata{}
		if apiKey, ok := metadata["api_key"].(string); ok {
			whopMetadata.APIKey = apiKey
		}
		if companyID, ok := metadata["company_id"].(string); ok {
			whopMetadata.CompanyID = companyID
		}
		if productID, ok := metadata["product_id"].(string); ok {
			whopMetadata.ProductID = productID
		}
		if webhookSecret, ok := metadata["webhook_secret"].(string); ok {
			whopMetadata.WebhookSecret = webhookSecret
		}
		return types.ConnectionMetadata{
			Whop: whopMetadata,
		}
	case types.SecretProviderTabs:
		tabsMetadata := &types.TabsConnectionMetadata{}
		if apiKey, ok := metadata["api_key"].(string); ok {
			tabsMetadata.APIKey = apiKey
		}
		return types.ConnectionMetadata{
			Tabs: tabsMetadata,
		}
	case types.SecretProviderAWSMarketplace:
		awsMarketplaceSecrets := &types.AWSMarketplaceConnectionSecrets{}
		if roleArn, ok := metadata["role_arn"].(string); ok {
			awsMarketplaceSecrets.RoleArn = roleArn
		}
		if externalID, ok := metadata["external_id"].(string); ok {
			awsMarketplaceSecrets.ExternalID = externalID
		}
		return types.ConnectionMetadata{
			AWSMarketplace: awsMarketplaceSecrets,
		}
	case types.SecretProviderGCPMarketplace:
		gcpMarketplaceSecrets := &types.GCPMarketplaceConnectionSecrets{}
		if credentialsJSON, ok := metadata["credentials_json"].(string); ok {
			gcpMarketplaceSecrets.CredentialsJSON = credentialsJSON
		}
		return types.ConnectionMetadata{
			GCPMarketplace: gcpMarketplaceSecrets,
		}
	case types.SecretProviderAzureMarketplace:
		azureMarketplaceSecrets := &types.AzureMarketplaceConnectionSecrets{}
		if tenantID, ok := metadata["tenant_id"].(string); ok {
			azureMarketplaceSecrets.TenantID = tenantID
		}
		if clientID, ok := metadata["client_id"].(string); ok {
			azureMarketplaceSecrets.ClientID = clientID
		}
		if clientSecret, ok := metadata["client_secret"].(string); ok {
			azureMarketplaceSecrets.ClientSecret = clientSecret
		}
		return types.ConnectionMetadata{
			AzureMarketplace: azureMarketplaceSecrets,
		}
	case types.SecretProviderZohoBooks:
		zohoMetadata := &types.ZohoBooksConnectionMetadata{}
		if clientID, ok := metadata["client_id"].(string); ok {
			zohoMetadata.ClientID = clientID
		}
		if clientSecret, ok := metadata["client_secret"].(string); ok {
			zohoMetadata.ClientSecret = clientSecret
		}
		if refreshToken, ok := metadata["refresh_token"].(string); ok {
			zohoMetadata.RefreshToken = refreshToken
		}
		if accessToken, ok := metadata["access_token"].(string); ok {
			zohoMetadata.AccessToken = accessToken
		}
		if authCode, ok := metadata["auth_code"].(string); ok {
			zohoMetadata.AuthCode = authCode
		}
		if redirectURI, ok := metadata["redirect_uri"].(string); ok {
			zohoMetadata.RedirectURI = redirectURI
		}
		if apiDomain, ok := metadata["api_domain"].(string); ok {
			zohoMetadata.APIDomain = apiDomain
		}
		if accountsServer, ok := metadata["accounts_server"].(string); ok {
			zohoMetadata.AccountsURL = accountsServer
		}
		if location, ok := metadata["location"].(string); ok {
			zohoMetadata.Location = location
		}
		if organizationID, ok := metadata["organization_id"].(string); ok {
			zohoMetadata.OrganizationID = organizationID
		}
		if organizationName, ok := metadata["organization_name"].(string); ok {
			zohoMetadata.OrganizationName = organizationName
		}
		if scopes, ok := metadata["scopes"].(string); ok {
			zohoMetadata.Scopes = scopes
		}
		if accessTokenExpiresAt, ok := metadata["access_token_expires_at"].(string); ok {
			zohoMetadata.AccessTokenExpiresAt = accessTokenExpiresAt
		}
		if oauthSessionData, ok := metadata["oauth_session_data"].(string); ok {
			zohoMetadata.OAuthSessionData = oauthSessionData
		}
		if webhookSecret, ok := metadata["webhook_secret"].(string); ok {
			zohoMetadata.WebhookSecret = webhookSecret
		}
		return types.ConnectionMetadata{
			ZohoBooks: zohoMetadata,
		}
	case types.SecretProviderNylas:
		grantID, _ := metadata["grant_id"].(string)
		return types.ConnectionMetadata{Nylas: &types.NylasConnectionMetadata{GrantID: grantID}}
	default:
		// For other providers or unknown types, use generic format
		return types.ConnectionMetadata{
			Generic: &types.GenericConnectionMetadata{
				Data: metadata,
			},
		}
	}
}

// FromEnt converts an ent.Connection to domain Connection
func FromEnt(entConn *ent.Connection) *Connection {
	if entConn == nil {
		return nil
	}

	// Convert old map format to new structured format
	var metadata types.ConnectionMetadata
	if entConn.EncryptedSecretData != nil {
		metadata = convertMapToConnectionMetadata(entConn.EncryptedSecretData, types.SecretProvider(entConn.ProviderType))
	}

	return &Connection{
		ID:                  entConn.ID,
		Name:                entConn.Name,
		ProviderType:        types.SecretProvider(entConn.ProviderType),
		EncryptedSecretData: metadata,
		Metadata:            entConn.Metadata,
		SyncConfig:          entConn.SyncConfig,
		EnvironmentID:       entConn.EnvironmentID,
		BillingEntityID:     entConn.BillingEntityID,
		BaseModel: types.BaseModel{
			TenantID:  entConn.TenantID,
			Status:    types.Status(entConn.Status),
			CreatedAt: entConn.CreatedAt,
			UpdatedAt: entConn.UpdatedAt,
			CreatedBy: entConn.CreatedBy,
			UpdatedBy: entConn.UpdatedBy,
		},
	}
}

// MailboxStatus is a Nylas mailbox's sender status, read from its metadata.
// It is empty when the metadata has no status string, which matches no MailboxStatus value.
func (c *Connection) MailboxStatus() types.MailboxStatus {
	status, ok := c.Metadata[types.MailboxMetaSenderStatus].(string)
	if !ok {
		return ""
	}

	return types.MailboxStatus(status)
}

// GetSyncConfig returns the sync config or default (all disabled) if not set
func (c *Connection) GetSyncConfig() *types.SyncConfig {
	if c.SyncConfig == nil {
		return types.DefaultSyncConfig()
	}
	return c.SyncConfig
}

// IsPlanInboundEnabled checks if plan inbound sync is enabled
func (c *Connection) IsPlanInboundEnabled() bool {
	config := c.GetSyncConfig()
	return config.Plan != nil && config.Plan.Inbound
}

// IsPlanOutboundEnabled checks if plan outbound sync is enabled
func (c *Connection) IsPlanOutboundEnabled() bool {
	return false
}

// IsSubscriptionInboundEnabled checks if subscription inbound sync is enabled
func (c *Connection) IsSubscriptionInboundEnabled() bool {
	config := c.GetSyncConfig()
	return config.Subscription != nil && config.Subscription.Inbound
}

// IsSubscriptionOutboundEnabled checks if subscription outbound sync is enabled
func (c *Connection) IsSubscriptionOutboundEnabled() bool {
	return false
}

// IsInvoiceInboundEnabled checks if invoice inbound sync is enabled
func (c *Connection) IsInvoiceInboundEnabled() bool {
	return false
}

// IsInvoiceOutboundEnabled checks if invoice outbound sync is enabled
func (c *Connection) IsInvoiceOutboundEnabled() bool {
	config := c.GetSyncConfig()
	return config.Invoice != nil && config.Invoice.Outbound
}

func (c *Connection) IsInvoiceSyncAutomatic() bool {
	config := c.GetSyncConfig()
	return config.Invoice == nil || config.Invoice.OutboundOptions.IsSyncAutomatic()
}

// IsCreditNoteOutboundEnabled checks if credit note outbound sync is enabled
func (c *Connection) IsCreditNoteOutboundEnabled() bool {
	config := c.GetSyncConfig()
	return config.CreditNote != nil && config.CreditNote.Outbound
}

// IsPriceOutboundEnabled checks if price outbound sync is enabled
func (c *Connection) IsPriceOutboundEnabled() bool {
	config := c.GetSyncConfig()
	return config.Price != nil && config.Price.Outbound
}

// IsCustomerOutboundEnabled checks if customer outbound sync is enabled
func (c *Connection) IsCustomerOutboundEnabled() bool {
	config := c.GetSyncConfig()
	return config.Customer != nil && config.Customer.Outbound
}

// IsCustomerInboundEnabled checks if customer inbound sync is enabled (e.g. Zoho Books contact created → FlexPrice)
func (c *Connection) IsCustomerInboundEnabled() bool {
	config := c.GetSyncConfig()
	return config.Customer != nil && config.Customer.Inbound
}

// IsDealInboundEnabled checks if deal inbound sync is enabled
func (c *Connection) IsDealInboundEnabled() bool {
	return false
}

// IsDealOutboundEnabled checks if deal outbound sync is enabled
func (c *Connection) IsDealOutboundEnabled() bool {
	config := c.GetSyncConfig()
	return config.Deal != nil && config.Deal.Outbound
}

// IsQuoteOutboundEnabled checks if quote outbound sync is enabled
func (c *Connection) IsQuoteOutboundEnabled() bool {
	config := c.GetSyncConfig()
	return config.Quote != nil && config.Quote.Outbound
}

// IsPaymentInboundEnabled checks if payment inbound sync is enabled (e.g., QuickBooks -> Flexprice)
func (c *Connection) IsPaymentInboundEnabled() bool {
	config := c.GetSyncConfig()
	return config.Payment != nil && config.Payment.Inbound
}

// IsPaymentOutboundEnabled checks if payment outbound sync is enabled (e.g., Flexprice -> QuickBooks)
func (c *Connection) IsPaymentOutboundEnabled() bool {
	config := c.GetSyncConfig()
	return config.Payment != nil && config.Payment.Outbound
}

// MarketplaceUsageConfig is read from the connection's non-secret metadata.
type MarketplaceUsageConfig struct {
	Policy          types.MarketplaceUsagePolicy
	FinalFlushDelay time.Duration
}

// MarketplaceUsage defaults to immediate standard reporting. Leave at least
// half of the cancellation hour available for reporting and retries.
func (c *Connection) MarketplaceUsage() (MarketplaceUsageConfig, error) {
	standard := MarketplaceUsageConfig{Policy: types.MarketplaceUsagePolicyStandard}
	raw, configured := c.Metadata["marketplace_config"]
	if !configured || c.ProviderType != types.SecretProviderAWSMarketplace {
		return standard, nil
	}
	config, ok := raw.(map[string]any)
	if !ok {
		return standard, ierr.NewError("invalid AWS Marketplace configuration").
			WithHint("Set metadata.marketplace_config to an object").
			Mark(ierr.ErrValidation)
	}
	policy := standard.Policy
	if value, present := config["policy"]; present {
		// JSON metadata decodes to strings. Go callers can supply the enum directly.
		if str, ok := value.(string); ok {
			value = types.MarketplaceUsagePolicy(str)
		}
		policy, _ = value.(types.MarketplaceUsagePolicy)
		if err := policy.Validate(); err != nil {
			return standard, err
		}
	}
	daily := policy == types.MarketplaceUsagePolicyDaily
	minutes := 0
	if daily {
		minutes = 30
	}
	if value, set := config["final_flush_delay_minutes"]; set {
		switch v := value.(type) {
		case int:
			minutes = v
		case float64:
			minutes = int(v)
			if float64(minutes) != v {
				minutes = -1
			}
		default:
			minutes = -1
		}
		if minutes < 0 || minutes > 30 || (!daily && minutes != 0) {
			return standard, ierr.NewError("invalid marketplace final flush delay").
				WithHintf("Use whole minutes from 0 to 30 for %s, or 0 for %s", types.MarketplaceUsagePolicyDaily, types.MarketplaceUsagePolicyStandard).
				Mark(ierr.ErrValidation)
		}
	}
	return MarketplaceUsageConfig{Policy: policy, FinalFlushDelay: time.Duration(minutes) * time.Minute}, nil
}

// MailboxSendable reports a Nylas connection that email can be sent from.
func (c *Connection) MailboxSendable() bool {
	return c.MailboxStatus() == types.MailboxStatusConnected
}
