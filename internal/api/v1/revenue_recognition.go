package v1

import (
	"net/http"

	"github.com/flexprice/flexprice/internal/api/dto"
	revrecsvc "github.com/flexprice/flexprice/internal/ee/service/revrec"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/gin-gonic/gin"
)

type RevenueRecognitionHandler struct {
	service revrecsvc.RevenueRecognitionService
	log     *logger.Logger
}

func NewRevenueRecognitionHandler(service revrecsvc.RevenueRecognitionService, log *logger.Logger) *RevenueRecognitionHandler {
	return &RevenueRecognitionHandler{service: service, log: log}
}

// @Summary Recognize revenue
// @ID recognizeRevenue
// @Description Use to recognize revenue now instead of waiting for the daily run, for one contract, one customer or the whole environment. Posts billing the hooks missed, then recomputes the non-finalized (preview and draft) recognition entries; finalized entries are never changed. Runs in the background; poll GET /revenue_recognition/recognize/{workflow_id}.
// @Tags Revenue Recognition
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "write"
// @Param request body dto.RecognizeRevenueRequest true "Scope: contract_id, customer_id, or empty for the whole environment"
// @Success 202 {object} dto.RevenueRecognitionRunResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Contract or customer not found"
// @Failure 409 {object} ierr.ErrorResponse "A run for this scope is already running"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /revenue_recognition/recognize [post]
func (h *RevenueRecognitionHandler) Recognize(c *gin.Context) {
	var req dto.RecognizeRevenueRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid request body").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.service.StartRecognition(c.Request.Context(), &req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusAccepted, resp)
}

// @Summary Get revenue recognition run
// @ID getRevenueRecognition
// @Description Use to follow a run started from POST /revenue_recognition/recognize: queued, running, completed or failed.
// @Tags Revenue Recognition
// @Produce json
// @Security ApiKeyAuth
// @x-scope "read"
// @Param workflow_id path string true "Workflow ID returned when the run started"
// @Param run_id query string false "Run ID returned when the run started; omit for the workflow ID's latest run"
// @Success 200 {object} dto.RevenueRecognitionRunResponse
// @Failure 404 {object} ierr.ErrorResponse "Run not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /revenue_recognition/recognize/{workflow_id} [get]
func (h *RevenueRecognitionHandler) GetRecognition(c *gin.Context) {
	resp, err := h.service.GetRecognition(c.Request.Context(), c.Param("workflow_id"), c.Query("run_id"))
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}
