package v1

import (
	"net/http"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/gin-gonic/gin"
)

type AnalyticsRollupConfigHandler struct {
	svc service.AnalyticsRollupConfigService
}

func NewAnalyticsRollupConfigHandler(svc service.AnalyticsRollupConfigService) *AnalyticsRollupConfigHandler {
	return &AnalyticsRollupConfigHandler{svc: svc}
}

// @Summary Create the environment's usage rollup configuration
// @Description Slots f1 through f8 keep their property names across updates and archival. Updating requires the current version and complete mapping.
// @ID createAnalyticsRollupConfig
// @Tags Analytics
// @Security ApiKeyAuth
// @Produce json
// @Accept json
// @Param request body dto.CreateAnalyticsRollupConfig true "Configuration"
// @Success 201 {object} usageanalytics.RollupConfig
// @Failure 400 {object} ierr.ErrorResponse
// @Failure 404 {object} ierr.ErrorResponse
// @Failure 409 {object} ierr.ErrorResponse
// @Failure 500 {object} ierr.ErrorResponse
// @Router /analytics/rollup-config [post]
func (h *AnalyticsRollupConfigHandler) Create(c *gin.Context) {
	var req dto.CreateAnalyticsRollupConfig
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("Check rollup configuration").Mark(ierr.ErrValidation))
		return
	}
	res, err := h.svc.Create(c.Request.Context(), req)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(201, res)
}

// @Summary Get the environment's usage rollup configuration
// @Description Slots f1 through f8 keep their property names across updates and archival. Updating requires the current version and complete mapping.
// @ID getAnalyticsRollupConfig
// @Tags Analytics
// @Security ApiKeyAuth
// @Produce json
// @Success 200 {object} usageanalytics.RollupConfig
// @Failure 400 {object} ierr.ErrorResponse
// @Failure 404 {object} ierr.ErrorResponse
// @Failure 409 {object} ierr.ErrorResponse
// @Failure 500 {object} ierr.ErrorResponse
// @Router /analytics/rollup-config [get]
func (h *AnalyticsRollupConfigHandler) Get(c *gin.Context) {
	res, err := h.svc.Get(c.Request.Context())
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(200, res)
}

// @Summary Update the environment's usage rollup configuration
// @Description Slots f1 through f8 keep their property names across updates and archival. Updating requires the current version and complete mapping.
// @ID updateAnalyticsRollupConfig
// @Tags Analytics
// @Security ApiKeyAuth
// @Produce json
// @Accept json
// @Param request body dto.UpdateAnalyticsRollupConfig true "Configuration"
// @Success 200 {object} usageanalytics.RollupConfig
// @Failure 400 {object} ierr.ErrorResponse
// @Failure 404 {object} ierr.ErrorResponse
// @Failure 409 {object} ierr.ErrorResponse
// @Failure 500 {object} ierr.ErrorResponse
// @Router /analytics/rollup-config [put]
func (h *AnalyticsRollupConfigHandler) Update(c *gin.Context) {
	var req dto.UpdateAnalyticsRollupConfig
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("Check rollup configuration").Mark(ierr.ErrValidation))
		return
	}
	res, err := h.svc.Update(c.Request.Context(), req)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(200, res)
}

// @Summary Delete the environment's usage rollup configuration
// @Description Slots f1 through f8 keep their property names across updates and archival. Updating requires the current version and complete mapping.
// @ID deleteAnalyticsRollupConfig
// @Tags Analytics
// @Security ApiKeyAuth
// @Produce json
// @Success 204
// @Failure 400 {object} ierr.ErrorResponse
// @Failure 404 {object} ierr.ErrorResponse
// @Failure 409 {object} ierr.ErrorResponse
// @Failure 500 {object} ierr.ErrorResponse
// @Router /analytics/rollup-config [delete]
func (h *AnalyticsRollupConfigHandler) Delete(c *gin.Context) {
	err := h.svc.Delete(c.Request.Context())
	if err != nil {
		c.Error(err)
		return
	}
	c.Status(http.StatusNoContent)
}
