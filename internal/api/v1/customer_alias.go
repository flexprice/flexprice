package v1

import (
	"net/http"

	"github.com/flexprice/flexprice/internal/ee/service/banktransaction"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/gin-gonic/gin"
)

// CustomerAliasHandler serves the payer details (accounts and names) learned from confirmed bank lines that resolve to
// a customer.
type CustomerAliasHandler struct {
	matching banktransaction.PaymentMatchingService
}

func NewCustomerAliasHandler(matching banktransaction.PaymentMatchingService) *CustomerAliasHandler {
	return &CustomerAliasHandler{matching: matching}
}

// @Summary List customer aliases
// @ID listCustomerAliases
// @Description Lists the active customer aliases (payer accounts and names) and the customer each resolves to, with where each was learned.
// @Tags Customers
// @Produce json
// @Security ApiKeyAuth
// @Param customer_id query string false "Only this customer's aliases"
// @Param limit query int false "Page size"
// @Param offset query int false "Offset"
// @Success 200 {object} dto.ListCustomerAliasesResponse
// @Router /customers/aliases [get]
func (h *CustomerAliasHandler) ListCustomerAliases(c *gin.Context) {
	var filter types.QueryFilter
	if err := c.ShouldBindQuery(&filter); err != nil {
		c.Error(ierr.WithError(err).WithHint("Invalid filter parameters").Mark(ierr.ErrValidation))
		return
	}
	if err := filter.Validate(); err != nil {
		c.Error(err)
		return
	}
	resp, err := h.matching.ListCustomerAliases(c.Request.Context(), c.Query("customer_id"), &filter)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// @Summary Turn off a customer alias
// @ID deleteCustomerAlias
// @Description Stops an alias from resolving to its customer.
// @Tags Customers
// @Security ApiKeyAuth
// @Param id path string true "Customer alias ID"
// @Success 204
// @Failure 404 {object} ierr.ErrorResponse
// @Router /customers/aliases/{id} [delete]
func (h *CustomerAliasHandler) DeleteCustomerAlias(c *gin.Context) {
	if err := h.matching.DeleteCustomerAlias(c.Request.Context(), c.Param("id")); err != nil {
		c.Error(err)
		return
	}
	c.Status(http.StatusNoContent)
}
