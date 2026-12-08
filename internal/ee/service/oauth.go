package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/flexprice/flexprice/internal/domain/connection"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/httpclient"
	"github.com/flexprice/flexprice/internal/integration"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/security"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
)

const (
	// OAuthSessionTTL is the lifetime of an OAuth session (5 minutes)
	// This matches typical OAuth authorization code expiry times
	OAuthSessionTTL = 5 * time.Minute
)

// OAuthService manages OAuth sessions during OAuth flows for multiple providers
// Sessions are stored in connections table as incomplete connections
type OAuthService interface {
	// StoreOAuthSession creates an incomplete connection with encrypted OAuth session data
	StoreOAuthSession(ctx context.Context, session *types.OAuthSession) error

	// GetOAuthSession retrieves and decrypts an OAuth session from connection
	GetOAuthSession(ctx context.Context, sessionID string) (*types.OAuthSession, error)

	// DeleteOAuthSession removes an incomplete OAuth connection (cleanup on error)
	DeleteOAuthSession(ctx context.Context, sessionID string) error

	// GenerateSessionID generates a cryptographically secure random session ID
	GenerateSessionID() (string, error)

	// GenerateCSRFState generates a cryptographically secure random CSRF state token
	GenerateCSRFState() (string, error)

	// BuildOAuthURL builds the provider-specific OAuth authorization URL
	BuildOAuthURL(provider types.OAuthProvider, clientID, redirectURI, state string, metadata map[string]string) (string, error)

	// ExchangeCodeForConnection exchanges the authorization code for tokens and updates the connection
	ExchangeCodeForConnection(ctx context.Context, session *types.OAuthSession, code, providerAccountID string) (connectionID string, err error)
}

type oauthService struct {
	connectionRepo     connection.Repository
	encryptionService  security.EncryptionService
	connectionService  ConnectionService
	integrationFactory *integration.Factory
	logger             *logger.Logger
	params             ServiceParams
}

func oauthProviderToSecretProvider(provider types.OAuthProvider) (types.SecretProvider, error) {
	switch provider {
	case types.OAuthProviderQuickBooks:
		return types.SecretProviderQuickBooks, nil
	case types.OAuthProviderZohoBooks:
		return types.SecretProviderZohoBooks, nil
	default:
		return "", ierr.NewError(fmt.Sprintf("unsupported OAuth provider: %s", provider)).
			WithHint("Supported providers: quickbooks, zoho_books").
			Mark(ierr.ErrValidation)
	}
}

func getOAuthSessionDataByProvider(c *connection.Connection, provider types.SecretProvider) string {
	switch provider {
	case types.SecretProviderQuickBooks:
		if c.EncryptedSecretData.QuickBooks != nil {
			return c.EncryptedSecretData.QuickBooks.OAuthSessionData
		}
	case types.SecretProviderZohoBooks:
		if c.EncryptedSecretData.ZohoBooks != nil {
			return c.EncryptedSecretData.ZohoBooks.OAuthSessionData
		}
	}
	return ""
}

// zohoEncryptedWebhookSecretFromPendingOAuthSession returns the ciphertext for
// credentials.webhook_secret from OAuth init (each credential is encrypted individually in StoreOAuthSession).
// The value is suitable to store in ZohoBooksConnectionMetadata.WebhookSecret without re-encrypting.
func zohoEncryptedWebhookSecretFromPendingOAuthSession(enc security.EncryptionService, oauthSessionDataOuterEnc string) (string, error) {
	if strings.TrimSpace(oauthSessionDataOuterEnc) == "" {
		return "", nil
	}
	plain, err := enc.Decrypt(oauthSessionDataOuterEnc)
	if err != nil {
		return "", err
	}
	var outer map[string]interface{}
	if err := json.Unmarshal([]byte(plain), &outer); err != nil {
		return "", err
	}
	rawCreds, ok := outer["credentials"]
	if !ok || rawCreds == nil {
		return "", nil
	}
	creds, ok := rawCreds.(map[string]interface{})
	if !ok {
		return "", nil
	}
	v, ok := creds[types.OAuthCredentialWebhookSecret]
	if !ok || v == nil {
		return "", nil
	}
	s, ok := v.(string)
	if !ok || strings.TrimSpace(s) == "" {
		return "", nil
	}
	return s, nil
}

// isReservedOAuthSessionKey reports server-owned session keys.
func isReservedOAuthSessionKey(key string) bool {
	switch key {
	case "session_id", "csrf_state", "expires_at", "credentials", "sync_config", "oauth_provider", "billing_entity_id":
		return true
	}
	return false
}

// NewOAuthService creates a new OAuth service
func NewOAuthService(
	connectionRepo connection.Repository,
	encryptionService security.EncryptionService,
	connectionService ConnectionService,
	integrationFactory *integration.Factory,
	logger *logger.Logger,
	params ServiceParams,
) OAuthService {
	return &oauthService{
		connectionRepo:     connectionRepo,
		encryptionService:  encryptionService,
		connectionService:  connectionService,
		integrationFactory: integrationFactory,
		logger:             logger,
		params:             params,
	}
}

// StoreOAuthSession creates an incomplete connection with encrypted OAuth session data in encrypted_secret_data
func (s *oauthService) StoreOAuthSession(ctx context.Context, session *types.OAuthSession) error {
	// Validate session
	if err := session.Validate(); err != nil {
		return ierr.WithError(err).
			WithHint("OAuth session validation failed").
			Mark(ierr.ErrValidation)
	}

	// Check expiration
	if session.IsExpired() {
		return ierr.NewError("OAuth session has already expired").
			WithHint("Session must have a future expiration time").
			Mark(ierr.ErrValidation)
	}

	// CRITICAL: Encrypt all credentials before storing
	encryptedCredentials := make(map[string]string)

	// DEBUG: Log what credentials we received
	s.logger.Debug(ctx, "storing OAuth session credentials",
		"session_id", session.SessionID,
		"credentials_count", len(session.Credentials),
		"credentials_keys", func() []string {
			keys := make([]string, 0, len(session.Credentials))
			for k := range session.Credentials {
				keys = append(keys, k)
			}
			return keys
		}())

	for key, value := range session.Credentials {
		encrypted, err := s.encryptionService.Encrypt(value)
		if err != nil {
			return ierr.WithError(err).
				WithHint(fmt.Sprintf("Failed to encrypt credential '%s' for OAuth session", key)).
				Mark(ierr.ErrInternal)
		}
		encryptedCredentials[key] = encrypted
	}

	providerType, err := oauthProviderToSecretProvider(session.Provider)
	if err != nil {
		return err
	}

	if err := session.SyncConfig.ValidateForProvider(providerType); err != nil {
		return err
	}

	beService := NewBillingEntityService(s.params)
	var incompleteConnection *connection.Connection
	if err := beService.WithMode(ctx, func(txCtx context.Context, mode types.BillingEntityMode) error {
		owner, err := beService.ResolveConnectionOwner(txCtx, mode, providerType, session.BillingEntityID, session.ConnectionID != "")
		if err != nil {
			return err
		}
		if err := requireNoDuplicateConnection(txCtx, s.connectionRepo, providerType, owner); err != nil {
			return err
		}

		session.BillingEntityID = owner
		encryptedSessionJSON, err := s.encryptSessionBlob(session, encryptedCredentials)
		if err != nil {
			return err
		}
		incompleteConnection = s.newIncompleteConnection(session, providerType, encryptedSessionJSON, encryptedCredentials)
		incompleteConnection.BillingEntityID = owner

		if err := s.connectionRepo.Create(txCtx, incompleteConnection); err != nil {
			if ierr.IsAlreadyExists(err) {
				return err
			}
			return ierr.WithError(err).
				WithHint("Failed to store OAuth session in database").
				Mark(ierr.ErrDatabase)
		}
		return nil
	}); err != nil {
		return err
	}

	s.logger.Info(ctx, "stored OAuth session as incomplete connection",
		"session_id", session.SessionID,
		"connection_id", incompleteConnection.ID,
		"provider", session.Provider,
		"tenant_id", session.TenantID,
		"expires_at", session.ExpiresAt)

	return nil
}

// encryptSessionBlob serializes and encrypts the session data stored in the incomplete connection.
func (s *oauthService) encryptSessionBlob(session *types.OAuthSession, encryptedCredentials map[string]string) (string, error) {
	// Build OAuth session data to store in encrypted_secret_data
	oauthSessionData := map[string]interface{}{
		"session_id":     session.SessionID,
		"csrf_state":     session.CSRFState,
		"expires_at":     session.ExpiresAt.Format(time.RFC3339),
		"oauth_provider": string(session.Provider),
		"credentials":    encryptedCredentials,
	}
	// Add non-sensitive metadata
	for key, value := range session.Metadata {
		if isReservedOAuthSessionKey(key) {
			continue
		}
		oauthSessionData[key] = value
	}
	if session.BillingEntityID != nil {
		oauthSessionData["billing_entity_id"] = *session.BillingEntityID
	}

	// Add sync config if provided
	if session.SyncConfig != nil {
		oauthSessionData["sync_config"] = session.SyncConfig
	}

	// Encrypt the entire OAuth session data as JSON
	// This goes into encrypted_secret_data field
	sessionJSON, err := json.Marshal(oauthSessionData)
	if err != nil {
		return "", ierr.WithError(err).
			WithHint("Failed to serialize OAuth session data").
			Mark(ierr.ErrInternal)
	}

	encryptedSessionJSON, err := s.encryptionService.Encrypt(string(sessionJSON))
	if err != nil {
		return "", ierr.WithError(err).
			WithHint("Failed to encrypt OAuth session data").
			Mark(ierr.ErrInternal)
	}
	return encryptedSessionJSON, nil
}

func (s *oauthService) newIncompleteConnection(session *types.OAuthSession, providerType types.SecretProvider, encryptedSessionJSON string, encryptedCredentials map[string]string) *connection.Connection {
	id := session.ConnectionID
	if id == "" {
		id = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CONNECTION)
	}
	return &connection.Connection{
		ID:           id,
		Name:         session.Name,
		ProviderType: providerType, // Provider type for incomplete connection
		// Store encrypted OAuth session data in OAuthSessionData field (temporary)
		// This will be cleared and replaced with actual credentials after OAuth completion
		EncryptedSecretData: func() types.ConnectionMetadata {
			if providerType == types.SecretProviderZohoBooks {
				zb := &types.ZohoBooksConnectionMetadata{
					OAuthSessionData: encryptedSessionJSON,
				}
				// Persist webhook secret from OAuth init credentials (already ciphertext) so it survives token exchange.
				if encWS := encryptedCredentials[types.OAuthCredentialWebhookSecret]; encWS != "" {
					zb.WebhookSecret = encWS
				}
				return types.ConnectionMetadata{ZohoBooks: zb}
			}
			return types.ConnectionMetadata{
				QuickBooks: &types.QuickBooksConnectionMetadata{
					OAuthSessionData: encryptedSessionJSON,
				},
			}
		}(),
		SyncConfig:    session.SyncConfig,
		EnvironmentID: session.EnvironmentID,
		BaseModel: types.BaseModel{
			TenantID:  session.TenantID,
			Status:    types.StatusPublished,
			CreatedAt: clock.Now(),
			UpdatedAt: clock.Now(),
			CreatedBy: session.TenantID,
			UpdatedBy: session.TenantID,
		},
	}
}

// GetOAuthSession retrieves and decrypts an OAuth session from connection's encrypted_secret_data
func (s *oauthService) GetOAuthSession(ctx context.Context, sessionID string) (*types.OAuthSession, error) {
	if sessionID == "" {
		return nil, ierr.NewError("session_id is required").
			WithHint("Provide a valid session_id from the OAuth init response").
			Mark(ierr.ErrValidation)
	}

	// List all OAuth-capable provider connections to find the one with matching session_id
	oauthProviders := []types.SecretProvider{types.SecretProviderQuickBooks, types.SecretProviderZohoBooks}
	var allConnections []*connection.Connection
	for _, provider := range oauthProviders {
		filter := &types.ConnectionFilter{ProviderType: provider}
		connections, listErr := s.connectionRepo.List(ctx, filter)
		if listErr != nil {
			return nil, ierr.WithError(listErr).
				WithHint("Failed to retrieve OAuth sessions").
				Mark(ierr.ErrDatabase)
		}
		allConnections = append(allConnections, connections...)
	}

	// Find connection with matching session_id in encrypted_secret_data
	var conn *connection.Connection
	var oauthSessionData map[string]interface{}

	for _, c := range allConnections {
		sessionBlob := getOAuthSessionDataByProvider(c, c.ProviderType)
		if sessionBlob == "" {
			continue
		}
		// Decrypt the OAuth session data from OAuthSessionData field
		decryptedJSON, err := s.encryptionService.Decrypt(sessionBlob)
		if err != nil {
			continue // Skip this connection if decryption fails
		}

		var sessionData map[string]interface{}
		if err := json.Unmarshal([]byte(decryptedJSON), &sessionData); err == nil {
			if storedSessionID, ok := sessionData["session_id"].(string); ok && storedSessionID == sessionID {
				conn = c
				oauthSessionData = sessionData
				break
			}
		}
	}

	if conn == nil || oauthSessionData == nil {
		return nil, ierr.NewError("OAuth session not found or expired").
			WithHintf("The OAuth session may have expired (%d minute timeout) or been deleted", int(OAuthSessionTTL/time.Minute)).
			Mark(ierr.ErrNotFound)
	}

	// Parse expires_at
	expiresAtStr, ok := oauthSessionData["expires_at"].(string)
	if !ok {
		return nil, ierr.NewError("OAuth session expiration time is missing").
			Mark(ierr.ErrInternal)
	}
	expiresAt, err := time.Parse(time.RFC3339, expiresAtStr)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to parse OAuth session expiration time").
			Mark(ierr.ErrInternal)
	}

	// Check if session has expired
	if clock.Now().After(expiresAt) {
		// Auto-delete expired session
		_ = s.connectionRepo.Delete(ctx, conn)
		return nil, ierr.NewError("OAuth session has expired").
			WithHintf("OAuth sessions expire after %d minutes. Please restart the OAuth flow", int(OAuthSessionTTL/time.Minute)).
			Mark(ierr.ErrNotFound)
	}

	// Extract provider
	providerStr, ok := oauthSessionData["oauth_provider"].(string)
	if !ok {
		return nil, ierr.NewError("OAuth provider is missing from session").
			Mark(ierr.ErrInternal)
	}
	provider := types.OAuthProvider(providerStr)

	// Extract CSRF state
	csrfState, ok := oauthSessionData["csrf_state"].(string)
	if !ok {
		return nil, ierr.NewError("CSRF state is missing from session").
			Mark(ierr.ErrInternal)
	}

	// Decrypt credentials
	encryptedCreds, ok := oauthSessionData["credentials"].(map[string]interface{})
	if !ok {
		return nil, ierr.NewError("credentials are missing from session").
			Mark(ierr.ErrInternal)
	}

	decryptedCredentials := make(map[string]string)
	for key, value := range encryptedCreds {
		encryptedValue, ok := value.(string)
		if !ok {
			continue
		}

		decrypted, err := s.encryptionService.Decrypt(encryptedValue)
		if err != nil {
			return nil, ierr.WithError(err).
				WithHint(fmt.Sprintf("Failed to decrypt credential '%s' from OAuth session", key)).
				Mark(ierr.ErrInternal)
		}
		decryptedCredentials[key] = decrypted
	}

	// Extract non-sensitive metadata
	sessionMetadata := make(map[string]string)
	for key, value := range oauthSessionData {
		if isReservedOAuthSessionKey(key) {
			continue
		}
		if strValue, ok := value.(string); ok {
			sessionMetadata[key] = strValue
		}
	}

	// Extract sync config
	var syncConfig *types.SyncConfig
	if syncConfigValue, ok := oauthSessionData["sync_config"]; ok {
		if sc, ok := syncConfigValue.(*types.SyncConfig); ok {
			syncConfig = sc
		} else if scMap, ok := syncConfigValue.(map[string]interface{}); ok {
			syncConfig = &types.SyncConfig{}

			// Parse invoice sync config
			if invoiceMap, ok := scMap["invoice"].(map[string]interface{}); ok {
				inbound, _ := invoiceMap["inbound"].(bool)
				outbound, _ := invoiceMap["outbound"].(bool)
				syncConfig.Invoice = &types.EntitySyncConfig{
					Inbound:  inbound,
					Outbound: outbound,
				}
				if optionsMap, ok := invoiceMap["outbound_options"].(map[string]interface{}); ok {
					options := &types.OutboundOptions{}
					if syncAutomatically, ok := optionsMap["sync_automatically"].(bool); ok {
						options.SyncAutomatically = &syncAutomatically
					}
					syncConfig.Invoice.OutboundOptions = options
				}
			}

			// Parse payment sync config
			if paymentMap, ok := scMap["payment"].(map[string]interface{}); ok {
				inbound, _ := paymentMap["inbound"].(bool)
				outbound, _ := paymentMap["outbound"].(bool)
				syncConfig.Payment = &types.EntitySyncConfig{
					Inbound:  inbound,
					Outbound: outbound,
				}
			}

			// Parse customer sync config
			if customerMap, ok := scMap["customer"].(map[string]interface{}); ok {
				inbound, _ := customerMap["inbound"].(bool)
				outbound, _ := customerMap["outbound"].(bool)
				syncConfig.Customer = &types.EntitySyncConfig{
					Inbound:  inbound,
					Outbound: outbound,
				}
			}

			// Parse credit note sync config
			if creditNoteMap, ok := scMap["credit_note"].(map[string]interface{}); ok {
				inbound, _ := creditNoteMap["inbound"].(bool)
				outbound, _ := creditNoteMap["outbound"].(bool)
				syncConfig.CreditNote = &types.EntitySyncConfig{
					Inbound:  inbound,
					Outbound: outbound,
				}
			}

			// Parse invoice sync settings
			if invoiceSyncSettingsMap, ok := scMap["invoice_sync_settings"].(map[string]interface{}); ok {
				syncConfig.InvoiceSyncSettings = &types.InvoiceSyncSettings{}

				// Parse Zoho deposit account
				depositToAccountID, _ := invoiceSyncSettingsMap["deposit_to_account_id"].(string)
				syncConfig.InvoiceSyncSettings.DepositToAccountID = depositToAccountID

				// Parse Zoho payment gateways
				if paymentGatewaysMap, ok := invoiceSyncSettingsMap["payment_gateways"].(map[string]interface{}); ok {
					enabled, _ := paymentGatewaysMap["enabled"].(bool)
					payPalPaymentMethod, _ := paymentGatewaysMap["paypal_payment_method"].(string)
					gatewaysList, _ := paymentGatewaysMap["gateways"].([]interface{})
					gateways := make([]types.ZohoPaymentGateway, 0, len(gatewaysList))
					for _, gateway := range gatewaysList {
						if gatewayName, ok := gateway.(string); ok {
							gateways = append(gateways, types.ZohoPaymentGateway(gatewayName))
						}
					}
					syncConfig.InvoiceSyncSettings.PaymentGateways = &types.ZohoPaymentGatewaySettings{
						Enabled:             enabled,
						Gateways:            gateways,
						PayPalPaymentMethod: types.ZohoPayPalPaymentMethod(payPalPaymentMethod),
					}
				}
			}
		}
	}

	var billingEntityID *string
	if id, ok := oauthSessionData["billing_entity_id"].(string); ok && id != "" {
		billingEntityID = &id
	}

	// Build session object
	session := &types.OAuthSession{
		SessionID:     sessionID,
		Provider:      provider,
		TenantID:      conn.TenantID,
		EnvironmentID: conn.EnvironmentID,
		Name:          conn.Name,
		Credentials:   decryptedCredentials,
		Metadata:      sessionMetadata,
		SyncConfig:    syncConfig,
		CSRFState:     csrfState,
		ExpiresAt:     expiresAt,

		BillingEntityID: billingEntityID,
	}

	s.logger.Debug(ctx, "retrieved OAuth session from connection",
		"session_id", sessionID,
		"connection_id", conn.ID,
		"provider", session.Provider,
		"tenant_id", session.TenantID)

	return session, nil
}

// DeleteOAuthSession removes an incomplete OAuth connection (cleanup on error)
func (s *oauthService) DeleteOAuthSession(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return nil // Nothing to delete
	}

	// Find and delete the connection with this session_id across OAuth-capable providers
	oauthProviders := []types.SecretProvider{types.SecretProviderQuickBooks, types.SecretProviderZohoBooks}
	var connections []*connection.Connection
	for _, provider := range oauthProviders {
		filter := &types.ConnectionFilter{ProviderType: provider}
		found, listErr := s.connectionRepo.List(ctx, filter)
		if listErr != nil {
			return ierr.WithError(listErr).
				WithHint("Failed to retrieve OAuth session for deletion").
				Mark(ierr.ErrDatabase)
		}
		connections = append(connections, found...)
	}

	// Find connection with matching session_id
	for _, c := range connections {
		sessionBlob := getOAuthSessionDataByProvider(c, c.ProviderType)
		if sessionBlob == "" {
			continue
		}
		decryptedJSON, err := s.encryptionService.Decrypt(sessionBlob)
		if err != nil {
			continue
		}

		var sessionData map[string]interface{}
		if err := json.Unmarshal([]byte(decryptedJSON), &sessionData); err == nil {
			if storedSessionID, ok := sessionData["session_id"].(string); ok && storedSessionID == sessionID {
				// Delete this connection
				if err := s.connectionRepo.Delete(ctx, c); err != nil {
					return ierr.WithError(err).
						WithHint("Failed to delete OAuth session").
						Mark(ierr.ErrDatabase)
				}

				s.logger.Debug(ctx, "deleted OAuth session connection",
					"session_id", sessionID,
					"connection_id", c.ID)

				return nil
			}
		}
	}

	// Session not found, but that's okay
	return nil
}

// GenerateSessionID generates a cryptographically secure random session ID (32 bytes = 64 hex chars)
func (s *oauthService) GenerateSessionID() (string, error) {
	return generateSecureRandomHex(32)
}

// GenerateCSRFState generates a cryptographically secure random CSRF state token (32 bytes = 64 hex chars)
func (s *oauthService) GenerateCSRFState() (string, error) {
	return generateSecureRandomHex(32)
}

// generateSecureRandomHex generates a cryptographically secure random hex string
func generateSecureRandomHex(byteLength int) (string, error) {
	bytes := make([]byte, byteLength)
	if _, err := rand.Read(bytes); err != nil {
		return "", ierr.WithError(err).
			WithHint("Failed to generate secure random token").
			Mark(ierr.ErrInternal)
	}
	return hex.EncodeToString(bytes), nil
}

// BuildOAuthURL builds the provider-specific OAuth authorization URL
func (s *oauthService) BuildOAuthURL(provider types.OAuthProvider, clientID, redirectURI, state string, metadata map[string]string) (string, error) {
	switch provider {
	case types.OAuthProviderQuickBooks:
		params := url.Values{}
		params.Set("client_id", clientID)
		params.Set("redirect_uri", redirectURI)
		params.Set("response_type", "code")
		params.Set("scope", "com.intuit.quickbooks.accounting")
		params.Set("state", state)
		return fmt.Sprintf("https://appcenter.intuit.com/connect/oauth2?%s", params.Encode()), nil
	case types.OAuthProviderZohoBooks:
		params := url.Values{}
		params.Set("client_id", clientID)
		params.Set("redirect_uri", redirectURI)
		params.Set("response_type", "code")
		params.Set("state", state)
		params.Set("access_type", "offline")
		// prompt=consent ensures refresh token issuance on first consent and re-consent scenarios.
		params.Set("prompt", "consent")
		scopes := metadata[types.OAuthMetadataScopes]
		if scopes == "" {
			scopes = strings.Join([]string{
				"ZohoBooks.settings.READ",
				"ZohoBooks.settings.UPDATE",
				"ZohoBooks.settings.CREATE",
				"ZohoBooks.contacts.READ",
				"ZohoBooks.contacts.CREATE",
				"ZohoBooks.contacts.UPDATE",
				"ZohoBooks.invoices.READ",
				"ZohoBooks.invoices.CREATE",
				"ZohoBooks.invoices.UPDATE",
				"ZohoBooks.invoices.DELETE",
				"ZohoBooks.creditnotes.READ",
				"ZohoBooks.creditnotes.CREATE",
				"ZohoBooks.customerpayments.READ",
				"ZohoBooks.customerpayments.CREATE",
				"ZohoBooks.customerpayments.UPDATE",
			}, ",")
		}
		params.Set("scope", scopes)
		accountsServer := metadata[types.OAuthMetadataAccountsServer]
		if accountsServer == "" {
			accountsServer = "https://accounts.zoho.com"
		}
		// Restrict the client-supplied accounts_server to a Zoho domain before
		// building a URL the user's browser is redirected to, so it cannot be
		// turned into an open-redirect or internal-endpoint target.
		if err := types.ValidateZohoEndpoint(accountsServer, "accounts_server"); err != nil {
			return "", err
		}
		if err := validator.ValidateOutboundURL(accountsServer); err != nil {
			return "", ierr.WithError(err).
				WithHint("Invalid accounts_server: must be a public https endpoint").
				Mark(ierr.ErrValidation)
		}
		return fmt.Sprintf("%s/oauth/v2/auth?%s", strings.TrimRight(accountsServer, "/"), params.Encode()), nil

	// Add more providers here:
	// case types.OAuthProviderStripe:
	//     return buildStripeOAuthURL(clientID, redirectURI, state, metadata), nil

	default:
		return "", ierr.NewError(fmt.Sprintf("unsupported OAuth provider: %s", provider)).
			WithHint("Supported providers: quickbooks, zoho_books").
			Mark(ierr.ErrValidation)
	}
}

// ExchangeCodeForConnection exchanges the authorization code for tokens and updates the incomplete connection
func (s *oauthService) ExchangeCodeForConnection(
	ctx context.Context,
	session *types.OAuthSession,
	code, providerAccountID string,
) (string, error) {
	if session.BillingEntityID != nil {
		ctx = types.SetBillingEntityID(ctx, *session.BillingEntityID)
	}

	switch session.Provider {
	case types.OAuthProviderQuickBooks:
		// Find the incomplete connection by session_id
		filter := &types.ConnectionFilter{
			ProviderType: types.SecretProviderQuickBooks,
		}

		connections, err := s.connectionRepo.List(ctx, filter)
		if err != nil {
			return "", ierr.WithError(err).
				WithHint("Failed to retrieve pending connection").
				Mark(ierr.ErrDatabase)
		}

		// Find connection with matching session_id
		var conn *connection.Connection
		for _, c := range connections {
			if c.EncryptedSecretData.QuickBooks != nil && c.EncryptedSecretData.QuickBooks.OAuthSessionData != "" {
				decryptedJSON, err := s.encryptionService.Decrypt(c.EncryptedSecretData.QuickBooks.OAuthSessionData)
				if err != nil {
					continue
				}

				var sessionData map[string]interface{}
				if err := json.Unmarshal([]byte(decryptedJSON), &sessionData); err == nil {
					if storedSessionID, ok := sessionData["session_id"].(string); ok && storedSessionID == session.SessionID {
						conn = c
						break
					}
				}
			}
		}

		if conn == nil {
			return "", ierr.NewError("OAuth session connection not found").
				WithHint("The OAuth session may have expired or been deleted").
				Mark(ierr.ErrNotFound)
		}

		// Build and encrypt QuickBooks connection metadata
		clientID := session.GetCredential(types.OAuthCredentialClientID)
		clientSecret := session.GetCredential(types.OAuthCredentialClientSecret)
		webhookToken := session.GetCredential(types.OAuthCredentialWebhookVerifierToken) // Extract from credentials, not metadata
		environment := session.GetMetadata(types.OAuthMetadataEnvironment)
		redirectURI := session.GetMetadata(types.OAuthMetadataRedirectURI)
		incomeAccountID := session.GetMetadata(types.OAuthMetadataIncomeAccountID)

		// Encrypt sensitive fields
		encryptedClientID, err := s.encryptionService.Encrypt(clientID)
		if err != nil {
			return "", ierr.WithError(err).
				WithHint("Failed to encrypt client ID").
				Mark(ierr.ErrInternal)
		}

		encryptedClientSecret, err := s.encryptionService.Encrypt(clientSecret)
		if err != nil {
			return "", ierr.WithError(err).
				WithHint("Failed to encrypt client secret").
				Mark(ierr.ErrInternal)
		}

		encryptedAuthCode, err := s.encryptionService.Encrypt(code)
		if err != nil {
			return "", ierr.WithError(err).
				WithHint("Failed to encrypt auth code").
				Mark(ierr.ErrInternal)
		}

		// Encrypt webhook_verifier_token if provided in credentials (following Chargebee pattern)
		var encryptedWebhookToken string
		if webhookToken != "" {
			encryptedWebhookToken, err = s.encryptionService.Encrypt(webhookToken)
			if err != nil {
				return "", ierr.WithError(err).
					WithHint("Failed to encrypt webhook verifier token").
					Mark(ierr.ErrInternal)
			}
		}

		// Update connection with encrypted credentials (replace OAuth session data)
		conn.EncryptedSecretData = types.ConnectionMetadata{
			QuickBooks: &types.QuickBooksConnectionMetadata{
				ClientID:             encryptedClientID,
				ClientSecret:         encryptedClientSecret,
				RealmID:              providerAccountID,
				Environment:          environment,
				AuthCode:             encryptedAuthCode,
				RedirectURI:          redirectURI,
				IncomeAccountID:      incomeAccountID,
				WebhookVerifierToken: encryptedWebhookToken, // Include webhook token if provided
			},
		}

		// Update sync config if provided
		if session.SyncConfig != nil {
			conn.SyncConfig = session.SyncConfig
		}

		// Clear metadata - everything sensitive should be in encrypted_secret_data
		conn.Metadata = nil
		conn.UpdatedAt = clock.Now()

		// Update in database
		if err := s.connectionRepo.Update(ctx, conn); err != nil {
			return "", ierr.WithError(err).
				WithHint("Failed to update connection with OAuth credentials").
				Mark(ierr.ErrDatabase)
		}

		s.logger.Info(ctx, "updated connection with OAuth credentials",
			"connection_id", conn.ID,
			"session_id", session.SessionID,
			"realm_id", providerAccountID)

		// CRITICAL: Exchange auth_code for access_token and refresh_token
		// Use the QuickBooks integration client directly
		qbIntegration, err := s.integrationFactory.GetQuickBooksIntegration(ctx)
		if err != nil {
			// Cleanup: Delete the incomplete connection
			_ = s.connectionRepo.Delete(ctx, conn)
			return "", ierr.WithError(err).
				WithHint("Failed to get QuickBooks integration").
				Mark(ierr.ErrInternal)
		}

		// Exchange auth_code for tokens (this updates the connection in DB)
		if err := qbIntegration.Client.EnsureValidAccessToken(ctx); err != nil {
			// Cleanup: Delete the incomplete connection on token exchange failure
			_ = s.connectionRepo.Delete(ctx, conn)
			return "", ierr.WithError(err).
				WithHint("Failed to exchange authorization code for access tokens. The code may have expired.").
				Mark(ierr.ErrInternal)
		}

		s.logger.Info(ctx, "QuickBooks OAuth connection completed successfully",
			"connection_id", conn.ID,
			"realm_id", providerAccountID)

		return conn.ID, nil

	case types.OAuthProviderZohoBooks:
		filter := &types.ConnectionFilter{
			ProviderType: types.SecretProviderZohoBooks,
		}
		connections, err := s.connectionRepo.List(ctx, filter)
		if err != nil {
			return "", ierr.WithError(err).
				WithHint("Failed to retrieve pending Zoho connection").
				Mark(ierr.ErrDatabase)
		}

		var conn *connection.Connection
		for _, c := range connections {
			if c.EncryptedSecretData.ZohoBooks == nil || c.EncryptedSecretData.ZohoBooks.OAuthSessionData == "" {
				continue
			}
			decryptedJSON, decryptErr := s.encryptionService.Decrypt(c.EncryptedSecretData.ZohoBooks.OAuthSessionData)
			if decryptErr != nil {
				continue
			}

			var sessionData map[string]interface{}
			if unmarshalErr := json.Unmarshal([]byte(decryptedJSON), &sessionData); unmarshalErr == nil {
				if storedSessionID, ok := sessionData["session_id"].(string); ok && storedSessionID == session.SessionID {
					conn = c
					break
				}
			}
		}
		if conn == nil {
			return "", ierr.NewError("OAuth session connection not found").
				WithHint("The OAuth session may have expired or been deleted").
				Mark(ierr.ErrNotFound)
		}

		clientID := session.GetCredential(types.OAuthCredentialClientID)
		clientSecret := session.GetCredential(types.OAuthCredentialClientSecret)
		redirectURI := session.GetMetadata(types.OAuthMetadataRedirectURI)
		organizationID := providerAccountID
		if organizationID == "" {
			organizationID = session.GetMetadata(types.OAuthMetadataOrganizationID)
		}
		organizationName := session.GetMetadata(types.OAuthMetadataOrganizationName)
		location := session.GetMetadata(types.OAuthMetadataLocation)
		accountsServer := session.GetMetadata(types.OAuthMetadataAccountsServer)
		if accountsServer == "" {
			accountsServer = "https://accounts.zoho.com"
		}

		// accounts_server is client-supplied (via POST /v1/oauth/complete) and is
		// used verbatim to build the outbound token-exchange URL below, which
		// carries client_id/client_secret. Restrict it to a Zoho domain so those
		// credentials cannot be exfiltrated to an attacker-chosen host, and also
		// run the outbound-URL guard for defense-in-depth against DNS/private-IP
		// tricks (metadata 169.254.169.254, localhost, internal ranges).
		if err := types.ValidateZohoEndpoint(accountsServer, "accounts_server"); err != nil {
			return "", err
		}
		if err := validator.ValidateOutboundURL(accountsServer); err != nil {
			return "", ierr.WithError(err).
				WithHint("Invalid accounts_server: must be a public https endpoint").
				Mark(ierr.ErrValidation)
		}

		form := url.Values{}
		form.Set("code", code)
		form.Set("client_id", clientID)
		form.Set("client_secret", clientSecret)
		form.Set("redirect_uri", redirectURI)
		form.Set("grant_type", "authorization_code")

		tokenURL := fmt.Sprintf("%s/oauth/v2/token", strings.TrimRight(accountsServer, "/"))
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
		if err != nil {
			return "", ierr.WithError(err).WithHint("Failed to create Zoho token exchange request").Mark(ierr.ErrInternal)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

		resp, err := httpclient.NewProviderHTTPClient(30*time.Second, s.logger, string(types.SecretProviderZohoBooks)).Do(req)
		if err != nil {
			return "", ierr.WithError(err).WithHint("Failed to exchange Zoho auth code for tokens").Mark(ierr.ErrInternal)
		}
		defer resp.Body.Close()

		bodyBytes, _ := io.ReadAll(resp.Body)
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			// Do not reflect the raw response body to the caller: the outbound host
			// is client-influenced, so echoing the body back would leak the content
			// of whatever endpoint was reached. Log it server-side instead.
			s.logger.Error(ctx, "Zoho token exchange failed",
				"error", "non_2xx_from_token_endpoint",
				"status_code", resp.StatusCode)
			return "", ierr.NewError("Zoho token exchange failed").
				WithHintf("Zoho token endpoint returned status %d", resp.StatusCode).
				Mark(ierr.ErrHTTPClient)
		}

		var tokenResp struct {
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
			APIDomain    string `json:"api_domain"`
			ExpiresIn    int64  `json:"expires_in"`
			Scope        string `json:"scope"`
		}
		if err := json.Unmarshal(bodyBytes, &tokenResp); err != nil {
			return "", ierr.WithError(err).WithHint("Failed to parse Zoho token response").Mark(ierr.ErrInternal)
		}
		tokenResp.APIDomain = strings.TrimRight(tokenResp.APIDomain, "/")
		if tokenResp.APIDomain != "" {
			if err := types.ValidateZohoEndpoint(tokenResp.APIDomain, "api_domain"); err != nil {
				return "", err
			}
		}
		if tokenResp.RefreshToken == "" {
			return "", ierr.NewError("Zoho refresh token missing in token exchange response").
				WithHint("Ensure OAuth authorize request used access_type=offline and prompt=consent").
				Mark(ierr.ErrHTTPClient)
		}

		encClientID, err := s.encryptionService.Encrypt(clientID)
		if err != nil {
			return "", ierr.WithError(err).WithHint("Failed to encrypt Zoho client_id").Mark(ierr.ErrInternal)
		}
		encClientSecret, err := s.encryptionService.Encrypt(clientSecret)
		if err != nil {
			return "", ierr.WithError(err).WithHint("Failed to encrypt Zoho client_secret").Mark(ierr.ErrInternal)
		}
		encRefreshToken, err := s.encryptionService.Encrypt(tokenResp.RefreshToken)
		if err != nil {
			return "", ierr.WithError(err).WithHint("Failed to encrypt Zoho refresh_token").Mark(ierr.ErrInternal)
		}
		var encAccessToken string
		if tokenResp.AccessToken != "" {
			encAccessToken, err = s.encryptionService.Encrypt(tokenResp.AccessToken)
			if err != nil {
				return "", ierr.WithError(err).WithHint("Failed to encrypt Zoho access_token").Mark(ierr.ErrInternal)
			}
		}

		expiresAt := clock.Now().Add(time.Duration(tokenResp.ExpiresIn) * time.Second)
		var preservedWebhookSecret string
		if conn.EncryptedSecretData.ZohoBooks != nil {
			preservedWebhookSecret = conn.EncryptedSecretData.ZohoBooks.WebhookSecret
		}
		// Older pending connections only had webhook_secret inside OAuthSessionData credentials map.
		if preservedWebhookSecret == "" && conn.EncryptedSecretData.ZohoBooks != nil &&
			conn.EncryptedSecretData.ZohoBooks.OAuthSessionData != "" {
			if encWS, err := zohoEncryptedWebhookSecretFromPendingOAuthSession(
				s.encryptionService, conn.EncryptedSecretData.ZohoBooks.OAuthSessionData); err != nil {
				s.logger.Info(context.Background(), "could not read webhook_secret from pending Zoho OAuth session",
					"error", err, "connection_id", conn.ID)
			} else {
				preservedWebhookSecret = encWS
			}
		}
		conn.EncryptedSecretData = types.ConnectionMetadata{
			ZohoBooks: &types.ZohoBooksConnectionMetadata{
				ClientID:             encClientID,
				ClientSecret:         encClientSecret,
				RefreshToken:         encRefreshToken,
				AccessToken:          encAccessToken,
				RedirectURI:          redirectURI,
				APIDomain:            tokenResp.APIDomain,
				AccountsURL:          accountsServer,
				Location:             location,
				OrganizationID:       organizationID,
				OrganizationName:     organizationName,
				Scopes:               tokenResp.Scope,
				AccessTokenExpiresAt: expiresAt.Format(time.RFC3339),
				WebhookSecret:        preservedWebhookSecret,
			},
		}
		if session.SyncConfig != nil {
			conn.SyncConfig = session.SyncConfig
		}
		conn.Metadata = nil
		conn.UpdatedAt = clock.Now()

		if err := s.connectionRepo.Update(ctx, conn); err != nil {
			return "", ierr.WithError(err).
				WithHint("Failed to update Zoho connection with OAuth credentials").
				Mark(ierr.ErrDatabase)
		}

		s.logger.Info(ctx, "Zoho Books OAuth connection completed successfully",
			"connection_id", conn.ID,
			"organization_id", organizationID)
		return conn.ID, nil

	// Add more providers here:
	// case types.OAuthProviderStripe:
	//     return s.exchangeStripeCode(ctx, session, code)

	default:
		return "", ierr.NewError(fmt.Sprintf("unsupported OAuth provider: %s", session.Provider)).
			WithHint("Supported providers: quickbooks, zoho_books").
			Mark(ierr.ErrValidation)
	}
}
