package v1

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/gin-gonic/gin"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/integration"
	chargebeewebhook "github.com/flexprice/flexprice/internal/integration/chargebee/webhook"
	moyasarwebhook "github.com/flexprice/flexprice/internal/integration/moyasar/webhook"
	nomodwebhook "github.com/flexprice/flexprice/internal/integration/nomod/webhook"
	paddlewebhook "github.com/flexprice/flexprice/internal/integration/paddle/webhook"
	quickbookswebhook "github.com/flexprice/flexprice/internal/integration/quickbooks/webhook"
	razorpaywebhook "github.com/flexprice/flexprice/internal/integration/razorpay/webhook"
	"github.com/flexprice/flexprice/internal/integration/stripe/webhook"
	whopwebhook "github.com/flexprice/flexprice/internal/integration/whop/webhook"
	zohowebhook "github.com/flexprice/flexprice/internal/integration/zoho/webhook"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/svix"
	"github.com/flexprice/flexprice/internal/types"
	flexwebhook "github.com/flexprice/flexprice/internal/webhook"
	"github.com/flexprice/flexprice/internal/webhook/publisher"
)

// WebhookHandler handles webhook-related endpoints
type WebhookHandler struct {
	config                          *config.Configuration
	svixClient                      *svix.Client
	logger                          *logger.Logger
	integrationFactory              *integration.Factory
	customerService                 interfaces.CustomerService
	paymentService                  interfaces.PaymentService
	invoiceService                  interfaces.InvoiceService
	planService                     interfaces.PlanService
	subscriptionService             interfaces.SubscriptionService
	entityIntegrationMappingService interfaces.EntityIntegrationMappingService
	checkoutSessionService          interfaces.CheckoutSessionService
	refundService                   interfaces.RefundService
	db                              postgres.IClient
	webhookService                  *flexwebhook.WebhookService
	billingEntityService            service.BillingEntityService
	emailNotificationService        service.EmailNotificationService
	webhookPublisher                publisher.WebhookPublisher
}

// NewWebhookHandler creates a new webhook handler
func NewWebhookHandler(
	cfg *config.Configuration,
	svixClient *svix.Client,
	logger *logger.Logger,
	integrationFactory *integration.Factory,
	customerService interfaces.CustomerService,
	paymentService interfaces.PaymentService,
	invoiceService interfaces.InvoiceService,
	planService interfaces.PlanService,
	subscriptionService interfaces.SubscriptionService,
	entityIntegrationMappingService interfaces.EntityIntegrationMappingService,
	checkoutSessionService interfaces.CheckoutSessionService,
	refundService interfaces.RefundService,
	db postgres.IClient,
	webhookService *flexwebhook.WebhookService,
	billingEntityService service.BillingEntityService,
	emailNotificationService service.EmailNotificationService,
	webhookPublisher publisher.WebhookPublisher,
) *WebhookHandler {
	return &WebhookHandler{
		config:                          cfg,
		svixClient:                      svixClient,
		logger:                          logger,
		integrationFactory:              integrationFactory,
		customerService:                 customerService,
		paymentService:                  paymentService,
		invoiceService:                  invoiceService,
		planService:                     planService,
		subscriptionService:             subscriptionService,
		entityIntegrationMappingService: entityIntegrationMappingService,
		checkoutSessionService:          checkoutSessionService,
		refundService:                   refundService,
		db:                              db,
		webhookService:                  webhookService,
		billingEntityService:            billingEntityService,
		emailNotificationService:        emailNotificationService,
		webhookPublisher:                webhookPublisher,
	}
}

// webhookConnectionQueryParam names the query parameter that ties a webhook to one connection.
const webhookConnectionQueryParam = "connection"

// webhookContext sets the URL's tenant and environment, then the entity that owns the connection named by ?connection=,
// or the default entity when the URL names no connection.
func (h *WebhookHandler) webhookContext(c *gin.Context, provider types.SecretProvider) (context.Context, error) {
	ctx := types.SetTenantID(c.Request.Context(), c.Param("tenant_id"))
	ctx = types.SetEnvironmentID(ctx, c.Param("environment_id"))

	var err error
	if connectionID := c.Query(webhookConnectionQueryParam); connectionID != "" {
		ctx, err = h.billingEntityService.ScopeToConnection(ctx, connectionID, provider)
	} else {
		ctx, err = h.billingEntityService.ScopeToDefault(ctx)
		// The old URL never read the tenant, so an unknown one is handled as before, with no entity.
		if ierr.IsNotFound(err) {
			h.logger.Info(ctx, "webhook tenant not found, handling without a billing entity",
				"tenant_id", c.Param("tenant_id"),
				"environment_id", c.Param("environment_id"))
			err = nil
		}
	}
	if err != nil {
		return nil, err
	}
	c.Request = c.Request.WithContext(ctx)
	return ctx, nil
}

// rejectWebhookContext answers 404 for an unknown or mismatched connection in the URL and 500 otherwise.
func (h *WebhookHandler) rejectWebhookContext(c *gin.Context, err error) {
	ctx := c.Request.Context()
	if ierr.IsNotFound(err) && c.Query(webhookConnectionQueryParam) != "" {
		h.logger.Info(ctx, "webhook connection not found",
			"tenant_id", c.Param("tenant_id"),
			"environment_id", c.Param("environment_id"),
			"connection_id", c.Query(webhookConnectionQueryParam))
		c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"error": "Webhook connection not found"})
		return
	}
	h.logger.Error(ctx, "failed to resolve webhook context",
		"error", err,
		"tenant_id", c.Param("tenant_id"),
		"environment_id", c.Param("environment_id"),
		"connection_id", c.Query(webhookConnectionQueryParam))
	c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "Failed to process webhook"})
}

// rejectWebhookConnection answers 404 when the provider has no published connection in scope and 500 otherwise.
func (h *WebhookHandler) rejectWebhookConnection(c *gin.Context, provider types.SecretProvider, err error) {
	ctx := c.Request.Context()
	if ierr.IsNotFound(err) {
		h.logger.Info(ctx, "webhook connection not found",
			"provider", provider,
			"tenant_id", c.Param("tenant_id"),
			"environment_id", c.Param("environment_id"))
		c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"error": "Webhook connection not found"})
		return
	}
	h.logger.Error(ctx, "failed to resolve webhook connection",
		"error", err,
		"provider", provider,
		"tenant_id", c.Param("tenant_id"),
		"environment_id", c.Param("environment_id"))
	c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "Failed to process webhook"})
}

// finishWebhook answers the processing result: 200 on success, 500 when a redelivery could succeed,
// 200 with an Error log when it could not.
func (h *WebhookHandler) finishWebhook(c *gin.Context, provider types.SecretProvider, err error, fields ...any) {
	if err == nil {
		c.JSON(http.StatusOK, gin.H{"message": "Webhook processed successfully"})
		return
	}

	retryable := webhookRetryable(err)
	logFields := append([]any{
		"error", err,
		"provider", provider,
		"retryable", retryable,
		"tenant_id", c.Param("tenant_id"),
		"environment_id", c.Param("environment_id"),
	}, fields...)
	h.logger.Error(c.Request.Context(), "webhook processing failed", logFields...)

	if retryable {
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "Webhook processing failed"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "Webhook received"})
}

// GetDashboardURL handles the GET /webhooks/dashboard endpoint
func (h *WebhookHandler) GetDashboardURL(c *gin.Context) {
	if !h.config.Webhook.Svix.Enabled {
		c.JSON(http.StatusOK, gin.H{
			"url":          "",
			"svix_enabled": false,
		})
		return
	}

	tenantID := types.GetTenantID(c.Request.Context())
	environmentID := types.GetEnvironmentID(c.Request.Context())

	// Get or create Svix application
	appID, err := h.svixClient.GetOrCreateApplication(c.Request.Context(), tenantID, environmentID)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to get/create Svix application",
			"error", err,
			"tenant_id", tenantID,
			"environment_id", environmentID,
		)
		c.Error(err)
		return
	}

	// Get app-portal access url and token
	url, token, err := h.svixClient.GetDashboardURL(c.Request.Context(), appID)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to get Svix app-portal token",
			"error", err,
			"tenant_id", tenantID,
			"environment_id", environmentID,
			"app_id", appID,
		)
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"svix_enabled": true,
		"url":          url,
		"token":        token,
		"app_id":       appID,
	})
}

func (h *WebhookHandler) RetryOutboundWebhook(c *gin.Context) {
	ctx := c.Request.Context()
	var req dto.RetryOutboundWebhookRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Provide a JSON body with system_event_id (system_events.id).").
			Mark(ierr.ErrValidation))
		return
	}

	err := h.webhookService.RetriggerSystemEvent(ctx, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), req.SystemEventID)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusAccepted, dto.RetryOutboundWebhookResponse{
		Success:       true,
		Message:       "Webhook delivery completed for the system event",
		SystemEventID: req.SystemEventID,
	})
}

func (h *WebhookHandler) HandleStripeWebhook(c *gin.Context) {
	tenantID := c.Param("tenant_id")
	environmentID := c.Param("environment_id")

	if tenantID == "" || environmentID == "" {
		h.logger.Info(c.Request.Context(), "missing tenant_id or environment_id in webhook URL")
		c.JSON(http.StatusBadRequest, gin.H{
			"error": "tenant_id and environment_id are required",
		})
		return
	}

	// Read the raw request body
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to read request body", "error", err)
		c.JSON(http.StatusBadRequest, gin.H{
			"error": "Failed to read request body",
		})
		return
	}

	// Get Stripe signature from headers
	signature := c.GetHeader("Stripe-Signature")
	if signature == "" {
		h.logger.Error(c.Request.Context(), "missing Stripe-Signature header", "error", err)
		c.JSON(http.StatusBadRequest, gin.H{
			"error": "Missing Stripe-Signature header",
		})
		return
	}

	ctx, err := h.webhookContext(c, types.SecretProviderStripe)
	if err != nil {
		h.rejectWebhookContext(c, err)
		return
	}

	// Get Stripe integration
	stripeIntegration, err := h.integrationFactory.GetStripeIntegration(ctx)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to get Stripe integration", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{
			"error": "Stripe integration not available",
		})
		return
	}

	// Get Stripe client and configuration
	_, stripeConfig, err := stripeIntegration.Client.GetStripeClient(ctx)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to get Stripe client and configuration",
			"error", err,
			"environment_id", environmentID,
		)
		c.JSON(http.StatusBadRequest, gin.H{
			"error": "Stripe connection not configured for this environment",
		})
		return
	}

	// Verify webhook secret is configured
	if stripeConfig.WebhookSecret == "" {
		h.logger.Error(c.Request.Context(), "webhook secret not configured for Stripe connection",
			"error", err,
			"environment_id", environmentID,
		)
		c.JSON(http.StatusBadRequest, gin.H{
			"error": "Webhook secret not configured",
		})
		return
	}

	// Log webhook processing (without sensitive data)
	h.logger.Debug(c.Request.Context(), "processing webhook",
		"environment_id", environmentID,
		"tenant_id", tenantID,
		"payload_length", len(body),
	)

	// Parse and verify the webhook event using new integration
	event, err := stripeIntegration.PaymentSvc.ParseWebhookEvent(body, signature, stripeConfig.WebhookSecret)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to parse/verify Stripe webhook event", "error", err)
		c.JSON(http.StatusBadRequest, gin.H{
			"error": "Failed to verify webhook signature or parse event",
		})
		return
	}

	// Create service dependencies for webhook handler
	serviceDeps := &webhook.ServiceDependencies{
		CustomerService:                 h.customerService,
		PaymentService:                  h.paymentService,
		InvoiceService:                  h.invoiceService,
		PlanService:                     h.planService,
		SubscriptionService:             h.subscriptionService,
		EntityIntegrationMappingService: h.entityIntegrationMappingService,
		CheckoutSessionService:          h.checkoutSessionService,
		DB:                              h.db,
	}

	// Handle the webhook event using new integration
	err = stripeIntegration.WebhookHandler.HandleWebhookEvent(ctx, event, environmentID, serviceDeps)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to handle webhook event", "error", err)
		status := http.StatusInternalServerError
		if allValidationErrors(err) {
			status = http.StatusBadRequest
		}
		c.JSON(status, gin.H{
			"error": "Failed to process webhook event",
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"message": "Webhook processed successfully",
	})
}

const hubspotTimestampToleranceMs = int64(300000)

func hubspotTimestampFresh(timestampMs, nowMs int64) bool {
	skew := nowMs - timestampMs
	return skew <= hubspotTimestampToleranceMs && skew >= -hubspotTimestampToleranceMs
}

func (h *WebhookHandler) HandleHubSpotWebhook(c *gin.Context) {
	tenantID := c.Param("tenant_id")
	environmentID := c.Param("environment_id")

	if tenantID == "" || environmentID == "" {
		h.logger.Info(c.Request.Context(), "missing tenant_id or environment_id in webhook URL",
			"tenant_id", tenantID,
			"environment_id", environmentID)
		c.JSON(http.StatusBadRequest, gin.H{"error": "tenant_id and environment_id are required"})
		return
	}

	// Read the raw request body
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to read request body", "error", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": "Failed to read request body"})
		return
	}

	// Get HubSpot v3 signature and timestamp headers
	signature := c.GetHeader("X-HubSpot-Signature-v3")
	timestamp := c.GetHeader("X-HubSpot-Request-Timestamp")

	if signature == "" {
		h.logger.Error(c.Request.Context(), "missing X-HubSpot-Signature-v3 header", "error", "signature_header_missing")
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Missing X-HubSpot-Signature-v3 header"})
		return
	}

	if timestamp == "" {
		h.logger.Error(c.Request.Context(), "missing X-HubSpot-Request-Timestamp header", "error", "timestamp_header_missing")
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Missing X-HubSpot-Request-Timestamp header"})
		return
	}

	h.logger.Info(context.Background(), "received HubSpot webhook",
		"signature_length", len(signature),
		"timestamp", timestamp,
		"tenant_id", tenantID,
		"environment_id", environmentID)

	ctx, err := h.webhookContext(c, types.SecretProviderHubSpot)
	if err != nil {
		h.rejectWebhookContext(c, err)
		return
	}

	// Get HubSpot integration
	hubspotIntegration, err := h.integrationFactory.GetHubSpotIntegration(ctx)
	if err != nil {
		h.rejectWebhookConnection(c, types.SecretProviderHubSpot, err)
		return
	}

	// Get HubSpot configuration
	hubspotConfig, err := hubspotIntegration.Client.GetHubSpotConfig(ctx)
	if err != nil {
		h.rejectWebhookConnection(c, types.SecretProviderHubSpot, err)
		return
	}

	// Verify webhook secret is configured
	if hubspotConfig.ClientSecret == "" {
		h.logger.Error(ctx, "HubSpot webhook rejected: client secret is not configured on the connection",
			"error", "client_secret_not_configured",
			"tenant_id", tenantID,
			"environment_id", environmentID)
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Webhook authentication is not configured for this connection"})
		return
	}

	// Validate timestamp (reject if older than 5 minutes)
	timestampInt, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		h.logger.Error(ctx, "invalid timestamp format", "timestamp", timestamp, "error", err)
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Invalid X-HubSpot-Request-Timestamp header"})
		return
	}

	currentTime := clock.Now().UnixMilli()
	if !hubspotTimestampFresh(timestampInt, currentTime) {
		h.logger.Debug(c.Request.Context(), "timestamp outside tolerance, rejecting webhook",
			"timestamp", timestampInt,
			"current_time", currentTime,
			"age_ms", currentTime-timestampInt)
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Webhook timestamp outside tolerance"})
		return
	}

	// Construct the full URL that HubSpot called
	// When behind a proxy (like ngrok), check X-Forwarded-Proto
	var scheme string
	if proto := c.GetHeader("X-Forwarded-Proto"); proto != "" {
		scheme = proto
	} else if c.Request.TLS != nil {
		scheme = "https"
	} else {
		scheme = "http"
	}
	fullURL := scheme + "://" + c.Request.Host + c.Request.URL.String()

	h.logger.Debug(context.Background(), "verifying v3 signature",
		"method", c.Request.Method,
		"full_url", fullURL,
		"timestamp", timestamp)

	// Verify webhook signature (v3)
	signatureValid := hubspotIntegration.Client.VerifyWebhookSignatureV3(
		c.Request.Method,
		fullURL,
		body,
		timestamp,
		signature,
		hubspotConfig.ClientSecret,
	)

	if !signatureValid {
		h.logger.Error(ctx, "HubSpot webhook signature verification failed",
			"error", "invalid_signature",
			"tenant_id", tenantID,
			"environment_id", environmentID)
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Invalid webhook signature"})
		return
	}

	// Log webhook processing (without sensitive data)
	h.logger.Info(context.Background(), "processing HubSpot webhook",
		"environment_id", environmentID,
		"tenant_id", tenantID,
		"payload_length", len(body))

	// Parse webhook payload
	events, err := hubspotIntegration.WebhookHandler.ParseWebhookPayload(body)
	if err != nil {
		h.finishWebhook(c, types.SecretProviderHubSpot, ierr.WithError(err).WithHint("Invalid webhook payload").Mark(ierr.ErrValidation))
		return
	}

	// Create service dependencies for webhook handler
	serviceDeps := &interfaces.ServiceDependencies{
		CustomerService:                 h.customerService,
		PaymentService:                  h.paymentService,
		InvoiceService:                  h.invoiceService,
		PlanService:                     h.planService,
		SubscriptionService:             h.subscriptionService,
		EntityIntegrationMappingService: h.entityIntegrationMappingService,
		CheckoutSessionService:          h.checkoutSessionService,
		DB:                              h.db,
	}

	// Handle the webhook events
	err = hubspotIntegration.WebhookHandler.HandleWebhookEvent(ctx, events, environmentID, serviceDeps)
	if err == nil {
		h.logger.Info(ctx, "successfully processed HubSpot webhook",
			"environment_id", environmentID,
			"event_count", len(events))
	}
	h.finishWebhook(c, types.SecretProviderHubSpot, err, "event_count", len(events))
}

func (h *WebhookHandler) HandleRazorpayWebhook(c *gin.Context) {
	tenantID := c.Param("tenant_id")
	environmentID := c.Param("environment_id")

	if tenantID == "" || environmentID == "" {
		h.logger.Info(c.Request.Context(), "missing tenant_id or environment_id in webhook URL",
			"tenant_id", tenantID,
			"environment_id", environmentID)
		c.JSON(http.StatusBadRequest, gin.H{"error": "tenant_id and environment_id are required"})
		return
	}

	// Read the raw request body
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to read request body", "error", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": "Failed to read request body"})
		return
	}

	// Get Razorpay signature from headers
	signature := c.GetHeader("X-Razorpay-Signature")

	// Log all headers for debugging (only in case of missing signature)
	if signature == "" {
		h.logger.Info(context.Background(), "missing X-Razorpay-Signature header - webhook test ping or signature not configured",
			"tenant_id", tenantID,
			"environment_id", environmentID,
			"has_body", len(body) > 0,
			"content_type", c.GetHeader("Content-Type"))
		// Unsigned requests are Razorpay test pings, so they are acknowledged.
		c.JSON(http.StatusOK, gin.H{"message": "Webhook received"})
		return
	}

	// Get Razorpay event ID for idempotency
	// As per Razorpay docs: "The value for this header is unique per event"
	eventID := c.GetHeader("x-razorpay-event-id")

	var event razorpaywebhook.RazorpayWebhookEvent
	if err := json.Unmarshal(body, &event); err != nil {
		h.finishWebhook(c, types.SecretProviderRazorpay, ierr.WithError(err).WithHint("Invalid webhook payload").Mark(ierr.ErrValidation))
		return
	}

	if !razorpaywebhook.IsHandledEvent(event.Event) {
		h.logger.Info(context.Background(), "skipping unhandled Razorpay webhook event",
			"tenant_id", tenantID,
			"environment_id", environmentID,
			"event_type", event.Event)
		h.finishWebhook(c, types.SecretProviderRazorpay, nil)
		return
	}

	ctx, err := h.webhookContext(c, types.SecretProviderRazorpay)
	if err != nil {
		h.rejectWebhookContext(c, err)
		return
	}

	// Get Razorpay integration
	razorpayIntegration, err := h.integrationFactory.GetRazorpayIntegration(ctx)
	if err != nil {
		h.rejectWebhookConnection(c, types.SecretProviderRazorpay, err)
		return
	}

	// The verifier reports a missing connection as an internal error, so check it first.
	if _, err := razorpayIntegration.Client.GetConnection(ctx); err != nil {
		h.rejectWebhookConnection(c, types.SecretProviderRazorpay, err)
		return
	}

	err = razorpayIntegration.Client.VerifyWebhookSignature(ctx, body, signature)
	if err != nil {
		h.logger.Error(ctx, "failed to verify Razorpay webhook signature",
			"error", err,
			"tenant_id", tenantID,
			"environment_id", environmentID)
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Invalid webhook signature"})
		return
	}

	// Log webhook processing (without sensitive data)
	h.logger.Info(context.Background(), "processing Razorpay webhook",
		"environment_id", environmentID,
		"tenant_id", tenantID,
		"event_id", eventID,
		"payload_length", len(body))

	// Create service dependencies for webhook handler
	serviceDeps := &razorpaywebhook.ServiceDependencies{
		CustomerService:                 h.customerService,
		PaymentService:                  h.paymentService,
		InvoiceService:                  h.invoiceService,
		PlanService:                     h.planService,
		SubscriptionService:             h.subscriptionService,
		EntityIntegrationMappingService: h.entityIntegrationMappingService,
		CheckoutSessionService:          h.checkoutSessionService,
		RefundService:                   h.refundService,
		WebhookPublisher:                h.webhookPublisher,
		DB:                              h.db,
	}

	// Handle the webhook event
	err = razorpayIntegration.WebhookHandler.HandleWebhookEvent(ctx, &event, environmentID, serviceDeps)
	if err == nil {
		h.logger.Info(ctx, "successfully processed Razorpay webhook",
			"environment_id", environmentID,
			"event_id", eventID,
			"event_type", event.Event)
	}
	h.finishWebhook(c, types.SecretProviderRazorpay, err, "event_id", eventID, "event_type", event.Event)
}

func (h *WebhookHandler) HandleChargebeeWebhook(c *gin.Context) {
	tenantID := c.Param("tenant_id")
	environmentID := c.Param("environment_id")

	if tenantID == "" || environmentID == "" {
		h.logger.Info(c.Request.Context(), "missing tenant_id or environment_id in webhook URL",
			"tenant_id", tenantID,
			"environment_id", environmentID)
		c.JSON(http.StatusBadRequest, gin.H{"error": "tenant_id and environment_id are required"})
		return
	}

	// Read the raw request body
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to read request body", "error", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": "Failed to read request body"})
		return
	}

	ctx, err := h.webhookContext(c, types.SecretProviderChargebee)
	if err != nil {
		h.rejectWebhookContext(c, err)
		return
	}

	// Get Chargebee integration
	chargebeeIntegration, err := h.integrationFactory.GetChargebeeIntegration(ctx)
	if err != nil {
		h.rejectWebhookConnection(c, types.SecretProviderChargebee, err)
		return
	}

	// Verify Basic Authentication (Chargebee v2 security - OPTIONAL)
	// Only verify if credentials are configured in connection settings
	username, password, hasAuth := c.Request.BasicAuth()

	// Get connection to check if webhook auth is configured
	conn, err := chargebeeIntegration.Client.GetConnection(ctx)
	if err != nil {
		h.rejectWebhookConnection(c, types.SecretProviderChargebee, err)
		return
	}

	// Check if webhook auth is configured in FlexPrice
	hasWebhookAuthConfigured := conn.EncryptedSecretData.Chargebee != nil &&
		conn.EncryptedSecretData.Chargebee.WebhookUsername != "" &&
		conn.EncryptedSecretData.Chargebee.WebhookPassword != ""

	rejectUnauthorized := func(message string) {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
			"error": message,
		})
	}

	// Case 1: Auth configured in FlexPrice but webhook request has no auth
	if hasWebhookAuthConfigured && !hasAuth {
		h.logger.Error(ctx, "webhook auth is configured but request has no Basic Auth credentials",
			"error", "webhook_basic_auth_header_missing",
			"remote_addr", c.ClientIP(),
			"tenant_id", tenantID,
			"environment_id", environmentID)
		rejectUnauthorized("Basic Auth credentials are required for this webhook")
		return
	}

	// Case 2: Auth NOT configured in FlexPrice but webhook request has auth
	if !hasWebhookAuthConfigured && hasAuth {
		h.logger.Info(ctx, "webhook request has Basic Auth but no credentials configured in FlexPrice",
			"remote_addr", c.ClientIP(),
			"tenant_id", tenantID,
			"environment_id", environmentID,
			"note", "Configure webhook_username and webhook_password in connection settings")
		rejectUnauthorized("Webhook Basic Auth is not configured for this connection")
		return
	} else if hasWebhookAuthConfigured && hasAuth {
		// Case 3: Both sides have auth - verify it
		err = chargebeeIntegration.Client.VerifyWebhookBasicAuth(ctx, username, password)
		if err != nil {
			h.logger.Error(ctx, "Chargebee webhook basic auth verification failed",
				"error", err,
				"remote_addr", c.ClientIP(),
				"tenant_id", tenantID,
				"environment_id", environmentID)
			rejectUnauthorized("Invalid webhook authentication")
			return
		}
		h.logger.Debug(ctx, "Chargebee webhook basic auth verified",
			"remote_addr", c.ClientIP())
	} else {
		// Case 4: Neither side has auth - reject. Chargebee v2 has no signature
		// scheme, so Basic Auth is the only supported webhook authentication.
		// Accepting unauthenticated requests would let anyone who knows a
		// Chargebee invoice ID forge payment_succeeded events for that tenant.
		h.logger.Error(ctx, "Chargebee webhook rejected: Basic Auth is not configured on the connection",
			"error", "webhook_basic_auth_not_configured",
			"remote_addr", c.ClientIP(),
			"tenant_id", tenantID,
			"environment_id", environmentID,
			"note", "Configure webhook_username and webhook_password in the Chargebee connection and enable Basic Auth in the Chargebee webhook settings")
		rejectUnauthorized("Webhook Basic Auth is not configured for this connection")
		return
	}

	// Parse webhook event
	var event chargebeewebhook.ChargebeeWebhookEvent
	if err := json.Unmarshal(body, &event); err != nil {
		h.finishWebhook(c, types.SecretProviderChargebee, ierr.WithError(err).WithHint("Invalid webhook payload").Mark(ierr.ErrValidation))
		return
	}

	// Log webhook processing (without sensitive data)
	h.logger.Info(context.Background(), "processing Chargebee webhook",
		"environment_id", environmentID,
		"event_id", event.ID,
		"event_type", event.EventType,
		"occurred_at", event.OccurredAt)

	// Create service dependencies for webhook handler
	serviceDeps := &chargebeewebhook.ServiceDependencies{
		CustomerService:                 h.customerService,
		PaymentService:                  h.paymentService,
		InvoiceService:                  h.invoiceService,
		PlanService:                     h.planService,
		SubscriptionService:             h.subscriptionService,
		EntityIntegrationMappingService: h.entityIntegrationMappingService,
		CheckoutSessionService:          h.checkoutSessionService,
		RefundService:                   h.refundService,
		DB:                              h.db,
	}

	// Handle the event
	err = chargebeeIntegration.WebhookHandler.HandleWebhookEvent(ctx, &event, environmentID, serviceDeps)
	if err == nil {
		h.logger.Info(ctx, "successfully processed Chargebee webhook",
			"environment_id", environmentID,
			"event_id", event.ID,
			"event_type", event.EventType)
	}
	h.finishWebhook(c, types.SecretProviderChargebee, err, "event_id", event.ID, "event_type", event.EventType)
}

func (h *WebhookHandler) HandleQuickBooksWebhook(c *gin.Context) {
	tenantID := c.Param("tenant_id")
	environmentID := c.Param("environment_id")

	if tenantID == "" || environmentID == "" {
		h.logger.Info(c.Request.Context(), "missing tenant_id or environment_id in webhook URL",
			"tenant_id", tenantID,
			"environment_id", environmentID)
		c.JSON(http.StatusBadRequest, gin.H{"error": "tenant_id and environment_id are required"})
		return
	}

	// Read the raw request body
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to read request body", "error", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": "Failed to read request body"})
		return
	}

	signature := c.GetHeader("intuit-signature")
	if signature == "" {
		h.logger.Error(c.Request.Context(), "quickbooks webhook rejected",
			"error", "missing intuit-signature header",
			"operation", "quickbooks_webhook_verify",
			"tenant_id", tenantID,
			"environment_id", environmentID)
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Missing intuit-signature header"})
		return
	}

	h.logger.Debug(context.Background(), "received QuickBooks webhook",
		"tenant_id", tenantID,
		"environment_id", environmentID,
		"body_length", len(body))

	ctx, err := h.webhookContext(c, types.SecretProviderQuickBooks)
	if err != nil {
		h.rejectWebhookContext(c, err)
		return
	}

	// Get QuickBooks integration
	qbIntegration, err := h.integrationFactory.GetQuickBooksIntegration(ctx)
	if err != nil {
		h.rejectWebhookConnection(c, types.SecretProviderQuickBooks, err)
		return
	}

	err = qbIntegration.WebhookHandler.VerifyWebhookSignature(ctx, body, signature)
	if err != nil {
		h.logger.Error(ctx, "failed to verify QuickBooks webhook signature",
			"tenant_id", tenantID,
			"error", err,
			"environment_id", environmentID)
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Invalid webhook signature"})
		return
	}

	// Create service dependencies for webhook handler
	serviceDeps := &quickbookswebhook.ServiceDependencies{
		DB:             h.db,
		PaymentService: h.paymentService,
		InvoiceService: h.invoiceService,
	}

	// Handle the webhook event
	err = qbIntegration.WebhookHandler.HandleWebhook(ctx, body, serviceDeps)
	if err == nil {
		h.logger.Info(ctx, "successfully processed QuickBooks webhook",
			"tenant_id", tenantID,
			"environment_id", environmentID)
	}
	h.finishWebhook(c, types.SecretProviderQuickBooks, err)
}

// allValidationErrors reports whether every joined leaf is a validation error.
func allValidationErrors(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, e := range joined.Unwrap() {
			if !allValidationErrors(e) {
				return false
			}
		}
		return true
	}
	return ierr.IsValidation(err)
}

// webhookRetryable reports whether a redelivery could succeed: false only when every joined leaf
// is a validation, invalid-operation, already-exists or permission error. Not found counts as
// retryable because a webhook can outrun the commit that creates the row it names.
func webhookRetryable(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, e := range joined.Unwrap() {
			if webhookRetryable(e) {
				return true
			}
		}
		return false
	}
	terminal := ierr.IsValidation(err) || ierr.IsInvalidOperation(err) ||
		ierr.IsAlreadyExists(err) || ierr.IsPermissionDenied(err)
	return !terminal
}

func (h *WebhookHandler) HandleNomodWebhook(c *gin.Context) {
	tenantID := c.Param("tenant_id")
	environmentID := c.Param("environment_id")

	if tenantID == "" || environmentID == "" {
		h.logger.Info(c.Request.Context(), "missing tenant_id or environment_id in webhook URL",
			"tenant_id", tenantID,
			"environment_id", environmentID)
		c.JSON(http.StatusOK, gin.H{
			"message": "Webhook received",
		})
		return
	}

	// Read the raw request body
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to read request body", "error", err)
		c.JSON(http.StatusOK, gin.H{
			"message": "Webhook received",
		})
		return
	}

	// Get X-API-KEY from headers for authentication
	providedAPIKey := c.GetHeader("X-API-KEY")

	ctx, err := h.webhookContext(c, types.SecretProviderNomod)
	if err != nil {
		h.rejectWebhookContext(c, err)
		return
	}

	// Get Nomod integration
	nomodIntegration, err := h.integrationFactory.GetNomodIntegration(ctx)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to get Nomod integration", "error", err)
		c.JSON(http.StatusOK, gin.H{
			"message": "Webhook received",
		})
		return
	}

	// Get connection to check if webhook secret is configured
	conn, err := nomodIntegration.Client.GetConnection(ctx)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to get Nomod connection", "error", err)
		c.JSON(http.StatusOK, gin.H{
			"message": "Webhook received",
		})
		return
	}

	// Check if webhook secret is configured
	hasWebhookSecretConfigured := conn.EncryptedSecretData.Nomod != nil &&
		conn.EncryptedSecretData.Nomod.WebhookSecret != ""

	hasAPIKey := providedAPIKey != ""

	// Verify webhook authentication if webhook secret is configured
	if hasWebhookSecretConfigured {
		if !hasAPIKey {
			h.logger.Info(c.Request.Context(), "webhook secret configured but X-API-KEY header not provided",
				"remote_addr", c.ClientIP(),
				"tenant_id", tenantID,
				"environment_id", environmentID)
			c.JSON(http.StatusUnauthorized, gin.H{
				"error": "X-API-KEY header required for webhook authentication",
			})
			return
		}

		// Verify the API key
		err = nomodIntegration.Client.VerifyWebhookAuth(ctx, providedAPIKey)
		if err != nil {
			h.logger.Error(c.Request.Context(), "Nomod webhook authentication failed",
				"error", err,
				"remote_addr", c.ClientIP())
			c.JSON(http.StatusUnauthorized, gin.H{
				"error": "Invalid webhook authentication",
			})
			return
		}
		h.logger.Debug(c.Request.Context(), "Nomod webhook authentication successful",
			"remote_addr", c.ClientIP())
	} else {
		// No webhook secret configured - reject. This route is unauthenticated by
		// design and takes the tenant and environment from the URL, so a request
		// that cannot be verified against a configured secret must not be treated
		// as coming from the provider, since it drives invoice payment state.
		h.logger.Error(c.Request.Context(), "Nomod webhook rejected: webhook secret is not configured on the connection",
			"error", "webhook_secret_not_configured",
			"remote_addr", c.ClientIP(),
			"tenant_id", tenantID,
			"environment_id", environmentID,
			"note", "Configure webhook_secret in the Nomod connection settings")
		c.JSON(http.StatusUnauthorized, gin.H{
			"error": "Webhook authentication is not configured for this connection",
		})
		return
	}

	// Log webhook processing (without sensitive data)
	h.logger.Info(c.Request.Context(), "processing Nomod webhook",
		"environment_id", environmentID,
		"tenant_id", tenantID)

	// Parse webhook payload
	var payload nomodwebhook.NomodWebhookPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		h.logger.Error(c.Request.Context(), "failed to parse Nomod webhook payload", "error", err)
		return
	}

	h.logger.Info(c.Request.Context(), "parsed Nomod webhook payload",
		"charge_id", payload.ID,
		"has_invoice_id", payload.InvoiceID != nil,
		"has_payment_link_id", payload.PaymentLinkID != nil)

	// Create service dependencies for webhook handler
	serviceDeps := &nomodwebhook.ServiceDependencies{
		CustomerService:        h.customerService,
		PaymentService:         h.paymentService,
		InvoiceService:         h.invoiceService,
		PlanService:            h.planService,
		CheckoutSessionService: h.checkoutSessionService,
	}

	// Handle the event
	err = nomodIntegration.WebhookHandler.HandleWebhookEvent(ctx, &payload, serviceDeps)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to handle Nomod webhook event",
			"error", err,
			"charge_id", payload.ID,
			"environment_id", environmentID)
		c.JSON(http.StatusOK, gin.H{
			"message": "Webhook received",
		})
		return
	}

	h.logger.Info(c.Request.Context(), "successfully processed Nomod webhook",
		"charge_id", payload.ID,
		"environment_id", environmentID)

	c.JSON(http.StatusOK, gin.H{
		"message": "Webhook processed successfully",
	})
}

func (h *WebhookHandler) HandleMoyasarWebhook(c *gin.Context) {
	tenantID := c.Param("tenant_id")
	environmentID := c.Param("environment_id")

	if tenantID == "" || environmentID == "" {
		h.logger.Info(c.Request.Context(), "missing tenant_id or environment_id in webhook URL",
			"tenant_id", tenantID,
			"environment_id", environmentID)
		c.JSON(http.StatusBadRequest, gin.H{"error": "tenant_id and environment_id are required"})
		return
	}

	// Read the raw request body
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to read request body", "error", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": "Failed to read request body"})
		return
	}

	ctx, err := h.webhookContext(c, types.SecretProviderMoyasar)
	if err != nil {
		h.rejectWebhookContext(c, err)
		return
	}

	// Parse webhook payload first to get the secret_token
	var event moyasarwebhook.MoyasarWebhookEvent
	err = json.Unmarshal(body, &event)
	if err != nil {
		h.finishWebhook(c, types.SecretProviderMoyasar, ierr.WithError(err).WithHint("Invalid webhook payload").Mark(ierr.ErrValidation))
		return
	}

	// Get Moyasar integration
	moyasarIntegration, err := h.integrationFactory.GetMoyasarIntegration(ctx)
	if err != nil {
		h.rejectWebhookConnection(c, types.SecretProviderMoyasar, err)
		return
	}

	// Get connection to check if webhook secret is configured
	conn, err := moyasarIntegration.Client.GetConnection(ctx)
	if err != nil {
		h.rejectWebhookConnection(c, types.SecretProviderMoyasar, err)
		return
	}

	// Check if webhook secret is configured in FlexPrice
	hasWebhookSecretConfigured := conn.EncryptedSecretData.Moyasar != nil &&
		conn.EncryptedSecretData.Moyasar.WebhookSecret != ""

	// Verify webhook secret_token from payload if configured
	// According to Moyasar docs, the secret is sent in the payload as "secret_token", not as HTTP header
	if hasWebhookSecretConfigured {
		// Webhook secret is configured - verification is REQUIRED
		if event.SecretToken == "" {
			h.logger.Info(context.Background(), "Moyasar webhook secret configured but secret_token missing in payload - rejecting request",
				"tenant_id", tenantID,
				"environment_id", environmentID,
				"event_id", event.ID,
				"note", "Moyasar must send shared_secret as secret_token in webhook payload when configured")
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Missing secret_token in webhook payload"})
			return
		}

		// Get the decrypted Moyasar config to access the webhook secret
		moyasarConfig, err := moyasarIntegration.Client.GetDecryptedMoyasarConfig(conn)
		if err != nil {
			h.rejectWebhookConnection(c, types.SecretProviderMoyasar, err)
			return
		}

		// Verify the secret_token matches our configured (decrypted) webhook_secret.
		// Constant-time compare so response timing cannot be used to recover the secret.
		if subtle.ConstantTimeCompare([]byte(event.SecretToken), []byte(moyasarConfig.WebhookSecret)) != 1 {
			h.logger.Info(context.Background(), "Moyasar webhook secret_token verification failed - rejecting request",
				"tenant_id", tenantID,
				"environment_id", environmentID,
				"event_id", event.ID,
				"note", "secret_token in payload does not match configured webhook_secret")
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Invalid webhook secret_token"})
			return
		}

		h.logger.Info(context.Background(), "Moyasar webhook secret_token verified successfully",
			"tenant_id", tenantID,
			"environment_id", environmentID,
			"event_id", event.ID)
	} else {
		// No webhook secret configured - reject. This route is unauthenticated by
		// design and takes the tenant and environment from the URL, so a request
		// that cannot be verified against a configured secret must not be treated
		// as coming from the provider, since it drives invoice payment state.
		h.logger.Error(c.Request.Context(), "Moyasar webhook rejected: webhook secret is not configured on the connection",
			"error", "webhook_secret_not_configured",
			"tenant_id", tenantID,
			"environment_id", environmentID,
			"event_id", event.ID,
			"note", "Configure webhook_secret in the Moyasar connection settings")
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
			"error": "Webhook authentication is not configured for this connection",
		})
		return
	}

	// Log webhook processing (without sensitive data)
	h.logger.Info(context.Background(), "processing Moyasar webhook",
		"environment_id", environmentID,
		"tenant_id", tenantID,
		"event_type", event.Type,
		"event_id", event.ID,
		"payload_length", len(body))

	// Create service dependencies for webhook handler
	serviceDeps := &moyasarwebhook.ServiceDependencies{
		CustomerService:                 h.customerService,
		PaymentService:                  h.paymentService,
		InvoiceService:                  h.invoiceService,
		PlanService:                     h.planService,
		SubscriptionService:             h.subscriptionService,
		EntityIntegrationMappingService: h.entityIntegrationMappingService,
		CheckoutSessionService:          h.checkoutSessionService,
		DB:                              h.db,
	}

	// Handle the webhook event
	err = moyasarIntegration.WebhookHandler.HandleWebhookEvent(ctx, &event, environmentID, serviceDeps)
	if err == nil {
		h.logger.Info(ctx, "successfully processed Moyasar webhook",
			"environment_id", environmentID,
			"event_type", event.Type)
	}
	h.finishWebhook(c, types.SecretProviderMoyasar, err, "event_id", event.ID, "event_type", event.Type)
}

// HandleZohoBooksWebhook handles POST /v1/webhooks/zoho_books/:tenant_id/:environment_id
func (h *WebhookHandler) HandleZohoBooksWebhook(c *gin.Context) {
	tenantID := c.Param("tenant_id")
	environmentID := c.Param("environment_id")
	if tenantID == "" || environmentID == "" {
		h.logger.Info(c.Request.Context(), "missing tenant_id or environment_id in Zoho webhook URL",
			"tenant_id", tenantID,
			"environment_id", environmentID)
		c.JSON(http.StatusBadRequest, gin.H{
			"error": "tenant_id and environment_id are required",
		})
		return
	}

	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to read Zoho webhook body", "error", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": "failed to read request body"})
		return
	}

	ctx, err := h.webhookContext(c, types.SecretProviderZohoBooks)
	if err != nil {
		h.rejectWebhookContext(c, err)
		return
	}

	zohoIntegration, err := h.integrationFactory.GetZohoBooksIntegration(ctx)
	if err != nil || zohoIntegration == nil {
		h.logger.Error(c.Request.Context(), "Zoho Books integration not available for webhook",
			"error", err,
			"tenant_id", tenantID,
			"environment_id", environmentID)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Zoho Books is not configured for this environment"})
		return
	}

	conn, webhookSecretPlain, err := zohoIntegration.Client.GetZohoBooksWebhookConfig(ctx)
	if err != nil || conn == nil {
		h.logger.Error(c.Request.Context(), "Zoho Books webhook config unavailable",
			"error", err,
			"tenant_id", tenantID,
			"environment_id", environmentID)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Zoho Books is not configured for this environment"})
		return
	}

	sig := c.GetHeader(zohowebhook.SignatureHeaderName())
	zh := zohowebhook.NewHandler(h.logger)
	deps := &zohowebhook.ServiceDeps{
		PaymentService:                  h.paymentService,
		InvoiceService:                  h.invoiceService,
		CustomerService:                 h.customerService,
		EntityIntegrationMappingService: h.entityIntegrationMappingService,
	}

	err = zh.Handle(ctx, conn, c.Request.URL, body, sig, webhookSecretPlain, deps)
	if err != nil {
		if errors.Is(err, zohowebhook.ErrInvalidWebhookSignature) ||
			errors.Is(err, zohowebhook.ErrWebhookSecretNotConfigured) {
			if errors.Is(err, zohowebhook.ErrWebhookSecretNotConfigured) {
				h.logger.Error(c.Request.Context(), "Zoho webhook secret not configured",
					"error", err,
					"tenant_id", tenantID,
					"environment_id", environmentID)
				c.JSON(http.StatusUnauthorized, gin.H{"error": "Webhook secret is not configured"})
				return
			}
			h.logger.Error(c.Request.Context(), "Zoho webhook signature verification failed",
				"tenant_id", tenantID,
				"error", err,
				"environment_id", environmentID)
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid webhook signature"})
			return
		}
		h.logger.Error(c.Request.Context(), "Zoho webhook processing failed",
			"error", err,
			"tenant_id", tenantID,
			"environment_id", environmentID)
		c.JSON(http.StatusOK, gin.H{"message": "Webhook received"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "Webhook processed successfully"})
}

// paddleWebhookPayload is a minimal struct to extract the event type from a Paddle webhook.
// Paddle sends the outer envelope in snake_case ("event_type") — matches the SDK's paddlenotification.Notification.
type paddleWebhookPayload struct {
	EventType string `json:"event_type"`
}

func (h *WebhookHandler) HandlePaddleWebhook(c *gin.Context) {
	tenantID := c.Param("tenant_id")
	environmentID := c.Param("environment_id")

	if tenantID == "" || environmentID == "" {
		h.logger.Info(c.Request.Context(), "missing tenant_id or environment_id in webhook URL",
			"tenant_id", tenantID,
			"environment_id", environmentID)
		c.JSON(http.StatusBadRequest, gin.H{"error": "tenant_id and environment_id are required"})
		return
	}

	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to read request body", "error", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": "Failed to read request body"})
		return
	}

	ctx, err := h.webhookContext(c, types.SecretProviderPaddle)
	if err != nil {
		h.rejectWebhookContext(c, err)
		return
	}

	paddleIntegration, err := h.integrationFactory.GetPaddleIntegration(ctx)
	if err != nil {
		h.rejectWebhookConnection(c, types.SecretProviderPaddle, err)
		return
	}

	signature := c.GetHeader("Paddle-Signature")
	if err := paddleIntegration.Client.VerifyWebhookSignature(ctx, body, signature); err != nil {
		h.logger.Error(ctx, "Paddle webhook signature verification failed",
			"error", err,
			"tenant_id", tenantID,
			"environment_id", environmentID)
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Invalid webhook signature"})
		return
	}

	// Parse event_type from payload
	var payload paddleWebhookPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		h.finishWebhook(c, types.SecretProviderPaddle, ierr.WithError(err).WithHint("Invalid webhook payload").Mark(ierr.ErrValidation))
		return
	}

	h.logger.Info(context.Background(), "processing Paddle webhook", "event_type", payload.EventType)

	serviceDeps := &paddlewebhook.ServiceDependencies{
		CustomerService:                 h.customerService,
		PaymentService:                  h.paymentService,
		InvoiceService:                  h.invoiceService,
		PlanService:                     h.planService,
		SubscriptionService:             h.subscriptionService,
		EntityIntegrationMappingService: h.entityIntegrationMappingService,
		DB:                              h.db,
	}

	err = paddleIntegration.WebhookHandler.HandleWebhookEvent(ctx, payload.EventType, body, environmentID, serviceDeps)
	h.finishWebhook(c, types.SecretProviderPaddle, err, "event_type", payload.EventType)
}
func (h *WebhookHandler) HandleWhopWebhook(c *gin.Context) {
	tenantID := c.Param("tenant_id")
	environmentID := c.Param("environment_id")
	if tenantID == "" || environmentID == "" {
		h.logger.Info(c.Request.Context(), "missing tenant_id or environment_id in webhook URL",
			"tenant_id", tenantID,
			"environment_id", environmentID)
		c.JSON(http.StatusBadRequest, gin.H{"error": "tenant_id and environment_id are required"})
		return
	}

	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to read request body", "error", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": "Failed to read request body"})
		return
	}

	ctx, err := h.webhookContext(c, types.SecretProviderWhop)
	if err != nil {
		h.rejectWebhookContext(c, err)
		return
	}

	whopIntegration, err := h.integrationFactory.GetWhopIntegration(ctx)
	if err != nil {
		h.rejectWebhookConnection(c, types.SecretProviderWhop, err)
		return
	}

	// Get connection to check if webhook secret is configured
	conn, err := whopIntegration.Client.GetConnection(ctx)
	if err != nil {
		h.rejectWebhookConnection(c, types.SecretProviderWhop, err)
		return
	}

	// Check if webhook secret is configured in FlexPrice
	hasWebhookSecretConfigured := conn.EncryptedSecretData.Whop != nil &&
		conn.EncryptedSecretData.Whop.WebhookSecret != ""

	// Verify the signature on the raw body if configured (same optional-secret
	// pattern as Moyasar), before the payload is parsed, so a forged/malformed
	// payload is never unmarshaled ahead of authentication.
	if hasWebhookSecretConfigured {
		webhookID := c.GetHeader("webhook-id")
		timestamp := c.GetHeader("webhook-timestamp")
		signature := c.GetHeader("webhook-signature")
		if webhookID == "" || timestamp == "" || signature == "" {
			h.logger.Error(ctx, "Whop webhook rejected: signature headers missing",
				"error", "signature_headers_missing",
				"tenant_id", tenantID,
				"environment_id", environmentID)
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
				"error": "Webhook signature headers are missing",
			})
			return
		}

		if err := whopIntegration.Client.VerifyWebhookSignature(ctx, body, webhookID, timestamp, signature); err != nil {
			h.logger.Error(ctx, "Whop webhook rejected: signature verification failed",
				"error", err,
				"tenant_id", tenantID,
				"environment_id", environmentID,
				"note", "signature does not match configured webhook_secret")
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
				"error": "Webhook signature verification failed",
			})
			return
		}

		h.logger.Info(ctx, "Whop webhook signature verified successfully",
			"tenant_id", tenantID,
			"environment_id", environmentID)
	} else {
		// No webhook secret configured - reject. This route is unauthenticated by
		// design and takes the tenant and environment from the URL, so a request
		// that cannot be verified against a configured secret must not be treated
		// as coming from the provider, since it drives invoice payment state.
		h.logger.Error(ctx, "Whop webhook rejected: webhook secret is not configured on the connection",
			"error", "webhook_secret_not_configured",
			"tenant_id", tenantID,
			"environment_id", environmentID,
			"note", "Configure webhook_secret in the Whop connection settings")
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
			"error": "Webhook authentication is not configured for this connection",
		})
		return
	}

	var event whopwebhook.WhopWebhookEvent
	if err := json.Unmarshal(body, &event); err != nil {
		h.finishWebhook(c, types.SecretProviderWhop, ierr.WithError(err).WithHint("Invalid webhook payload").Mark(ierr.ErrValidation))
		return
	}

	h.logger.Info(ctx, "received Whop webhook",
		"type", event.Type,
		"tenant_id", tenantID,
		"environment_id", environmentID)

	serviceDeps := &whopwebhook.ServiceDependencies{
		CustomerService:                 h.customerService,
		PaymentService:                  h.paymentService,
		InvoiceService:                  h.invoiceService,
		PlanService:                     h.planService,
		SubscriptionService:             h.subscriptionService,
		EntityIntegrationMappingService: h.entityIntegrationMappingService,
		DB:                              h.db,
	}

	err = whopIntegration.WebhookHandler.HandleWebhookEvent(ctx, &event, serviceDeps)
	h.finishWebhook(c, types.SecretProviderWhop, err, "event_type", event.Type)
}

// HandleEmailWebhook receives delivery events from the email provider. One URL serves every
// tenant: the tenant comes from the signed event, and request bodies are never stored.
func (h *WebhookHandler) HandleEmailWebhook(c *gin.Context) {
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.Error(ierr.WithError(err).WithHint("Failed to read request body").Mark(ierr.ErrValidation))
		return
	}

	provider := types.EmailProvider(c.Param("provider"))
	if err := h.emailNotificationService.HandleDeliveryWebhook(c.Request.Context(), provider, body, c.Request.Header); err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "Webhook processed successfully"})
}
