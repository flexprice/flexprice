package v1

import (
	"errors"
	"io"
	"net/http"

	"github.com/flexprice/flexprice/internal/api/dto/admin"
	adminsvc "github.com/flexprice/flexprice/internal/ee/service/admin"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/gin-gonic/gin"
)

// ARRHandler exposes admin endpoints for ARR backfill and generic workflow status inspection.
type ARRHandler struct {
	service adminsvc.ARRService
}

func NewARRHandler(service adminsvc.ARRService) *ARRHandler {
	return &ARRHandler{service: service}
}

func (h *ARRHandler) StartBackfill(c *gin.Context) {
	var req admin.StartARRBackfillRequest
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		c.Error(ierr.WithError(err).WithHint("Please check the request payload").Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.service.StartBackfill(c.Request.Context(), req)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusAccepted, resp)
}

func (h *ARRHandler) GetWorkflowStatus(c *gin.Context) {
	resp, err := h.service.GetWorkflowStatus(c.Request.Context(), c.Param("workflow_id"), c.Query("run_id"))
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}
