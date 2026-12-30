package hubspot

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"

	"github.com/flexprice/flexprice/internal/domain/connection"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/httpclient"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/security"
	"github.com/flexprice/flexprice/internal/types"
)

const (
	HubSpotAPIBaseURL = "https://api.hubapi.com"
)

// HubSpotClient defines the interface for HubSpot API operations
type HubSpotClient interface {
	GetConnection(ctx context.Context) (*connection.Connection, error)
	GetHubSpotConfig(ctx context.Context) (*HubSpotConfig, error)
	GetDecryptedHubSpotConfig(conn *connection.Connection) (*HubSpotConfig, error)
	VerifyWebhookSignatureV3(method string, uri string, requestBody []byte, timestamp string, signature string, clientSecret string) bool
	GetDeal(ctx context.Context, dealID string) (*DealResponse, error)
	GetContact(ctx context.Context, contactID string) (*ContactResponse, error)
	GetDealAssociations(ctx context.Context, dealID string) (*AssociationResponse, error)
	HasHubSpotConnection(ctx context.Context) bool

	// Invoice operations
	CreateInvoice(ctx context.Context, req *InvoiceCreateRequest) (*InvoiceResponse, error)
	UpdateInvoice(ctx context.Context, invoiceID string, properties InvoiceProperties) (*InvoiceResponse, error)
	CreateLineItem(ctx context.Context, req *LineItemCreateRequest) (*LineItemResponse, error)
	AssociateLineItemToInvoice(ctx context.Context, lineItemID, invoiceID string) error
	AssociateInvoiceToContact(ctx context.Context, invoiceID, contactID string) error

	// Deal operations
	UpdateDeal(ctx context.Context, dealID string, properties map[string]string) (*DealUpdateResponse, error)
	CreateDealLineItem(ctx context.Context, req *DealLineItemCreateRequest) (*DealLineItemResponse, error)
	UpdateDealLineItem(ctx context.Context, lineItemID string, properties *DealLineItemProperties) error
	DeleteDealLineItem(ctx context.Context, lineItemID string) error

	// Quote operations
	CreateQuote(ctx context.Context, req *QuoteCreateRequest) (*QuoteResponse, error)
	UpdateQuote(ctx context.Context, quoteID string, properties QuoteProperties) error
	CreateQuoteLineItem(ctx context.Context, req *QuoteLineItemCreateRequest) (*DealLineItemResponse, error)
	AssociateQuoteToDeal(ctx context.Context, quoteID, dealID string) error
	AssociateQuoteToContact(ctx context.Context, quoteID, contactID string) error
	AssociateLineItemToQuote(ctx context.Context, lineItemID, quoteID string) error
	GetQuoteTemplates(ctx context.Context) ([]QuoteTemplate, error)
	AssociateQuoteToTemplate(ctx context.Context, quoteID, templateID string) error
}

// Client handles HubSpot API client setup and configuration
type Client struct {
	connectionRepo    connection.Repository
	encryptionService security.EncryptionService
	logger            *logger.Logger
	httpClient        httpclient.Client
}

// NewClient creates a new HubSpot client
func NewClient(
	connectionRepo connection.Repository,
	encryptionService security.EncryptionService,
	logger *logger.Logger,
) HubSpotClient {
	return &Client{
		connectionRepo:    connectionRepo,
		encryptionService: encryptionService,
		logger:            logger,
		httpClient:        httpclient.NewProviderClient(logger, string(types.SecretProviderHubSpot)),
	}
}

// HubSpotConfig holds decrypted HubSpot configuration
type HubSpotConfig struct {
	AccessToken  string
	ClientSecret string
	AppID        string
}

// GetHubSpotConfig retrieves and decrypts HubSpot configuration for the current environment
func (c *Client) GetHubSpotConfig(ctx context.Context) (*HubSpotConfig, error) {
	// Get HubSpot connection for this environment
	conn, err := c.connectionRepo.GetByProvider(ctx, types.SecretProviderHubSpot)
	if err != nil {
		return nil, ierr.NewError("failed to get HubSpot connection").
			WithHint("HubSpot connection not configured for this environment").
			Mark(ierr.ErrNotFound)
	}

	hubspotConfig, err := c.GetDecryptedHubSpotConfig(conn)
	if err != nil {
		return nil, ierr.NewError("failed to get HubSpot configuration").
			WithHint("Invalid HubSpot configuration").
			Mark(ierr.ErrValidation)
	}

	// Validate required fields - CRITICAL for preventing API call failures
	if hubspotConfig.AccessToken == "" {
		c.logger.Error(ctx, "missing HubSpot access token",
			"error", err,
			"connection_id", conn.ID,
			"environment_id", conn.EnvironmentID)
		return nil, ierr.NewError("missing HubSpot access token").
			WithHint("Configure HubSpot access token in the connection settings").
			Mark(ierr.ErrValidation)
	}

	if hubspotConfig.ClientSecret == "" {
		c.logger.Info(ctx, "missing HubSpot client secret (required for webhook verification)",
			"connection_id", conn.ID,
			"environment_id", conn.EnvironmentID)
		// Don't fail - client secret is only needed for webhooks, not API calls
	}

	return hubspotConfig, nil
}

// GetDecryptedHubSpotConfig decrypts and returns HubSpot configuration
func (c *Client) GetDecryptedHubSpotConfig(conn *connection.Connection) (*HubSpotConfig, error) {
	// Decrypt the connection metadata if it's encrypted
	decryptedMetadata, err := c.decryptConnectionMetadata(conn)
	if err != nil {
		return nil, err
	}

	// Extract HubSpot configuration from decrypted metadata
	hubspotConfig := &HubSpotConfig{}

	if accessToken, exists := decryptedMetadata["access_token"]; exists {
		hubspotConfig.AccessToken = accessToken
	}

	if clientSecret, exists := decryptedMetadata["client_secret"]; exists {
		hubspotConfig.ClientSecret = clientSecret
	}

	if appID, exists := decryptedMetadata["app_id"]; exists {
		hubspotConfig.AppID = appID
	}

	return hubspotConfig, nil
}

// decryptConnectionMetadata decrypts the connection encrypted secret data
func (c *Client) decryptConnectionMetadata(conn *connection.Connection) (types.Metadata, error) {
	// Check if the connection has encrypted secret data
	if conn.EncryptedSecretData.HubSpot == nil {
		return types.Metadata{}, nil
	}

	// For HubSpot connections, decrypt the structured metadata
	if conn.ProviderType == types.SecretProviderHubSpot {
		// Decrypt each field
		accessToken, err := c.encryptionService.Decrypt(conn.EncryptedSecretData.HubSpot.AccessToken)
		if err != nil {
			c.logger.Error(context.Background(), "failed to decrypt access token", "connection_id", conn.ID, "error", err)
			return nil, ierr.NewError("failed to decrypt access token").Mark(ierr.ErrInternal)
		}

		clientSecret, err := c.encryptionService.Decrypt(conn.EncryptedSecretData.HubSpot.ClientSecret)
		if err != nil {
			c.logger.Error(context.Background(), "failed to decrypt client secret", "connection_id", conn.ID, "error", err)
			return nil, ierr.NewError("failed to decrypt client secret").Mark(ierr.ErrInternal)
		}

		decryptedMetadata := types.Metadata{
			"access_token":  accessToken,
			"client_secret": clientSecret,
			"app_id":        conn.EncryptedSecretData.HubSpot.AppID,
		}

		return decryptedMetadata, nil
	}

	return types.Metadata{}, nil
}

// VerifyWebhookSignatureV3 verifies the HubSpot webhook signature (v3 format)
// v3 format: Base64(HMAC-SHA256(clientSecret, method + uri + body + timestamp))
func (c *Client) VerifyWebhookSignatureV3(method string, uri string, requestBody []byte, timestamp string, signature string, clientSecret string) bool {
	if signature == "" {
		return false
	}

	// Build the source string: method + uri + body + timestamp
	sourceString := method + uri + string(requestBody) + timestamp

	// Compute HMAC SHA256 of the source string
	mac := hmac.New(sha256.New, []byte(clientSecret))
	mac.Write([]byte(sourceString))
	computedMAC := mac.Sum(nil)

	// HubSpot v3 sends Base64-encoded signature
	computedSignature := base64.StdEncoding.EncodeToString(computedMAC)

	// Use constant-time comparison to prevent timing attacks
	isValid := hmac.Equal([]byte(computedSignature), []byte(signature))

	if !isValid {
		c.logger.Info(context.Background(), "webhook signature verification failed",
			"source_string_length", len(sourceString))
	}

	return isValid
}

func (c *Client) buildRequest(ctx context.Context, method, url string, payload any, marshalErrMsg string, withContentType bool) (*httpclient.Request, error) {
	config, err := c.GetHubSpotConfig(ctx)
	if err != nil {
		return nil, err
	}

	var reqBody []byte
	if payload != nil {
		reqBody, err = json.Marshal(payload)
		if err != nil {
			return nil, ierr.NewError(marshalErrMsg).Mark(ierr.ErrInternal)
		}
	}

	headers := map[string]string{
		"Authorization": "Bearer " + config.AccessToken,
	}
	if withContentType {
		headers["Content-Type"] = "application/json"
	}

	return &httpclient.Request{
		Method:  method,
		URL:     url,
		Headers: headers,
		Body:    reqBody,
	}, nil
}

func (c *Client) getCRMObject(ctx context.Context, url, resource, idField, idVal string, out any) error {
	req, err := c.buildRequest(ctx, http.MethodGet, url, nil, "", true)
	if err != nil {
		return err
	}

	resp, err := c.httpClient.Send(ctx, req)
	if err != nil {
		return ierr.NewError(fmt.Sprintf("failed to fetch %s from HubSpot", resource)).
			WithHint("HubSpot API error").
			Mark(ierr.ErrHTTPClient)
	}

	if resp.StatusCode != http.StatusOK {
		c.logger.Error(ctx, "hubspot api error",
			"error", err,
			"status", resp.StatusCode,
			"body", string(resp.Body),
			idField, idVal)
		return ierr.NewError(fmt.Sprintf("failed to fetch %s from HubSpot", resource)).
			WithHint(fmt.Sprintf("HubSpot API returned status %d", resp.StatusCode)).
			Mark(ierr.ErrHTTPClient)
	}

	if err := json.Unmarshal(resp.Body, out); err != nil {
		return ierr.NewError(fmt.Sprintf("failed to decode %s response", resource)).Mark(ierr.ErrInternal)
	}

	return nil
}

func hubspotStatusHint(statusCode int, resp *httpclient.Response, includeBody bool) string {
	if !includeBody {
		return fmt.Sprintf("HubSpot API returned status %d", statusCode)
	}
	responseBody := ""
	if resp != nil && resp.Body != nil {
		responseBody = string(resp.Body)
	}
	return fmt.Sprintf("HubSpot API returned status %d: %s", statusCode, responseBody)
}

func (c *Client) doCRMWrite(
	ctx context.Context,
	method, url string,
	payload any,
	marshalErrMsg, verb, gerund, noun, connHint string,
	acceptedStatuses []int,
	bodyInHint bool,
	out any,
	idKey, idVal string,
) error {
	httpReq, err := c.buildRequest(ctx, method, url, payload, marshalErrMsg, true)
	if err != nil {
		return err
	}

	resp, err := c.httpClient.Send(ctx, httpReq)
	if err != nil {
		if httpErr, ok := httpclient.IsHTTPError(err); ok {
			if idKey != "" {
				c.logger.Error(ctx, fmt.Sprintf("HubSpot API error %s %s", gerund, noun),
					"error", err,
					"status_code", httpErr.StatusCode,
					"url", url,
					idKey, idVal)
			} else {
				c.logger.Error(ctx, fmt.Sprintf("HubSpot API error %s %s", gerund, noun),
					"error", err,
					"status_code", httpErr.StatusCode,
					"url", url)
			}
			return ierr.NewError(fmt.Sprintf("failed to %s %s in HubSpot", verb, noun)).
				WithHint(hubspotStatusHint(httpErr.StatusCode, resp, bodyInHint)).
				Mark(ierr.ErrHTTPClient)
		}

		if idKey != "" {
			c.logger.Error(ctx, fmt.Sprintf("http client error %s %s", gerund, noun),
				"error", err,
				"url", url,
				idKey, idVal)
		} else {
			c.logger.Error(ctx, fmt.Sprintf("http client error %s %s", gerund, noun),
				"error", err,
				"url", url)
		}
		return ierr.NewError(fmt.Sprintf("failed to %s %s in HubSpot", verb, noun)).
			WithHint(connHint).
			Mark(ierr.ErrHTTPClient)
	}

	if !slices.Contains(acceptedStatuses, resp.StatusCode) {
		if idKey != "" {
			c.logger.Info(ctx, fmt.Sprintf("hubspot %s %s error", verb, noun),
				"status", resp.StatusCode,
				"url", url,
				idKey, idVal)
		} else {
			c.logger.Info(ctx, fmt.Sprintf("hubspot %s %s error", verb, noun),
				"status", resp.StatusCode,
				"url", url)
		}
		return ierr.NewError(fmt.Sprintf("failed to %s %s in HubSpot", verb, noun)).
			WithHint(hubspotStatusHint(resp.StatusCode, resp, bodyInHint)).
			Mark(ierr.ErrHTTPClient)
	}

	if out != nil {
		if err := json.Unmarshal(resp.Body, out); err != nil {
			return ierr.NewError(fmt.Sprintf("failed to decode %s response", noun)).Mark(ierr.ErrInternal)
		}
	}

	return nil
}

func (c *Client) associateDefault(
	ctx context.Context,
	fromType, fromID, toType, toID string,
	errMsg, logMsg string,
	includeBodyHint bool,
	id1Key, id1Val, id2Key, id2Val string,
) error {
	url := fmt.Sprintf("%s/crm/v4/objects/%s/%s/associations/default/%s/%s",
		HubSpotAPIBaseURL, fromType, fromID, toType, toID)

	httpReq, err := c.buildRequest(ctx, http.MethodPut, url, nil, "", false)
	if err != nil {
		return err
	}

	resp, err := c.httpClient.Send(ctx, httpReq)
	if err != nil {
		return ierr.NewError(errMsg).
			WithHint("Check HubSpot API connectivity").
			Mark(ierr.ErrHTTPClient)
	}

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		c.logger.Error(ctx, logMsg,
			"error", err,
			"status", resp.StatusCode,
			"body", string(resp.Body),
			id1Key, id1Val,
			id2Key, id2Val)
		return ierr.NewError(errMsg).
			WithHint(hubspotStatusHint(resp.StatusCode, resp, includeBodyHint)).
			Mark(ierr.ErrHTTPClient)
	}

	return nil
}

// GetDeal fetches a deal from HubSpot by ID with associated contacts
func (c *Client) GetDeal(ctx context.Context, dealID string) (*DealResponse, error) {
	url := fmt.Sprintf("%s/crm/v3/objects/deals/%s?associations=contacts&properties=hs_acv,hs_arr,hs_mrr,hs_tcv,amount,dealname,dealstage", HubSpotAPIBaseURL, dealID)
	var deal DealResponse
	if err := c.getCRMObject(ctx, url, "deal", "deal_id", dealID, &deal); err != nil {
		return nil, err
	}
	return &deal, nil
}

// GetContact fetches a contact from HubSpot by ID
func (c *Client) GetContact(ctx context.Context, contactID string) (*ContactResponse, error) {
	url := fmt.Sprintf("%s/crm/v3/objects/contacts/%s", HubSpotAPIBaseURL, contactID)
	var contact ContactResponse
	if err := c.getCRMObject(ctx, url, "contact", "contact_id", contactID, &contact); err != nil {
		return nil, err
	}
	return &contact, nil
}

// GetDealAssociations fetches associated contacts for a deal
func (c *Client) GetDealAssociations(ctx context.Context, dealID string) (*AssociationResponse, error) {
	url := fmt.Sprintf("%s/crm/v3/objects/deals/%s/associations/contacts", HubSpotAPIBaseURL, dealID)
	var associations AssociationResponse
	if err := c.getCRMObject(ctx, url, "associations", "deal_id", dealID, &associations); err != nil {
		return nil, err
	}
	return &associations, nil
}

// CreateInvoice creates a draft invoice in HubSpot
func (c *Client) CreateInvoice(ctx context.Context, req *InvoiceCreateRequest) (*InvoiceResponse, error) {
	url := fmt.Sprintf("%s/crm/v3/objects/invoices", HubSpotAPIBaseURL)
	var invoice InvoiceResponse
	err := c.doCRMWrite(ctx, http.MethodPost, url, req,
		"failed to marshal invoice request",
		"create", "creating", "invoice",
		"Check HubSpot API connectivity and access token",
		[]int{http.StatusCreated}, false, &invoice, "", "")
	if err != nil {
		return nil, err
	}
	return &invoice, nil
}

// UpdateInvoice updates an existing invoice in HubSpot
func (c *Client) UpdateInvoice(ctx context.Context, invoiceID string, properties InvoiceProperties) (*InvoiceResponse, error) {
	url := fmt.Sprintf("%s/crm/v3/objects/invoices/%s", HubSpotAPIBaseURL, invoiceID)
	var invoice InvoiceResponse
	err := c.doCRMWrite(ctx, http.MethodPatch, url, map[string]interface{}{"properties": properties},
		"failed to marshal invoice update request",
		"update", "updating", "invoice",
		"Check HubSpot API connectivity",
		[]int{http.StatusOK}, false, &invoice,
		"invoice_id", invoiceID)
	if err != nil {
		return nil, err
	}
	return &invoice, nil
}

// UpdateDeal updates a HubSpot deal with the given properties
func (c *Client) UpdateDeal(ctx context.Context, dealID string, properties map[string]string) (*DealUpdateResponse, error) {
	url := fmt.Sprintf("%s/crm/v3/objects/deals/%s", HubSpotAPIBaseURL, dealID)
	var deal DealUpdateResponse
	err := c.doCRMWrite(ctx, http.MethodPatch, url, &DealUpdateRequest{Properties: properties},
		"failed to marshal deal update request",
		"update", "updating", "deal",
		"Check HubSpot API connectivity",
		[]int{http.StatusOK}, false, &deal,
		"deal_id", dealID)
	if err != nil {
		return nil, err
	}
	return &deal, nil
}

// CreateLineItem creates a line item in HubSpot
func (c *Client) CreateLineItem(ctx context.Context, req *LineItemCreateRequest) (*LineItemResponse, error) {
	url := fmt.Sprintf("%s/crm/v3/objects/line_items", HubSpotAPIBaseURL)
	httpReq, err := c.buildRequest(ctx, http.MethodPost, url, req, "failed to marshal line item request", true)
	if err != nil {
		return nil, err
	}

	resp, err := c.httpClient.Send(ctx, httpReq)
	if err != nil {
		c.logger.Error(ctx, "http client error creating line item",
			"error", err,
			"url", url)
		return nil, ierr.NewError("failed to create line item in HubSpot").
			WithHint("Check HubSpot API connectivity").
			Mark(ierr.ErrHTTPClient)
	}

	if resp.StatusCode != http.StatusCreated {
		c.logger.Error(ctx, "hubspot create line item error",
			"error", err,
			"status", resp.StatusCode,
			"url", url)
		return nil, ierr.NewError("failed to create line item in HubSpot").
			WithHint(fmt.Sprintf("HubSpot API returned status %d", resp.StatusCode)).
			Mark(ierr.ErrHTTPClient)
	}

	var lineItem LineItemResponse
	if err := json.Unmarshal(resp.Body, &lineItem); err != nil {
		return nil, ierr.NewError("failed to decode line item response").Mark(ierr.ErrInternal)
	}

	return &lineItem, nil
}

// AssociateLineItemToInvoice associates a line item with an invoice
func (c *Client) AssociateLineItemToInvoice(ctx context.Context, lineItemID, invoiceID string) error {
	return c.associateDefault(ctx, "line_items", lineItemID, "invoices", invoiceID,
		"failed to associate line item to invoice", "hubspot associate line item error", false,
		"line_item_id", lineItemID, "invoice_id", invoiceID)
}

// AssociateInvoiceToContact associates an invoice with a contact
func (c *Client) AssociateInvoiceToContact(ctx context.Context, invoiceID, contactID string) error {
	return c.associateDefault(ctx, "invoices", invoiceID, "contacts", contactID,
		"failed to associate invoice to contact", "hubspot associate invoice error", false,
		"invoice_id", invoiceID, "contact_id", contactID)
}

// GetConnection returns the HubSpot connection for the current context.
func (c *Client) GetConnection(ctx context.Context) (*connection.Connection, error) {
	return c.connectionRepo.GetByProvider(ctx, types.SecretProviderHubSpot)
}

// HasHubSpotConnection checks if the tenant has a HubSpot connection available
func (c *Client) HasHubSpotConnection(ctx context.Context) bool {
	conn, err := c.connectionRepo.GetByProvider(ctx, types.SecretProviderHubSpot)
	return err == nil && conn != nil && conn.Status == types.StatusPublished
}

// CreateDealLineItem creates a new line item in HubSpot and associates it with a deal
func (c *Client) CreateDealLineItem(ctx context.Context, req *DealLineItemCreateRequest) (*DealLineItemResponse, error) {
	url := fmt.Sprintf("%s/crm/v3/objects/line_items", HubSpotAPIBaseURL)
	httpReq, err := c.buildRequest(ctx, http.MethodPost, url, req, "failed to marshal line item create request", true)
	if err != nil {
		return nil, err
	}

	resp, err := c.httpClient.Send(ctx, httpReq)
	if err != nil {
		if httpErr, ok := httpclient.IsHTTPError(err); ok {
			c.logger.Error(ctx, "HubSpot API error creating line item",
				"error", err,
				"status_code", httpErr.StatusCode,
				"url", url)
			return nil, ierr.NewError("failed to create line item in HubSpot").
				WithHint(fmt.Sprintf("HubSpot API returned status %d", httpErr.StatusCode)).
				Mark(ierr.ErrHTTPClient)
		}

		c.logger.Error(ctx, "http client error creating line item",
			"error", err,
			"url", url)
		return nil, ierr.NewError("failed to create line item in HubSpot").
			WithHint("Check HubSpot API connectivity").
			Mark(ierr.ErrHTTPClient)
	}

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		c.logger.Error(ctx, "hubspot create line item error",
			"error", err,
			"status", resp.StatusCode,
			"url", url)
		return nil, ierr.NewError("failed to create line item in HubSpot").
			WithHint(fmt.Sprintf("HubSpot API returned status %d", resp.StatusCode)).
			Mark(ierr.ErrHTTPClient)
	}

	var lineItem DealLineItemResponse
	if err := json.Unmarshal(resp.Body, &lineItem); err != nil {
		return nil, ierr.NewError("failed to decode line item response").Mark(ierr.ErrInternal)
	}

	return &lineItem, nil
}

func (c *Client) UpdateDealLineItem(ctx context.Context, lineItemID string, properties *DealLineItemProperties) error {
	url := fmt.Sprintf("%s/crm/v3/objects/line_items/%s", HubSpotAPIBaseURL, lineItemID)
	httpReq, err := c.buildRequest(ctx, http.MethodPatch, url, map[string]interface{}{"properties": properties}, "failed to marshal line item update request", true)
	if err != nil {
		return err
	}

	resp, err := c.httpClient.Send(ctx, httpReq)
	if err != nil {
		c.logger.Error(ctx, "http client error updating line item",
			"error", err,
			"url", url,
			"line_item_id", lineItemID)
		return ierr.NewError("failed to update line item in HubSpot").
			WithHint("Check HubSpot API connectivity").
			Mark(ierr.ErrHTTPClient)
	}

	if resp.StatusCode != http.StatusOK {
		c.logger.Error(ctx, "hubspot update line item error",
			"error", fmt.Sprintf("unexpected status %d", resp.StatusCode),
			"status", resp.StatusCode,
			"url", url,
			"line_item_id", lineItemID)
		return ierr.NewError("failed to update line item in HubSpot").
			WithHint(fmt.Sprintf("HubSpot API returned status %d", resp.StatusCode)).
			Mark(ierr.ErrHTTPClient)
	}

	return nil
}

func (c *Client) DeleteDealLineItem(ctx context.Context, lineItemID string) error {
	url := fmt.Sprintf("%s/crm/v3/objects/line_items/%s", HubSpotAPIBaseURL, lineItemID)
	httpReq, err := c.buildRequest(ctx, http.MethodDelete, url, nil, "", false)
	if err != nil {
		return err
	}

	resp, err := c.httpClient.Send(ctx, httpReq)
	if err != nil {
		if httpErr, ok := httpclient.IsHTTPError(err); ok && httpErr.StatusCode == http.StatusNotFound {
			return ierr.NewError("HubSpot line item not found").
				WithHint("The line item no longer exists in HubSpot").
				Mark(ierr.ErrNotFound)
		}
		c.logger.Error(ctx, "http client error deleting line item",
			"error", err,
			"url", url,
			"line_item_id", lineItemID)
		return ierr.NewError("failed to delete line item in HubSpot").
			WithHint("Check HubSpot API connectivity").
			Mark(ierr.ErrHTTPClient)
	}

	if resp.StatusCode == http.StatusNotFound {
		return ierr.NewError("HubSpot line item not found").
			WithHint("The line item no longer exists in HubSpot").
			Mark(ierr.ErrNotFound)
	}

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		c.logger.Error(ctx, "hubspot delete line item error",
			"error", fmt.Sprintf("unexpected status %d", resp.StatusCode),
			"status", resp.StatusCode,
			"url", url,
			"line_item_id", lineItemID)
		return ierr.NewError("failed to delete line item in HubSpot").
			WithHint(fmt.Sprintf("HubSpot API returned status %d", resp.StatusCode)).
			Mark(ierr.ErrHTTPClient)
	}

	return nil
}

// CreateQuote creates a new quote in HubSpot
func (c *Client) CreateQuote(ctx context.Context, req *QuoteCreateRequest) (*QuoteResponse, error) {
	url := fmt.Sprintf("%s/crm/v3/objects/quotes", HubSpotAPIBaseURL)
	var quote QuoteResponse
	err := c.doCRMWrite(ctx, http.MethodPost, url, req,
		"failed to marshal quote request",
		"create", "creating", "quote",
		"Check HubSpot API connectivity",
		[]int{http.StatusOK, http.StatusCreated}, true, &quote, "", "")
	if err != nil {
		return nil, err
	}
	return &quote, nil
}

// UpdateQuote updates a quote in HubSpot
func (c *Client) UpdateQuote(ctx context.Context, quoteID string, properties QuoteProperties) error {
	url := fmt.Sprintf("%s/crm/v3/objects/quotes/%s", HubSpotAPIBaseURL, quoteID)

	// Build properties map with only non-empty values
	// This is necessary because omitempty doesn't work for empty strings in Go
	// Also, hs_esign_enabled should be a boolean, not a string
	props := make(map[string]interface{})
	if properties.Title != "" {
		props["hs_title"] = properties.Title
	}
	if properties.ExpirationDate != "" {
		props["hs_expiration_date"] = properties.ExpirationDate
	}
	if properties.Status != "" {
		props["hs_status"] = properties.Status
	}
	if properties.ESignEnabled != "" {
		// Per docs: hs_esign_enabled should be string "true" or "false"
		props["hs_esign_enabled"] = properties.ESignEnabled
	}

	return c.doCRMWrite(ctx, http.MethodPatch, url, map[string]interface{}{"properties": props},
		"failed to marshal quote update request",
		"update", "updating", "quote",
		"Check HubSpot API connectivity",
		[]int{http.StatusOK, http.StatusNoContent}, true, nil, "", "")
}

// CreateQuoteLineItem creates a new line item in HubSpot and associates it with a quote
func (c *Client) CreateQuoteLineItem(ctx context.Context, req *QuoteLineItemCreateRequest) (*DealLineItemResponse, error) {
	url := fmt.Sprintf("%s/crm/v3/objects/line_items", HubSpotAPIBaseURL)
	httpReq, err := c.buildRequest(ctx, http.MethodPost, url, req, "failed to marshal quote line item create request", true)
	if err != nil {
		return nil, err
	}

	resp, err := c.httpClient.Send(ctx, httpReq)
	if err != nil {
		if httpErr, ok := httpclient.IsHTTPError(err); ok {
			c.logger.Error(ctx, "HubSpot API error creating quote line item",
				"error", err,
				"status_code", httpErr.StatusCode,
				"url", url)
			return nil, ierr.NewError("failed to create quote line item in HubSpot").
				WithHint(fmt.Sprintf("HubSpot API returned status %d", httpErr.StatusCode)).
				Mark(ierr.ErrHTTPClient)
		}

		c.logger.Error(ctx, "http client error creating quote line item",
			"error", err,
			"url", url)
		return nil, ierr.NewError("failed to create quote line item in HubSpot").
			WithHint("Check HubSpot API connectivity").
			Mark(ierr.ErrHTTPClient)
	}

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		c.logger.Error(ctx, "hubspot create quote line item error",
			"error", err,
			"status", resp.StatusCode,
			"url", url)
		return nil, ierr.NewError("failed to create quote line item in HubSpot").
			WithHint(fmt.Sprintf("HubSpot API returned status %d: %s", resp.StatusCode, string(resp.Body))).
			Mark(ierr.ErrHTTPClient)
	}

	var lineItem DealLineItemResponse
	if err := json.Unmarshal(resp.Body, &lineItem); err != nil {
		return nil, ierr.NewError("failed to decode quote line item response").Mark(ierr.ErrInternal)
	}

	return &lineItem, nil
}

// AssociateQuoteToDeal associates a quote with a deal
func (c *Client) AssociateQuoteToDeal(ctx context.Context, quoteID, dealID string) error {
	// Association type 5 is quote to deal (HUBSPOT_DEFINED)
	return c.associateDefault(ctx, "quotes", quoteID, "deals", dealID,
		"failed to associate quote to deal", "hubspot associate quote error", true,
		"quote_id", quoteID, "deal_id", dealID)
}

// AssociateQuoteToContact associates a quote with a contact
func (c *Client) AssociateQuoteToContact(ctx context.Context, quoteID, contactID string) error {
	// Association type for quote to contact (HUBSPOT_DEFINED)
	return c.associateDefault(ctx, "quotes", quoteID, "contacts", contactID,
		"failed to associate quote to contact", "hubspot associate quote to contact error", true,
		"quote_id", quoteID, "contact_id", contactID)
}

// AssociateLineItemToQuote associates a line item with a quote
func (c *Client) AssociateLineItemToQuote(ctx context.Context, lineItemID, quoteID string) error {
	// Use quote-to-line-item association (standard direction per HubSpot docs)
	return c.associateDefault(ctx, "quotes", quoteID, "line_items", lineItemID,
		"failed to associate line item to quote", "hubspot associate line item to quote error", true,
		"line_item_id", lineItemID, "quote_id", quoteID)
}

// GetQuoteTemplates retrieves all quote templates from HubSpot
func (c *Client) GetQuoteTemplates(ctx context.Context) ([]QuoteTemplate, error) {
	url := fmt.Sprintf("%s/crm/v3/objects/quote_template?properties=hs_name", HubSpotAPIBaseURL)
	httpReq, err := c.buildRequest(ctx, http.MethodGet, url, nil, "", true)
	if err != nil {
		return nil, err
	}

	resp, err := c.httpClient.Send(ctx, httpReq)
	if err != nil {
		return nil, ierr.NewError("failed to fetch quote templates").
			WithHint("Check HubSpot API connectivity").
			Mark(ierr.ErrHTTPClient)
	}

	if resp.StatusCode != http.StatusOK {
		c.logger.Error(ctx, "hubspot get quote templates error",
			"error", err,
			"status", resp.StatusCode,
			"body", string(resp.Body))
		return nil, ierr.NewError("failed to fetch quote templates").
			WithHint(fmt.Sprintf("HubSpot API returned status %d: %s", resp.StatusCode, string(resp.Body))).
			Mark(ierr.ErrHTTPClient)
	}

	var response struct {
		Results []QuoteTemplate `json:"results"`
	}
	if err := json.Unmarshal(resp.Body, &response); err != nil {
		return nil, ierr.NewError("failed to decode quote templates response").Mark(ierr.ErrInternal)
	}

	return response.Results, nil
}

// AssociateQuoteToTemplate associates a quote with a quote template
// Per HubSpot docs: associationTypeId 286 is for quote to quote template
func (c *Client) AssociateQuoteToTemplate(ctx context.Context, quoteID, templateID string) error {
	return c.associateDefault(ctx, "quotes", quoteID, "quote_template", templateID,
		"failed to associate quote to template", "hubspot associate quote to template error", true,
		"quote_id", quoteID, "template_id", templateID)
}
