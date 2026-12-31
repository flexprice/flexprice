package moyasar

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/flexprice/flexprice/internal/domain/connection"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/httpclient"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/security"
	"github.com/flexprice/flexprice/internal/types"
)

// MoyasarClient defines the interface for Moyasar API operations
type MoyasarClient interface {
	GetMoyasarConfig(ctx context.Context) (*MoyasarConfig, error)
	GetDecryptedMoyasarConfig(conn *connection.Connection) (*MoyasarConfig, error)
	HasMoyasarConnection(ctx context.Context) bool
	GetConnection(ctx context.Context) (*connection.Connection, error)
	CreatePayment(ctx context.Context, req *CreatePaymentRequest) (*CreatePaymentResponse, error)
	CreateInvoice(ctx context.Context, req *CreateInvoiceRequest) (*CreateInvoiceResponse, error)
	GetPayment(ctx context.Context, paymentID string) (*MoyasarPayment, error)
	ListPaymentsByMetadata(ctx context.Context, key, value string) ([]MoyasarPayment, error)
	RefundPayment(ctx context.Context, paymentID string, amount int) (*RefundPaymentResponse, error)
	VoidPayment(ctx context.Context, paymentID string) (*MoyasarPayment, error)
	VerifyWebhookSignature(ctx context.Context, payload []byte, signature string) error
	VerifyWebhook(ctx context.Context, webhookID, code string) (*MoyasarWebhook, error)
	// Token methods
	CreateToken(ctx context.Context, req *CreateTokenRequest) (*CreateTokenResponse, error)
	GetToken(ctx context.Context, tokenID string) (*MoyasarToken, error)
	ChargeWithToken(ctx context.Context, tokenID string, amount int, currency, description string, metadata map[string]string, givenID, invoiceID string) (*CreatePaymentResponse, error)
	GetInvoice(ctx context.Context, invoiceID string) (*CreateInvoiceResponse, error)
	CancelInvoice(ctx context.Context, invoiceID string) (*CreateInvoiceResponse, error)
}

// Client handles Moyasar API client setup and configuration
type Client struct {
	connectionRepo    connection.Repository
	encryptionService security.EncryptionService
	logger            *logger.Logger
	httpClient        *http.Client
}

// NewClient creates a new Moyasar client
func NewClient(
	connectionRepo connection.Repository,
	encryptionService security.EncryptionService,
	logger *logger.Logger,
) MoyasarClient {
	return &Client{
		connectionRepo:    connectionRepo,
		encryptionService: encryptionService,
		logger:            logger,
		httpClient: &http.Client{
			Timeout:   30 * time.Second,
			Transport: httpclient.ProviderTransport(nil, logger, string(types.SecretProviderMoyasar)),
		},
	}
}

// GetMoyasarConfig retrieves and decrypts Moyasar configuration for the current environment
func (c *Client) GetMoyasarConfig(ctx context.Context) (*MoyasarConfig, error) {
	// Get Moyasar connection for this environment
	conn, err := c.connectionRepo.GetByProvider(ctx, types.SecretProviderMoyasar)
	if err != nil {
		// Distinguish between not-found and database errors
		if ierr.IsNotFound(err) {
			return nil, ierr.WithError(err).
				WithHint("Moyasar connection not configured for this environment").
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).
			WithHint("Failed to get Moyasar connection").
			Mark(ierr.ErrDatabase)
	}

	moyasarConfig, err := c.GetDecryptedMoyasarConfig(conn)
	if err != nil {
		return nil, ierr.NewError("failed to get Moyasar configuration").
			WithHint("Invalid Moyasar configuration").
			Mark(ierr.ErrValidation)
	}

	// Validate required fields
	if moyasarConfig.SecretKey == "" {
		c.logger.Error(ctx, "missing Moyasar secret key",
			"error", err,
			"connection_id", conn.ID,
			"environment_id", conn.EnvironmentID)
		return nil, ierr.NewError("missing Moyasar secret key").
			WithHint("Configure Moyasar secret key in the connection settings").
			Mark(ierr.ErrValidation)
	}

	return moyasarConfig, nil
}

// GetDecryptedMoyasarConfig decrypts and returns Moyasar configuration
func (c *Client) GetDecryptedMoyasarConfig(conn *connection.Connection) (*MoyasarConfig, error) {
	// Check if the connection has encrypted secret data for Moyasar
	if conn.EncryptedSecretData.Moyasar == nil {
		c.logger.Info(context.Background(), "no moyasar metadata found in encrypted secret data", "connection_id", conn.ID)
		return nil, ierr.NewError("no moyasar configuration found").
			WithHint("Moyasar credentials not configured").
			Mark(ierr.ErrNotFound)
	}

	// Decrypt each field
	secretKey, err := c.encryptionService.Decrypt(conn.EncryptedSecretData.Moyasar.SecretKey)
	if err != nil {
		c.logger.Error(context.Background(), "failed to decrypt secret key", "connection_id", conn.ID, "error", err)
		return nil, ierr.NewError("failed to decrypt secret key").Mark(ierr.ErrInternal)
	}

	// Decrypt publishable key (optional)
	var publishableKey string
	if conn.EncryptedSecretData.Moyasar.PublishableKey != "" {
		publishableKey, err = c.encryptionService.Decrypt(conn.EncryptedSecretData.Moyasar.PublishableKey)
		if err != nil {
			c.logger.Info(context.Background(), "failed to decrypt publishable key", "connection_id", conn.ID, "error", err)
			// Don't fail - publishable key is optional
			publishableKey = ""
		}
	}

	// Decrypt webhook secret (optional)
	var webhookSecret string
	if conn.EncryptedSecretData.Moyasar.WebhookSecret != "" {
		webhookSecret, err = c.encryptionService.Decrypt(conn.EncryptedSecretData.Moyasar.WebhookSecret)
		if err != nil {
			c.logger.Info(context.Background(), "failed to decrypt webhook secret", "connection_id", conn.ID, "error", err)
			// Don't fail - webhook secret is optional
			webhookSecret = ""
		}
	}

	moyasarConfig := &MoyasarConfig{
		PublishableKey: publishableKey,
		SecretKey:      secretKey,
		WebhookSecret:  webhookSecret,
	}

	c.logger.Info(context.Background(), "successfully decrypted moyasar credentials",
		"connection_id", conn.ID,
		"has_publishable_key", publishableKey != "",
		"has_secret_key", secretKey != "",
		"has_webhook_secret", webhookSecret != "")

	return moyasarConfig, nil
}

// HasMoyasarConnection checks if the tenant has a Moyasar connection available
func (c *Client) HasMoyasarConnection(ctx context.Context) bool {
	conn, err := c.connectionRepo.GetByProvider(ctx, types.SecretProviderMoyasar)
	return err == nil && conn != nil && conn.Status == types.StatusPublished
}

// GetConnection retrieves the Moyasar connection for the current context
func (c *Client) GetConnection(ctx context.Context) (*connection.Connection, error) {
	conn, err := c.connectionRepo.GetByProvider(ctx, types.SecretProviderMoyasar)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to get Moyasar connection").
			Mark(ierr.ErrDatabase)
	}
	if conn == nil {
		return nil, ierr.NewError("Moyasar connection not found").
			WithHint("Moyasar connection not configured for this environment").
			Mark(ierr.ErrNotFound)
	}
	return conn, nil
}

// getSignaturePreview returns a safe preview of the signature for logging
func getSignaturePreview(signature string) string {
	if len(signature) == 0 {
		return "[EMPTY]"
	}
	if len(signature) <= 8 {
		return "[REDACTED]"
	}
	// Return first 4 and last 4 characters with redaction in between
	return signature[:4] + "..." + signature[len(signature)-4:]
}

// CreatePayment creates a payment in Moyasar
func (c *Client) CreatePayment(ctx context.Context, req *CreatePaymentRequest) (*CreatePaymentResponse, error) {
	config, err := c.GetMoyasarConfig(ctx)
	if err != nil {
		return nil, err
	}

	// Marshal request body
	bodyBytes, err := json.Marshal(req)
	if err != nil {
		return nil, ierr.NewError("failed to marshal payment request").
			WithHint("Invalid payment request data").
			Mark(ierr.ErrInternal)
	}

	// Create HTTP request
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, BaseURL+"/payments", bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, ierr.NewError("failed to create HTTP request").Mark(ierr.ErrInternal)
	}

	// Set headers - Moyasar uses HTTP Basic Auth with secret key as username
	httpReq.SetBasicAuth(config.SecretKey, "")
	httpReq.Header.Set("Content-Type", "application/json")

	// Execute request
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		c.logger.Error(ctx, "failed to create payment in Moyasar", "error", err)
		return nil, ierr.NewError("failed to create payment in Moyasar").
			WithHint("Unable to connect to Moyasar API").
			Mark(ierr.ErrInternal)
	}
	defer resp.Body.Close()

	// Read response body
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, ierr.NewError("failed to read Moyasar response").Mark(ierr.ErrInternal)
	}

	// Handle non-2xx responses
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errResp ErrorResponse
		if err := json.Unmarshal(respBody, &errResp); err == nil {
			c.logger.Error(ctx, "Moyasar API error", "status", resp.StatusCode, "message", errResp.Message, "type", errResp.Type, "errors", errResp.Errors, "error", err)
			return nil, ierr.NewError(errResp.Message).
				WithHint("Moyasar payment creation failed").
				WithReportableDetails(map[string]interface{}{
					"type":   errResp.Type,
					"errors": errResp.Errors,
				}).
				Mark(ierr.ErrInternal)
		}
		return nil, ierr.NewError("Moyasar API error").
			WithHint(fmt.Sprintf("HTTP status %d", resp.StatusCode)).
			Mark(ierr.ErrInternal)
	}

	// Parse successful response
	var payment CreatePaymentResponse
	if err := json.Unmarshal(respBody, &payment); err != nil {
		return nil, ierr.NewError("failed to parse Moyasar response").Mark(ierr.ErrInternal)
	}

	c.logger.Info(ctx, "successfully created payment in Moyasar",
		"payment_id", payment.ID,
		"status", payment.Status,
		"amount", payment.Amount)

	return &payment, nil
}

// CreateInvoice creates an invoice (payment link) in Moyasar
func (c *Client) CreateInvoice(ctx context.Context, req *CreateInvoiceRequest) (*CreateInvoiceResponse, error) {
	config, err := c.GetMoyasarConfig(ctx)
	if err != nil {
		return nil, err
	}

	// Marshal request body
	bodyBytes, err := json.Marshal(req)
	if err != nil {
		return nil, ierr.NewError("failed to marshal invoice request").
			WithHint("Invalid invoice request data").
			Mark(ierr.ErrInternal)
	}

	// Create HTTP request
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, BaseURL+"/invoices", bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, ierr.NewError("failed to create HTTP request").Mark(ierr.ErrInternal)
	}

	// Set headers - Moyasar uses HTTP Basic Auth with secret key as username
	httpReq.SetBasicAuth(config.SecretKey, "")
	httpReq.Header.Set("Content-Type", "application/json")

	// Execute request
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		c.logger.Error(ctx, "failed to create invoice in Moyasar", "error", err)
		return nil, ierr.NewError("failed to create invoice in Moyasar").
			WithHint("Unable to connect to Moyasar API").
			Mark(ierr.ErrInternal)
	}
	defer resp.Body.Close()

	// Read response body
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, ierr.NewError("failed to read Moyasar response").Mark(ierr.ErrInternal)
	}

	// Handle non-2xx responses
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errResp ErrorResponse
		if err := json.Unmarshal(respBody, &errResp); err == nil {
			c.logger.Error(ctx, "Moyasar API error", "status", resp.StatusCode, "message", errResp.Message, "type", errResp.Type, "errors", errResp.Errors, "error", err)
			return nil, ierr.NewError(errResp.Message).
				WithHint("Moyasar invoice creation failed").
				WithReportableDetails(map[string]interface{}{
					"type":   errResp.Type,
					"errors": errResp.Errors,
				}).
				Mark(ierr.ErrInternal)
		}
		return nil, ierr.NewError("Moyasar API error").
			WithHint(fmt.Sprintf("HTTP status %d", resp.StatusCode)).
			Mark(ierr.ErrInternal)
	}

	// Parse successful response
	var invoice CreateInvoiceResponse
	if err := json.Unmarshal(respBody, &invoice); err != nil {
		return nil, ierr.NewError("failed to parse Moyasar invoice response").Mark(ierr.ErrInternal)
	}

	c.logger.Info(ctx, "successfully created invoice in Moyasar",
		"invoice_id", invoice.ID,
		"status", invoice.Status,
		"amount", invoice.Amount,
		"url_present", invoice.URL != "")

	return &invoice, nil
}

// GetPayment retrieves a payment by ID from Moyasar
func (c *Client) GetPayment(ctx context.Context, paymentID string) (*MoyasarPayment, error) {
	config, err := c.GetMoyasarConfig(ctx)
	if err != nil {
		return nil, err
	}

	// Create HTTP request
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, BaseURL+"/payments/"+paymentID, nil)
	if err != nil {
		return nil, ierr.NewError("failed to create HTTP request").Mark(ierr.ErrInternal)
	}

	// Set headers
	httpReq.SetBasicAuth(config.SecretKey, "")
	httpReq.Header.Set("Content-Type", "application/json")

	// Execute request
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		c.logger.Error(ctx, "failed to get payment from Moyasar", "error", err, "payment_id", paymentID)
		return nil, ierr.NewError("failed to get payment from Moyasar").
			WithHint("Unable to connect to Moyasar API").
			Mark(ierr.ErrInternal)
	}
	defer resp.Body.Close()

	// Read response body
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, ierr.NewError("failed to read Moyasar response").Mark(ierr.ErrInternal)
	}

	// Handle non-2xx responses
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode == 404 {
			return nil, ierr.NewError("payment not found").
				WithHint(fmt.Sprintf("Payment %s not found in Moyasar", paymentID)).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.NewError("Moyasar API error").
			WithHint(fmt.Sprintf("HTTP status %d", resp.StatusCode)).
			Mark(ierr.ErrInternal)
	}

	// Parse successful response
	var payment MoyasarPayment
	if err := json.Unmarshal(respBody, &payment); err != nil {
		return nil, ierr.NewError("failed to parse Moyasar response").Mark(ierr.ErrInternal)
	}

	c.logger.Info(ctx, "successfully fetched payment from Moyasar",
		"payment_id", payment.ID,
		"status", payment.Status)

	return &payment, nil
}

// ListPaymentsByMetadata lists every Moyasar payment whose metadata[key] equals value, across all pages.
func (c *Client) ListPaymentsByMetadata(ctx context.Context, key, value string) ([]MoyasarPayment, error) {
	config, err := c.GetMoyasarConfig(ctx)
	if err != nil {
		return nil, err
	}

	var payments []MoyasarPayment
	for page := 1; page > 0; {
		query := url.Values{}
		query.Set("metadata["+key+"]", value)
		query.Set("page", fmt.Sprintf("%d", page))

		httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, BaseURL+"/payments?"+query.Encode(), nil)
		if err != nil {
			return nil, ierr.NewError("failed to create HTTP request").Mark(ierr.ErrInternal)
		}
		httpReq.SetBasicAuth(config.SecretKey, "")

		resp, err := c.httpClient.Do(httpReq)
		if err != nil {
			c.logger.Error(ctx, "failed to list payments from Moyasar", "error", err, "metadata_key", key)
			return nil, ierr.NewError("failed to list payments from Moyasar").
				WithHint("Unable to connect to Moyasar API").
				Mark(ierr.ErrInternal)
		}
		respBody, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return nil, ierr.NewError("failed to read Moyasar response").Mark(ierr.ErrInternal)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, ierr.NewError("Moyasar API error").
				WithHint(fmt.Sprintf("HTTP status %d", resp.StatusCode)).
				Mark(ierr.ErrInternal)
		}

		var list PaymentListResponse
		if err := json.Unmarshal(respBody, &list); err != nil {
			return nil, ierr.NewError("failed to parse Moyasar response").Mark(ierr.ErrInternal)
		}
		payments = append(payments, list.Payments...)

		page = 0
		if list.Meta != nil {
			page = list.Meta.NextPage
		}
	}
	return payments, nil
}

// RefundPayment refunds a payment in Moyasar
func (c *Client) RefundPayment(ctx context.Context, paymentID string, amount int) (*RefundPaymentResponse, error) {
	config, err := c.GetMoyasarConfig(ctx)
	if err != nil {
		return nil, err
	}

	// Build request body
	reqBody := map[string]interface{}{}
	if amount > 0 {
		reqBody["amount"] = amount
	}

	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		return nil, ierr.NewError("failed to marshal refund request").Mark(ierr.ErrInternal)
	}

	// Create HTTP request
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, BaseURL+"/payments/"+paymentID+"/refund", bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, ierr.NewError("failed to create HTTP request").Mark(ierr.ErrInternal)
	}

	// Set headers
	httpReq.SetBasicAuth(config.SecretKey, "")
	httpReq.Header.Set("Content-Type", "application/json")

	// Execute request
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		c.logger.Error(ctx, "failed to refund payment in Moyasar", "error", err, "payment_id", paymentID)
		return nil, ierr.NewError("failed to refund payment in Moyasar").
			WithHint("Unable to connect to Moyasar API").
			Mark(ierr.ErrInternal)
	}
	defer resp.Body.Close()

	// Read response body
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, ierr.NewError("failed to read Moyasar response").Mark(ierr.ErrInternal)
	}

	// Handle non-2xx responses
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errResp ErrorResponse
		if err := json.Unmarshal(respBody, &errResp); err == nil {
			return nil, ierr.NewError(errResp.Message).
				WithHint("Moyasar refund failed").
				Mark(ierr.ErrInternal)
		}
		return nil, ierr.NewError("Moyasar API error").
			WithHint(fmt.Sprintf("HTTP status %d", resp.StatusCode)).
			Mark(ierr.ErrInternal)
	}

	// Parse successful response
	var refund RefundPaymentResponse
	if err := json.Unmarshal(respBody, &refund); err != nil {
		return nil, ierr.NewError("failed to parse Moyasar response").Mark(ierr.ErrInternal)
	}

	c.logger.Info(ctx, "successfully refunded payment in Moyasar",
		"payment_id", paymentID,
		"refund_id", refund.ID,
		"amount", refund.Amount)

	return &refund, nil
}

// VoidPayment voids a paid or authorized payment in Moyasar.
// This is intended for AUTH payments
func (c *Client) VoidPayment(ctx context.Context, paymentID string) (*MoyasarPayment, error) {
	config, err := c.GetMoyasarConfig(ctx)
	if err != nil {
		return nil, err
	}

	body, err := json.Marshal(map[string]string{"reason": "card_verification"})
	if err != nil {
		return nil, ierr.NewError("failed to marshal void request").Mark(ierr.ErrInternal)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, BaseURL+"/payments/"+paymentID+"/void", bytes.NewReader(body))
	if err != nil {
		return nil, ierr.NewError("failed to create HTTP request").Mark(ierr.ErrInternal)
	}

	// Set headers
	httpReq.SetBasicAuth(config.SecretKey, "")
	httpReq.Header.Set("Content-Type", "application/json")

	// Execute request
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		c.logger.Error(ctx, "failed to void payment in Moyasar", "error", err, "payment_id", paymentID)
		return nil, ierr.NewError("failed to void payment in Moyasar").
			WithHint("Unable to connect to Moyasar API").
			Mark(ierr.ErrInternal)
	}
	defer resp.Body.Close()

	// Read response body
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, ierr.NewError("failed to read Moyasar response").Mark(ierr.ErrInternal)
	}

	// Handle non-2xx responses
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errResp ErrorResponse
		if err := json.Unmarshal(respBody, &errResp); err == nil {
			return nil, ierr.NewError(errResp.Message).
				WithHint("Moyasar void failed").
				Mark(ierr.ErrInternal)
		}
		return nil, ierr.NewError("Moyasar API error").
			WithHint(fmt.Sprintf("HTTP status %d", resp.StatusCode)).
			Mark(ierr.ErrInternal)
	}

	// Parse successful response
	var payment MoyasarPayment
	if err := json.Unmarshal(respBody, &payment); err != nil {
		return nil, ierr.NewError("failed to parse Moyasar response").Mark(ierr.ErrInternal)
	}

	c.logger.Info(ctx, "successfully voided payment in Moyasar",
		"payment_id", paymentID,
		"status", payment.Status)

	return &payment, nil
}

// VerifyWebhookSignature verifies the Moyasar webhook signature
func (c *Client) VerifyWebhookSignature(ctx context.Context, payload []byte, signature string) error {
	config, err := c.GetMoyasarConfig(ctx)
	if err != nil {
		c.logger.Error(ctx, "failed to get Moyasar config for signature verification", "error", err)
		return ierr.NewError("failed to verify webhook signature").
			WithHint("Unable to verify Moyasar webhook signature").
			Mark(ierr.ErrInternal)
	}

	// Use webhook secret for verification
	secretForVerification := config.WebhookSecret
	if secretForVerification == "" {
		c.logger.Error(ctx, "webhook secret not configured", "error", err)
		return ierr.NewError("webhook secret not configured").
			WithHint("Configure Moyasar webhook secret").
			Mark(ierr.ErrValidation)
	}

	// Decode the received signature from hex
	decodedSignature, err := hex.DecodeString(signature)
	if err != nil {
		c.logger.Error(ctx, "failed to decode webhook signature",
			"error", err,
			"signature_length", len(signature),
			"signature_preview", getSignaturePreview(signature))
		return ierr.NewError("invalid webhook signature format").
			WithHint("Signature must be a valid hex string").
			Mark(ierr.ErrValidation)
	}

	// Calculate expected HMAC
	mac := hmac.New(sha256.New, []byte(secretForVerification))
	mac.Write(payload)
	expectedMAC := mac.Sum(nil)

	// Use constant-time comparison to prevent timing attacks
	if !hmac.Equal(expectedMAC, decodedSignature) {
		c.logger.Error(ctx, "webhook signature mismatch",
			"error", err,
			"expected_mac_length", len(expectedMAC),
			"received_signature_length", len(decodedSignature),
			"payload_length", len(payload),
			"using_webhook_secret", config.WebhookSecret != "")
		return ierr.NewError("webhook signature verification failed").
			WithHint("Invalid webhook signature").
			Mark(ierr.ErrValidation)
	}

	c.logger.Info(ctx, "webhook signature verified successfully",
		"using_webhook_secret", config.WebhookSecret != "")
	return nil
}

// VerifyWebhook confirms a webhook endpoint with the code Moyasar delivered to it
// in a webhook_verification event. Unverified webhooks receive no events.
func (c *Client) VerifyWebhook(ctx context.Context, webhookID, code string) (*MoyasarWebhook, error) {
	config, err := c.GetMoyasarConfig(ctx)
	if err != nil {
		return nil, err
	}

	body, err := json.Marshal(map[string]string{"code": code})
	if err != nil {
		return nil, ierr.NewError("failed to marshal webhook verification request").Mark(ierr.ErrInternal)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, BaseURL+"/webhooks/"+url.PathEscape(webhookID)+"/verify", bytes.NewReader(body))
	if err != nil {
		return nil, ierr.NewError("failed to create HTTP request").Mark(ierr.ErrInternal)
	}

	httpReq.SetBasicAuth(config.SecretKey, "")
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		c.logger.Error(ctx, "failed to verify webhook in Moyasar", "error", err, "webhook_id", webhookID)
		return nil, ierr.NewError("failed to verify webhook in Moyasar").
			WithHint("Unable to connect to Moyasar API").
			Mark(ierr.ErrInternal)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, ierr.NewError("failed to read Moyasar response").Mark(ierr.ErrInternal)
	}

	// The error type (webhook_verification_invalid, _expired, _locked,
	// webhook_already_verified) goes in the hint so callers can log why.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errResp ErrorResponse
		if err := json.Unmarshal(respBody, &errResp); err == nil {
			return nil, ierr.NewError(errResp.Message).
				WithHint(fmt.Sprintf("Moyasar webhook verification failed: %s", errResp.Type)).
				Mark(ierr.ErrInternal)
		}
		return nil, ierr.NewError("Moyasar API error").
			WithHint(fmt.Sprintf("HTTP status %d", resp.StatusCode)).
			Mark(ierr.ErrInternal)
	}

	var webhook MoyasarWebhook
	if err := json.Unmarshal(respBody, &webhook); err != nil {
		return nil, ierr.NewError("failed to parse Moyasar response").Mark(ierr.ErrInternal)
	}

	c.logger.Info(ctx, "successfully verified webhook in Moyasar",
		"webhook_id", webhook.ID,
		"verified", webhook.Verified)

	return &webhook, nil
}

// ============================================================================
// Token Methods
// ============================================================================

// CreateToken creates a token for a card in Moyasar
func (c *Client) CreateToken(ctx context.Context, req *CreateTokenRequest) (*CreateTokenResponse, error) {
	config, err := c.GetMoyasarConfig(ctx)
	if err != nil {
		return nil, err
	}

	// Marshal request body
	bodyBytes, err := json.Marshal(req)
	if err != nil {
		return nil, ierr.NewError("failed to marshal token request").
			WithHint("Invalid token request data").
			Mark(ierr.ErrInternal)
	}

	// Create HTTP request
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, BaseURL+"/tokens", bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, ierr.NewError("failed to create HTTP request").Mark(ierr.ErrInternal)
	}

	// Set headers - always use secret key for server-side token creation
	httpReq.SetBasicAuth(config.SecretKey, "")
	httpReq.Header.Set("Content-Type", "application/json")

	// Execute request
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		c.logger.Error(ctx, "failed to create token in Moyasar", "error", err)
		return nil, ierr.NewError("failed to create token in Moyasar").
			WithHint("Unable to connect to Moyasar API").
			Mark(ierr.ErrInternal)
	}
	defer resp.Body.Close()

	// Read response body
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, ierr.NewError("failed to read Moyasar response").Mark(ierr.ErrInternal)
	}

	// Handle non-2xx responses
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errResp ErrorResponse
		if err := json.Unmarshal(respBody, &errResp); err == nil {
			c.logger.Error(ctx, "Moyasar API error", "status", resp.StatusCode, "message", errResp.Message, "error", err)
			return nil, ierr.NewError(errResp.Message).
				WithHint("Moyasar token creation failed").
				Mark(ierr.ErrInternal)
		}
		return nil, ierr.NewError("Moyasar API error").
			WithHint(fmt.Sprintf("HTTP status %d", resp.StatusCode)).
			Mark(ierr.ErrInternal)
	}

	// Parse successful response
	var token CreateTokenResponse
	if err := json.Unmarshal(respBody, &token); err != nil {
		return nil, ierr.NewError("failed to parse Moyasar response").Mark(ierr.ErrInternal)
	}

	c.logger.Info(ctx, "successfully created token in Moyasar",
		"token_id", token.ID,
		"status", token.Status,
		"brand", token.Brand)

	return &token, nil
}

// GetToken retrieves a token from Moyasar by ID
func (c *Client) GetToken(ctx context.Context, tokenID string) (*MoyasarToken, error) {
	config, err := c.GetMoyasarConfig(ctx)
	if err != nil {
		return nil, err
	}

	// Create HTTP request
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, BaseURL+"/tokens/"+tokenID, nil)
	if err != nil {
		return nil, ierr.NewError("failed to create HTTP request").Mark(ierr.ErrInternal)
	}

	// Set headers
	httpReq.SetBasicAuth(config.SecretKey, "")
	httpReq.Header.Set("Content-Type", "application/json")

	// Execute request
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		c.logger.Error(ctx, "failed to get token from Moyasar", "error", err, "token_id", tokenID)
		return nil, ierr.NewError("failed to get token from Moyasar").
			WithHint("Unable to connect to Moyasar API").
			Mark(ierr.ErrInternal)
	}
	defer resp.Body.Close()

	// Read response body
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, ierr.NewError("failed to read Moyasar response").Mark(ierr.ErrInternal)
	}

	// Handle non-2xx responses
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode == 404 {
			return nil, ierr.NewError("token not found").
				WithHint(fmt.Sprintf("Token %s not found in Moyasar", tokenID)).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.NewError("Moyasar API error").
			WithHint(fmt.Sprintf("HTTP status %d", resp.StatusCode)).
			Mark(ierr.ErrInternal)
	}

	// Parse successful response
	var token MoyasarToken
	if err := json.Unmarshal(respBody, &token); err != nil {
		return nil, ierr.NewError("failed to parse Moyasar response").Mark(ierr.ErrInternal)
	}

	c.logger.Info(ctx, "successfully fetched token from Moyasar",
		"token_id", token.ID,
		"status", token.Status)

	return &token, nil
}

// ChargeWithToken charges a payment using a saved token
func (c *Client) ChargeWithToken(ctx context.Context, tokenID string, amount int, currency, description string, metadata map[string]string, givenID, invoiceID string) (*CreatePaymentResponse, error) {
	// Build payment request with token source
	req := &CreatePaymentRequest{
		Amount:      amount,
		Currency:    currency,
		Description: description,
		Metadata:    metadata,
		GivenID:     givenID,
		InvoiceID:   invoiceID,
		Source: &PaymentSource{
			Type:  PaymentSourceTypeToken,
			Token: tokenID,
		},
	}

	c.logger.Info(ctx, "charging payment with token",
		"amount", amount,
		"currency", currency)

	return c.CreatePayment(ctx, req)
}

// GetInvoice retrieves a hosted invoice, with the payments made on it, by ID from Moyasar
func (c *Client) GetInvoice(ctx context.Context, invoiceID string) (*CreateInvoiceResponse, error) {
	config, err := c.GetMoyasarConfig(ctx)
	if err != nil {
		return nil, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, BaseURL+"/invoices/"+invoiceID, nil)
	if err != nil {
		return nil, ierr.NewError("failed to create HTTP request").Mark(ierr.ErrInternal)
	}

	httpReq.SetBasicAuth(config.SecretKey, "")
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		c.logger.Error(ctx, "failed to get invoice from Moyasar", "error", err, "moyasar_invoice_id", invoiceID)
		return nil, ierr.NewError("failed to get invoice from Moyasar").
			WithHint("Unable to connect to Moyasar API").
			Mark(ierr.ErrInternal)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, ierr.NewError("failed to read Moyasar response").Mark(ierr.ErrInternal)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode == http.StatusNotFound {
			return nil, ierr.NewError("invoice not found").
				WithHint(fmt.Sprintf("Invoice %s not found in Moyasar", invoiceID)).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.NewError("Moyasar API error").
			WithHint(fmt.Sprintf("HTTP status %d", resp.StatusCode)).
			Mark(ierr.ErrInternal)
	}

	var invoice CreateInvoiceResponse
	if err := json.Unmarshal(respBody, &invoice); err != nil {
		return nil, ierr.NewError("failed to parse Moyasar invoice response").Mark(ierr.ErrInternal)
	}

	return &invoice, nil
}

// CancelInvoice cancels a hosted invoice in Moyasar so it can no longer be paid
func (c *Client) CancelInvoice(ctx context.Context, invoiceID string) (*CreateInvoiceResponse, error) {
	config, err := c.GetMoyasarConfig(ctx)
	if err != nil {
		return nil, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPut, BaseURL+"/invoices/"+invoiceID+"/cancel", nil)
	if err != nil {
		return nil, ierr.NewError("failed to create HTTP request").Mark(ierr.ErrInternal)
	}

	httpReq.SetBasicAuth(config.SecretKey, "")
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		c.logger.Error(ctx, "failed to cancel invoice in Moyasar", "error", err, "moyasar_invoice_id", invoiceID)
		return nil, ierr.NewError("failed to cancel invoice in Moyasar").
			WithHint("Unable to connect to Moyasar API").
			Mark(ierr.ErrInternal)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, ierr.NewError("failed to read Moyasar response").Mark(ierr.ErrInternal)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errResp ErrorResponse
		if err := json.Unmarshal(respBody, &errResp); err == nil {
			return nil, ierr.NewError(errResp.Message).
				WithHint("Moyasar invoice cancel failed").
				Mark(ierr.ErrInternal)
		}
		return nil, ierr.NewError("Moyasar API error").
			WithHint(fmt.Sprintf("HTTP status %d", resp.StatusCode)).
			Mark(ierr.ErrInternal)
	}

	var invoice CreateInvoiceResponse
	if err := json.Unmarshal(respBody, &invoice); err != nil {
		return nil, ierr.NewError("failed to parse Moyasar invoice response").Mark(ierr.ErrInternal)
	}

	c.logger.Info(ctx, "canceled invoice in Moyasar",
		"moyasar_invoice_id", invoiceID,
		"status", invoice.Status)

	return &invoice, nil
}
