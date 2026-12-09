package v1

import (
	"errors"
	"io"
	"net/http"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
)

type CustomerHandler struct {
	service                         service.CustomerService
	deletion                        service.CustomerDeletionService
	billing                         service.BillingService
	payment                         service.PaymentService
	entityIntegrationMappingService service.EntityIntegrationMappingService
	log                             *logger.Logger
}

func NewCustomerHandler(
	service service.CustomerService,
	deletion service.CustomerDeletionService,
	billing service.BillingService,
	payment service.PaymentService,
	entityIntegrationMappingService service.EntityIntegrationMappingService,
	log *logger.Logger,
) *CustomerHandler {
	return &CustomerHandler{
		service:                         service,
		deletion:                        deletion,
		billing:                         billing,
		payment:                         payment,
		entityIntegrationMappingService: entityIntegrationMappingService,
		log:                             log,
	}
}

// @Summary Create customer
// @ID createCustomer
// @Description Use when onboarding a new billing customer (e.g. sign-up or CRM sync). Ideal for linking via external_customer_id to your app's user id.
// @Tags Customers
// @x-scope "write"
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param customer body dto.CreateCustomerRequest true "Customer"
// @Success 201 {object} dto.CustomerResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /customers [post]
func (h *CustomerHandler) CreateCustomer(c *gin.Context) {
	var req dto.CreateCustomerRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid request format").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.service.CreateCustomer(c.Request.Context(), req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusCreated, resp)
}

// @Summary Get customer
// @ID getCustomer
// @Description Use when you need to load a single customer (e.g. for a billing portal or to attach a subscription).
// @Tags Customers
// @x-scope "read"
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Customer ID"
// @Success 200 {object} dto.CustomerResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /customers/{id} [get]
func (h *CustomerHandler) GetCustomer(c *gin.Context) {
	id := c.Param("id")
	expand := types.NewExpand(c.Query("expand"))
	if err := expand.Validate(types.CustomerExpandConfig); err != nil {
		c.Error(err)
		return
	}

	resp, err := h.service.GetCustomer(c.Request.Context(), id)
	if err != nil {
		c.Error(err)
		return
	}
	if err := h.attachCustomerIntegrations(c, resp, id, expand); err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

func (h *CustomerHandler) ListCustomers(c *gin.Context) {
	var filter types.CustomerFilter
	if err := c.ShouldBindQuery(&filter); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid filter parameters").
			Mark(ierr.ErrValidation))
		return
	}

	if filter.GetLimit() == 0 {
		filter.Limit = lo.ToPtr(types.GetDefaultFilter().Limit)
	}

	resp, err := h.service.GetCustomers(c.Request.Context(), &filter)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Change customer billing entity
// @ID changeCustomerBillingEntity
// @Description Use when a customer was created under the wrong billing entity. Moves the customer, its grouped-invoicing children and their draft invoices to the given entity; finalized, voided and skipped invoices keep their entity. A customer billed through a parent is rejected; move the parent instead. Set dry_run to preview the move. Requires billing entities to be enabled.
// @Tags Customers
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Customer ID"
// @Param request body dto.ChangeCustomerBillingEntityRequest true "Target billing entity"
// @Success 200 {object} dto.ChangeCustomerBillingEntityResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Customer not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /customers/{id}/billing-entity [post]
func (h *CustomerHandler) ChangeCustomerBillingEntity(c *gin.Context) {
	var req dto.ChangeCustomerBillingEntityRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid request format").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.service.ChangeBillingEntity(c.Request.Context(), c.Param("id"), req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Update customer
// @ID updateCustomer
// @Description Use when updating customer details (e.g. name, email, or metadata). Identify by id or external_customer_id.
// @Tags Customers
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id query string false "Customer ID"
// @Param external_customer_id query string false "Customer External ID"
// @Param customer body dto.UpdateCustomerRequest true "Customer"
// @Success 200 {object} dto.CustomerResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /customers [put]
func (h *CustomerHandler) UpdateCustomer(c *gin.Context) {
	var req dto.UpdateCustomerRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid request format").
			Mark(ierr.ErrValidation))
		return
	}

	// First check if ID is provided as path parameter
	customerID := c.Param("id")
	externalCustomerID := c.Query("external_customer_id")

	// If no path parameter, check query parameters
	if customerID == "" {
		customerID = c.Query("id")
	}

	// Validate that at least one identifier is provided
	if customerID == "" && externalCustomerID == "" {
		c.Error(ierr.NewError("either id or external_customer_id is required").
			WithHint("Provide id as query parameter (?id=...) or provide external_customer_id as query parameter (?external_customer_id=...)").
			Mark(ierr.ErrValidation))
		return
	}

	// Resolve external_customer_id to customer_id if provided
	if externalCustomerID != "" {
		customer, err := h.service.GetCustomerByLookupKey(c.Request.Context(), externalCustomerID)
		if err != nil {
			c.Error(err)
			return
		}

		// If both customer_id and external_customer_id are provided, ensure they refer to the same customer
		if customerID != "" && customer.ID != customerID {
			c.Error(ierr.NewError("id and external_customer_id refer to different customers").
				WithHint("Providing either id or external_customer_id is sufficient. But when providing both, ensure both identifiers refer to the same customer.").
				Mark(ierr.ErrValidation))
			return
		}

		customerID = customer.ID
	}

	resp, err := h.service.UpdateCustomer(c.Request.Context(), customerID, req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Delete customer
// @ID deleteCustomer
// @Description Use when removing a customer (e.g. GDPR or churn). Returns 204 No Content on success.
// @Tags Customers
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Customer ID"
// @Success 204
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /customers/{id} [delete]
func (h *CustomerHandler) DeleteCustomer(c *gin.Context) {
	id := c.Param("id")

	err := h.service.DeleteCustomer(c.Request.Context(), id)
	if err != nil {
		c.Error(err)
		return
	}

	c.Status(http.StatusNoContent)
}

// @Summary Get customer by external ID
// @ID getCustomerByExternalId
// @Description Use when resolving a customer by your app's id (e.g. from your user table). Ideal for integrations that key by external id.
// @Tags Customers
// @Produce json
// @Security ApiKeyAuth
// @Param external_id path string true "Customer External ID"
// @Success 200 {object} dto.CustomerResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /customers/external/{external_id} [get]
func (h *CustomerHandler) GetCustomerByLookupKey(c *gin.Context) {
	expand := types.NewExpand(c.Query("expand"))
	if err := expand.Validate(types.CustomerExpandConfig); err != nil {
		c.Error(err)
		return
	}

	var lookupKey string
	if c.Param("external_id") != "" {
		lookupKey = c.Param("external_id")
	} else if c.Param("lookup_key") != "" {
		// Using lookup key as fallback for backward compatibility with the legacy route
		lookupKey = c.Param("lookup_key")
	} else {
		c.Error(ierr.NewError("external id or lookup key is required").
			WithHint("External ID or lookup key is required").
			Mark(ierr.ErrValidation))
		return
	}
	resp, err := h.service.GetCustomerByLookupKey(c.Request.Context(), lookupKey)
	if err != nil {
		c.Error(err)
		return
	}
	if err := h.attachCustomerIntegrations(c, resp, resp.ID, expand); err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

func (h *CustomerHandler) attachCustomerIntegrations(c *gin.Context, resp *dto.CustomerResponse, customerID string, expand types.Expand) error {
	if resp == nil || !expand.Has(types.ExpandIntegrations) {
		return nil
	}

	filter := types.NewNoLimitEntityIntegrationMappingFilter()
	filter.EntityID = customerID
	filter.EntityType = types.IntegrationEntityTypeCustomer

	mappings, err := h.entityIntegrationMappingService.GetEntityIntegrationMappings(c.Request.Context(), filter)
	if err != nil {
		return err
	}

	resp.Integrations = mappings.Items
	return nil
}

// @Summary Get customer entitlements
// @ID getCustomerEntitlements
// @Description Use when checking what a customer can access (e.g. feature gating or usage limits). Supports optional filters (feature_ids, subscription_ids).
// @Tags Customers
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Customer ID"
// @Param refresh_grants query bool false "Evaluate entitlement grants before returning their usage (slower)"
// @Success 200 {object} dto.CustomerEntitlementsResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /customers/{id}/entitlements [get]
func (h *CustomerHandler) GetCustomerEntitlements(c *gin.Context) {
	id := c.Param("id")

	// Parse query parameters using binding
	var req dto.GetCustomerEntitlementsRequest
	if err := c.ShouldBindQuery(&req); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid query parameters").
			Mark(ierr.ErrValidation))
		return
	}

	// Call billing service instead of customer service
	response, err := h.billing.GetCustomerEntitlements(c.Request.Context(), id, &req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, response)
}

// @Summary Get customer entitlements by external ID
// @ID getCustomerEntitlementsByExternalID
// @Description Use when checking entitlements by your app's customer id (e.g. feature gating at the edge). Supports optional filters (feature_ids, subscription_ids).
// @Tags Customers
// @Produce json
// @Security ApiKeyAuth
// @Param external_id path string true "Customer External ID"
// @Param refresh_grants query bool false "Evaluate entitlement grants before returning their usage (slower)"
// @Success 200 {object} dto.CustomerEntitlementsResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /customers/external/{external_id}/entitlements [get]
func (h *CustomerHandler) GetCustomerEntitlementsByExternalID(c *gin.Context) {
	externalID := c.Param("external_id")

	customer, err := h.service.GetCustomerByLookupKey(c.Request.Context(), externalID)
	if err != nil {
		c.Error(err)
		return
	}

	var req dto.GetCustomerEntitlementsRequest
	if err := c.ShouldBindQuery(&req); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid query parameters").
			Mark(ierr.ErrValidation))
		return
	}

	response, err := h.billing.GetCustomerEntitlements(c.Request.Context(), customer.ID, &req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, response)
}

// @Summary Get customer usage summary
// @ID getCustomerUsageSummary
// @Description Use when showing a customer's usage (e.g. portal or overage alerts). Identify by customer_id or customer_lookup_key; supports filters.
// @Tags Customers
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param filter query dto.GetCustomerUsageSummaryRequest false "Filter"
// @Success 200 {object} dto.CustomerUsageSummaryResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /customers/usage [get]
func (h *CustomerHandler) GetCustomerUsageSummary(c *gin.Context) {
	var req dto.GetCustomerUsageSummaryRequest

	// Check if the deprecated path parameter route was used
	pathParamID := c.Param("id")
	if pathParamID != "" {

		// Still bind query parameters for other fields (feature_ids, subscription_ids, etc)
		if err := c.ShouldBindQuery(&req); err != nil {
			c.Error(ierr.WithError(err).
				WithHint("Invalid query parameters").
				Mark(ierr.ErrValidation))
			return
		}

		// If client also provided customer_id in query, ensure it matches the path id
		if req.CustomerID != "" && req.CustomerID != pathParamID {
			c.Error(ierr.NewError("path id and query customer_id refer to different customers").
				WithHint("Do not mix different identifiers on the deprecated route; use /v1/customers/usage").
				Mark(ierr.ErrValidation))
			return
		}

		// For backward compatibility, ensure customer_id is set from path param
		req.CustomerID = pathParamID
	} else {
		// Route in-place: /customers/usage with query parameters
		// Parse query parameters using binding
		if err := c.ShouldBindQuery(&req); err != nil {
			c.Error(ierr.WithError(err).
				WithHint("Invalid query parameters").
				Mark(ierr.ErrValidation))
			return
		}

		// Validate that at least one customer identifier is provided
		if req.CustomerID == "" && req.CustomerLookupKey == "" {
			c.Error(ierr.NewError("either customer_id or customer_lookup_key is required").
				WithHint("Provide customer_id or customer_lookup_key").
				Mark(ierr.ErrValidation))
			return
		}
	}

	// Resolve customer_lookup_key to customer_id if provided
	if req.CustomerLookupKey != "" {
		customer, err := h.service.GetCustomerByLookupKey(c.Request.Context(), req.CustomerLookupKey)
		if err != nil {
			c.Error(err)
			return
		}

		// Case: when both customer_id and customer_lookup_key are provided, ensure they refer to the same customer
		if req.CustomerID != "" && customer.ID != req.CustomerID {
			c.Error(ierr.NewError("customer_id and customer_lookup_key refer to different customers").
				WithHint("Providing either customer_id or customer_lookup_key is sufficient. But when providing both, ensure both identifiers refer to the same customer.").
				Mark(ierr.ErrValidation))
			return
		}

		req.CustomerID = customer.ID
	}

	// Call billing service
	response, err := h.billing.GetCustomerUsageSummary(c.Request.Context(), req.CustomerID, &req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, response)
}

// @Summary Query customers
// @ID queryCustomer
// @Description Use when listing or searching customers (e.g. admin CRM or reporting). Returns a paginated list; supports filtering and sorting.
// @Tags Customers
// @x-scope "read"
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param filter body types.CustomerFilter true "Filter"
// @Success 200 {object} dto.ListCustomersResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /customers/search [post]
func (h *CustomerHandler) QueryCustomers(c *gin.Context) {
	var filter types.CustomerFilter
	if err := c.ShouldBindJSON(&filter); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid filter parameters").
			Mark(ierr.ErrValidation))
		return
	}

	if filter.GetLimit() == 0 {
		filter.Limit = lo.ToPtr(types.GetDefaultFilter().Limit)
	}

	resp, err := h.service.GetCustomers(c.Request.Context(), &filter)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Get upcoming credit grant applications
// @ID getCustomerUpcomingGrants
// @Description Use when showing upcoming or pending credits for a customer (e.g. in a portal or for forecasting).
// @Tags Customers
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Customer ID"
// @Success 200 {object} dto.ListCreditGrantApplicationsResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /customers/{id}/grants/upcoming [get]
func (h *CustomerHandler) GetUpcomingCreditGrantApplications(c *gin.Context) {
	id := c.Param("id")
	if id == "" {
		c.Error(ierr.NewError("customer ID is required").
			WithHint("Please provide a valid customer ID").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.service.GetUpcomingCreditGrantApplications(c.Request.Context(), id)
	if err != nil {
		h.log.Error(c.Request.Context(), "Failed to get upcoming credit grant applications", "error", err)
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary List customer payment integrations
// @ID listCustomerPaymentIntegrations
// @Description Use to learn which connected gateways can serve this customer and what each can do: check out, auto-charge, list methods, add a method (with the method types it sets up, e.g. enach for Razorpay), set a default.
// @Tags Customers
// @x-scope "read"
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Customer ID"
// @Success 200 {object} dto.IntegrationsResponse
// @Failure 404 {object} ierr.ErrorResponse "Customer not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /customers/{id}/payment-integrations [get]
func (h *CustomerHandler) ListPaymentIntegrations(c *gin.Context) {
	resp, err := h.payment.ListPaymentIntegrations(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// @Summary List customer payment methods
// @ID listCustomerPaymentMethods
// @Description Use when you need a customer's saved payment methods across every connected gateway, including whether each can be auto-charged. Only gateways that can list saved methods are included.
// @Tags Customers
// @x-scope "read"
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Customer ID"
// @Param providers query []string false "Limit to these payment gateways" collectionFormat(multi)
// @Success 200 {object} dto.SavedPaymentMethodsResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Customer not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /customers/{id}/payment-methods [get]
func (h *CustomerHandler) ListPaymentMethods(c *gin.Context) {
	var req dto.ListSavedPaymentMethodsRequest
	if err := c.ShouldBindQuery(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("providers must be one or more supported payment gateways").
			Mark(ierr.ErrValidation))
		return
	}
	resp, err := h.payment.ListPaymentMethods(c.Request.Context(), c.Param("id"), &req)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// @Summary Create customer deletion request
// @ID createCustomerDeletionRequest
// @Description Use when a customer asks to be deleted. Requires Super Admin access; service-account credentials are rejected. Records the request and suppresses the customer, which becomes unreadable; repeat calls return the existing open request.
// @Tags Customers
// @x-scope "write"
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Customer ID"
// @Param request body dto.CreateCustomerDeletionRequest false "Deletion request"
// @Success 201 {object} dto.CustomerDeletionRequestResponse
// @Success 200 {object} dto.CustomerDeletionRequestResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 403 {object} map[string]string "Super Admin access required, or tenant suspended"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /customers/{id}/deletion-request [post]
func (h *CustomerHandler) CreateCustomerDeletionRequest(c *gin.Context) {
	var req dto.CreateCustomerDeletionRequest
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		c.Error(ierr.WithError(err).
			WithHint("Invalid request format").
			Mark(ierr.ErrValidation))
		return
	}

	resp, created, err := h.deletion.CreateDeletionRequest(c.Request.Context(), c.Param("id"), &req)
	if err != nil {
		c.Error(err)
		return
	}

	if created {
		c.JSON(http.StatusCreated, resp)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// @Summary Get customer deletion request
// @ID getCustomerDeletionRequest
// @Description Use when checking the open deletion request of a customer. Requires Super Admin access; service-account credentials are rejected.
// @Tags Customers
// @x-scope "read"
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Customer ID"
// @Success 200 {object} dto.CustomerDeletionRequestResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 403 {object} map[string]string "Super Admin access required"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /customers/{id}/deletion-request [get]
func (h *CustomerHandler) GetCustomerDeletionRequest(c *gin.Context) {
	resp, err := h.deletion.GetDeletionRequestByCustomerID(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Get customer deletion request by external ID
// @ID getCustomerDeletionRequestByExternalID
// @Description Use when checking the open deletion request of a customer by your own customer id. Requires Super Admin access; service-account credentials are rejected.
// @Tags Customers
// @x-scope "read"
// @Produce json
// @Security ApiKeyAuth
// @Param external_id path string true "Customer external ID"
// @Success 200 {object} dto.CustomerDeletionRequestResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 403 {object} map[string]string "Super Admin access required"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /customers/external/{external_id}/deletion-request [get]
func (h *CustomerHandler) GetCustomerDeletionRequestByExternalID(c *gin.Context) {
	resp, err := h.deletion.GetDeletionRequestByExternalID(c.Request.Context(), c.Param("external_id"))
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary List customer deletion requests
// @ID listCustomerDeletionRequests
// @Description Use when reviewing deletion requests across customers, including suppressed customers. Requires Super Admin access; service-account credentials are rejected. Lists the current environment only.
// @Tags Customers
// @x-scope "read"
// @Produce json
// @Security ApiKeyAuth
// @Param states query []string false "Filter by deletion state" collectionFormat(multi)
// @Param customer_ids query []string false "Filter by customer IDs" collectionFormat(multi)
// @Param subject_ref query string false "Filter by subject reference"
// @Param start_time query string false "Requested at or after (RFC3339)"
// @Param end_time query string false "Requested at or before (RFC3339)"
// @Param limit query int false "Page size"
// @Param offset query int false "Page offset"
// @Param sort query string false "Sort field: created_at, updated_at, requested_at, state"
// @Param order query string false "Sort order: asc or desc"
// @Success 200 {object} dto.ListCustomerDeletionRequestsResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 403 {object} map[string]string "Super Admin access required"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /customers/deletion-requests [get]
func (h *CustomerHandler) ListCustomerDeletionRequests(c *gin.Context) {
	filter := types.NewCustomerDeletionFilter()
	if err := c.ShouldBindQuery(filter); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid filter parameters").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.deletion.ListDeletionRequests(c.Request.Context(), filter)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}
