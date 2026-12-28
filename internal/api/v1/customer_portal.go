package v1

import (
	"net/http"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
)

// CustomerPortalHandler handles customer portal API requests
type CustomerPortalHandler struct {
	portalService service.CustomerPortalService
	log           *logger.Logger
}

// NewCustomerPortalHandler creates a new customer portal handler
func NewCustomerPortalHandler(
	portalService service.CustomerPortalService,
	log *logger.Logger,
) *CustomerPortalHandler {
	return &CustomerPortalHandler{
		portalService: portalService,
		log:           log,
	}
}

// @Summary Create customer portal session
// @ID createCustomerPortalSession
// @Description Use when sending a customer to their self-serve billing portal (invoices, usage, payment methods). Returns a short-lived URL and token scoped to that customer.
// @Tags Customers
// @x-scope "write"
// @Produce json
// @Security ApiKeyAuth
// @Param external_id path string true "Customer external ID"
// @Success 200 {object} dto.PortalSessionResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Customer not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /customers/portal/{external_id} [get]
func (h *CustomerPortalHandler) CreateSession(c *gin.Context) {
	externalID := c.Param("external_id")
	if externalID == "" {
		c.Error(ierr.NewError("external_id is required").Mark(ierr.ErrValidation))
		return
	}
	response, err := h.portalService.CreatePortalSession(c.Request.Context(), externalID)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, response)
}

func (h *CustomerPortalHandler) GetCustomer(c *gin.Context) {
	response, err := h.portalService.GetCustomer(c.Request.Context())
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, response)
}

func (h *CustomerPortalHandler) UpdateCustomer(c *gin.Context) {
	var req dto.PortalUpdateCustomerRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).Mark(ierr.ErrValidation))
		return
	}

	response, err := h.portalService.UpdateCustomer(c.Request.Context(), req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, response)
}

func (h *CustomerPortalHandler) GetUsageSummary(c *gin.Context) {
	var req dto.GetCustomerUsageSummaryRequest
	if err := c.ShouldBindQuery(&req); err != nil {
		c.Error(ierr.WithError(err).Mark(ierr.ErrValidation))
		return
	}

	response, err := h.portalService.GetUsageSummary(c.Request.Context(), req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, response)
}

func (h *CustomerPortalHandler) GetSubscriptions(c *gin.Context) {
	var req dto.PortalPaginatedRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).Mark(ierr.ErrValidation))
		return
	}

	response, err := h.portalService.GetSubscriptions(c.Request.Context(), req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, response)
}

func (h *CustomerPortalHandler) GetInvoices(c *gin.Context) {
	var req dto.PortalPaginatedRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).Mark(ierr.ErrValidation))
		return
	}

	response, err := h.portalService.GetInvoices(c.Request.Context(), req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, response)
}

func (h *CustomerPortalHandler) GetInvoice(c *gin.Context) {
	invoiceID := c.Param("id")
	if invoiceID == "" {
		c.Error(ierr.NewError("invoice_id is required").Mark(ierr.ErrValidation))
		return
	}

	response, err := h.portalService.GetInvoice(c.Request.Context(), invoiceID)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, response)
}

func (h *CustomerPortalHandler) GetSubscription(c *gin.Context) {
	subscriptionID := c.Param("id")
	if subscriptionID == "" {
		c.Error(ierr.NewError("subscription_id is required").Mark(ierr.ErrValidation))
		return
	}

	response, err := h.portalService.GetSubscription(c.Request.Context(), subscriptionID)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, response)
}

func (h *CustomerPortalHandler) GetWallets(c *gin.Context) {
	response, err := h.portalService.GetWallets(c.Request.Context())
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, response)
}

func (h *CustomerPortalHandler) GetWallet(c *gin.Context) {
	walletID := c.Param("id")
	if walletID == "" {
		c.Error(ierr.NewError("wallet_id is required").Mark(ierr.ErrValidation))
		return
	}

	response, err := h.portalService.GetWallet(c.Request.Context(), walletID)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, response)
}

func (h *CustomerPortalHandler) GetAnalytics(c *gin.Context) {
	var req dto.PortalAnalyticsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).Mark(ierr.ErrValidation))
		return
	}

	response, err := h.portalService.GetAnalytics(c.Request.Context(), req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, response)
}

func (h *CustomerPortalHandler) GetPropertyKeys(c *gin.Context) {
	var req dto.PortalPropertyKeysRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).Mark(ierr.ErrValidation))
		return
	}

	response, err := h.portalService.GetGroupablePropertyKeys(c.Request.Context(), req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, response)
}

func (h *CustomerPortalHandler) GetPropertyValues(c *gin.Context) {
	var req dto.PortalPropertyValuesRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).Mark(ierr.ErrValidation))
		return
	}

	response, err := h.portalService.GetPropertyValues(c.Request.Context(), req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, response)
}

func (h *CustomerPortalHandler) GetCostAnalytics(c *gin.Context) {
	var req dto.PortalCostAnalyticsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).Mark(ierr.ErrValidation))
		return
	}

	response, err := h.portalService.GetCostAnalytics(c.Request.Context(), req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, response)
}

func (h *CustomerPortalHandler) GetInvoicePDF(c *gin.Context) {
	invoiceID := c.Param("id")
	if invoiceID == "" {
		c.Error(ierr.NewError("invoice_id is required").Mark(ierr.ErrValidation))
		return
	}

	url, err := h.portalService.GetInvoicePDFUrl(c.Request.Context(), invoiceID)
	if err != nil {
		h.log.Error(c.Request.Context(), "failed to get invoice pdf url", "error", err, "invoice_id", invoiceID)
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, gin.H{"presigned_url": url})
}

func (h *CustomerPortalHandler) GetPortalConfig(c *gin.Context) {
	response, err := h.portalService.GetPortalConfig(c.Request.Context())
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, response)
}

func (h *CustomerPortalHandler) GetIntegrations(c *gin.Context) {
	resp, err := h.portalService.GetIntegrations(c.Request.Context())
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

func (h *CustomerPortalHandler) GetBranding(c *gin.Context) {
	resp, err := h.portalService.GetBranding(c.Request.Context())
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

func (h *CustomerPortalHandler) GetWalletTransactions(c *gin.Context) {
	walletID := c.Param("id")
	if walletID == "" {
		c.Error(ierr.NewError("wallet_id is required").Mark(ierr.ErrValidation))
		return
	}

	var filter types.WalletTransactionFilter
	if err := c.ShouldBindQuery(&filter); err != nil {
		h.log.Error(c.Request.Context(), "failed to bind query", "error", err)
		c.Error(ierr.WithError(err).
			WithHint("Invalid filter parameters").
			Mark(ierr.ErrValidation))
		return
	}

	if filter.GetLimit() == 0 {
		filter.Limit = lo.ToPtr(types.GetDefaultFilter().Limit)
	}

	response, err := h.portalService.GetWalletTransactions(c.Request.Context(), walletID, &filter)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, response)
}

func (h *CustomerPortalHandler) TopUpWallet(c *gin.Context) {
	walletID := c.Param("id")
	if walletID == "" {
		c.Error(ierr.NewError("wallet_id is required").Mark(ierr.ErrValidation))
		return
	}

	var req dto.PortalTopUpWalletRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("credits_to_add and idempotency_key are required").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.portalService.TopUpWallet(c.Request.Context(), walletID, &req)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

func (h *CustomerPortalHandler) UpdateAutoTopup(c *gin.Context) {
	walletID := c.Param("id")
	if walletID == "" {
		c.Error(ierr.NewError("wallet_id is required").Mark(ierr.ErrValidation))
		return
	}
	var req dto.PortalUpdateAutoTopupRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("enabled is required; threshold and amount are required when enabling, and cooldown is an object like {\"value\":1,\"unit\":\"hour\"}").
			Mark(ierr.ErrValidation))
		return
	}
	resp, err := h.portalService.UpdateAutoTopup(c.Request.Context(), walletID, &req)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

func (h *CustomerPortalHandler) PayInvoice(c *gin.Context) {
	invoiceID := c.Param("id")
	if invoiceID == "" {
		c.Error(ierr.NewError("invoice_id is required").Mark(ierr.ErrValidation))
		return
	}
	var req dto.PortalPayInvoiceRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("Check the request body; payment_provider must name a connected gateway when more than one can create payment links").
			Mark(ierr.ErrValidation))
		return
	}
	resp, err := h.portalService.PayInvoice(c.Request.Context(), invoiceID, &req)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

func (h *CustomerPortalHandler) ListPaymentMethods(c *gin.Context) {
	var req dto.ListSavedPaymentMethodsRequest
	if err := c.ShouldBindQuery(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("providers must be one or more supported payment gateways").
			Mark(ierr.ErrValidation))
		return
	}
	resp, err := h.portalService.ListPaymentMethods(c.Request.Context(), &req)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

func (h *CustomerPortalHandler) AddPaymentMethod(c *gin.Context) {
	var req dto.PortalAddPaymentMethodRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("payment_provider is required").
			Mark(ierr.ErrValidation))
		return
	}
	resp, err := h.portalService.AddPaymentMethod(c.Request.Context(), &req)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

func (h *CustomerPortalHandler) DeletePaymentMethod(c *gin.Context) {
	var req dto.PortalDeletePaymentMethodRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("payment_provider and payment_method_id are required").
			Mark(ierr.ErrValidation))
		return
	}
	resp, err := h.portalService.DeletePaymentMethod(c.Request.Context(), &req)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

func (h *CustomerPortalHandler) GetCheckoutSession(c *gin.Context) {
	sessionID := c.Param("id")
	if sessionID == "" {
		c.Error(ierr.NewError("session_id is required").Mark(ierr.ErrValidation))
		return
	}
	resp, err := h.portalService.GetCheckoutSession(c.Request.Context(), sessionID)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

func (h *CustomerPortalHandler) CancelCheckoutSession(c *gin.Context) {
	sessionID := c.Param("id")
	if sessionID == "" {
		c.Error(ierr.NewError("session_id is required").Mark(ierr.ErrValidation))
		return
	}
	resp, err := h.portalService.CancelCheckoutSession(c.Request.Context(), sessionID)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

func (h *CustomerPortalHandler) SetDefaultPaymentMethod(c *gin.Context) {
	var req dto.PortalSetDefaultPaymentMethodRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("payment_provider and payment_method_id are required").
			Mark(ierr.ErrValidation))
		return
	}
	resp, err := h.portalService.SetDefaultPaymentMethod(c.Request.Context(), &req)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// @Summary List customer portal plan options
// @ID listCustomerPortalPlanOptions
// @Description List available plans and any scheduled plan change for the session customer's subscription.
// @Tags Customer Portal
// @Produce json
// @Param X-Session-Token header string true "Customer portal session token"
// @Param id path string true "Subscription ID"
// @Success 200 {object} dto.PortalPlanOptionsResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 401 {object} map[string]string "Invalid or expired session token"
// @Failure 403 {object} ierr.ErrorResponse "Plan changes are not permitted"
// @Failure 404 {object} ierr.ErrorResponse "Subscription not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /customer/portal/subscriptions/{id}/plan-options [get]
func (h *CustomerPortalHandler) ListPlanOptions(c *gin.Context) {
	subscriptionID := c.Param("id")
	if subscriptionID == "" {
		c.Error(ierr.NewError("subscription_id is required").Mark(ierr.ErrValidation))
		return
	}
	resp, err := h.portalService.ListPlanOptions(c.Request.Context(), subscriptionID)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// @Summary Preview customer portal plan change
// @ID previewCustomerPortalPlanChange
// @Description Preview a plan change for the session customer's subscription without applying it.
// @Tags Customer Portal
// @x-scope "read"
// @Accept json
// @Produce json
// @Param X-Session-Token header string true "Customer portal session token"
// @Param id path string true "Subscription ID"
// @Param request body dto.PortalPlanChangeRequest true "Plan change preview request"
// @Success 200 {object} dto.PortalPlanChangeResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 401 {object} map[string]string "Invalid or expired session token"
// @Failure 403 {object} ierr.ErrorResponse "Plan change is not permitted"
// @Failure 404 {object} ierr.ErrorResponse "Subscription or plan not found"
// @Failure 409 {object} ierr.ErrorResponse "A plan change or checkout session is already pending"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /customer/portal/subscriptions/{id}/change/preview [post]
func (h *CustomerPortalHandler) PreviewPlanChange(c *gin.Context) {
	subscriptionID := c.Param("id")
	if subscriptionID == "" {
		c.Error(ierr.NewError("subscription_id is required").Mark(ierr.ErrValidation))
		return
	}
	var req dto.PortalPlanChangeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("target_plan_id is required").Mark(ierr.ErrValidation))
		return
	}
	resp, err := h.portalService.PreviewPlanChange(c.Request.Context(), subscriptionID, &req)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// @Summary Change customer portal subscription plan
// @ID changeCustomerPortalPlan
// @Description Apply or schedule a plan change for the session customer's subscription, returning a checkout session when payment is required.
// @Tags Customer Portal
// @Accept json
// @Produce json
// @Param X-Session-Token header string true "Customer portal session token"
// @Param id path string true "Subscription ID"
// @Param request body dto.PortalPlanChangeRequest true "Plan change request"
// @Success 200 {object} dto.PortalPlanChangeResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 401 {object} map[string]string "Invalid or expired session token"
// @Failure 403 {object} ierr.ErrorResponse "Plan change is not permitted"
// @Failure 404 {object} ierr.ErrorResponse "Subscription or plan not found"
// @Failure 409 {object} ierr.ErrorResponse "A plan change or checkout session is already pending"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /customer/portal/subscriptions/{id}/change/execute [post]
func (h *CustomerPortalHandler) ChangePlan(c *gin.Context) {
	subscriptionID := c.Param("id")
	if subscriptionID == "" {
		c.Error(ierr.NewError("subscription_id is required").Mark(ierr.ErrValidation))
		return
	}
	var req dto.PortalPlanChangeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("target_plan_id is required; checkout is needed when the change has a charge").
			Mark(ierr.ErrValidation))
		return
	}
	resp, err := h.portalService.ChangePlan(c.Request.Context(), subscriptionID, &req)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// @Summary Cancel customer portal scheduled plan change
// @ID cancelCustomerPortalScheduledPlanChange
// @Description Cancel the scheduled plan change for the session customer's subscription.
// @Tags Customer Portal
// @Produce json
// @Param X-Session-Token header string true "Customer portal session token"
// @Param id path string true "Subscription ID"
// @Success 204 "Scheduled plan change cancelled"
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 401 {object} map[string]string "Invalid or expired session token"
// @Failure 403 {object} ierr.ErrorResponse "Cancellation is not permitted"
// @Failure 404 {object} ierr.ErrorResponse "Subscription or scheduled plan change not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /customer/portal/subscriptions/{id}/change/scheduled [delete]
func (h *CustomerPortalHandler) CancelScheduledPlanChange(c *gin.Context) {
	subscriptionID := c.Param("id")
	if subscriptionID == "" {
		c.Error(ierr.NewError("subscription_id is required").Mark(ierr.ErrValidation))
		return
	}
	if err := h.portalService.CancelScheduledPlanChange(c.Request.Context(), subscriptionID); err != nil {
		c.Error(err)
		return
	}
	c.Status(http.StatusNoContent)
}
