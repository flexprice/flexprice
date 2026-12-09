package v1

import (
	"net/http"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/gin-gonic/gin"
)

type FlowRunHandler struct {
	service service.FlowRunService
	log     *logger.Logger
}

func NewFlowRunHandler(service service.FlowRunService, log *logger.Logger) *FlowRunHandler {
	return &FlowRunHandler{service: service, log: log}
}

// @Summary Trigger flow run
// @ID createFlowRun
// @Description Use when starting a flow, by flow_lookup_key or flow_id, with its input. The run executes the flow's current version in the background: 202 returns it queued, and GET /flow-runs/{id} or the flow_run.completed and flow_run.failed webhooks give the outcome. Sending the same idempotency_key and request again returns the same run with 200.
// @Tags Flow Runs
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param flow_run body dto.CreateFlowRunRequest true "Flow run"
// @Success 200 {object} dto.FlowRunResponse "Run already created for this idempotency_key"
// @Success 202 {object} dto.FlowRunResponse "Run accepted"
// @Failure 400 {object} ierr.ErrorResponse "Invalid request or input"
// @Failure 403 {object} ierr.ErrorResponse "Flows are not enabled for this environment"
// @Failure 404 {object} ierr.ErrorResponse "Flow not found"
// @Failure 409 {object} ierr.ErrorResponse "details.reason is idempotency_key_reused (same idempotency_key, different request) or run_in_progress (a run already holds the concurrency value; details.flow_run_id names it)"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /flow-runs [post]
func (h *FlowRunHandler) CreateFlowRun(c *gin.Context) {
	var req dto.CreateFlowRunRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid request format").
			Mark(ierr.ErrValidation))
		return
	}

	resp, replayed, err := h.service.CreateRun(c.Request.Context(), req)
	if err != nil {
		c.Error(err)
		return
	}

	if replayed {
		c.JSON(http.StatusOK, resp)
		return
	}
	c.JSON(http.StatusAccepted, resp)
}

// @Summary List flow runs
// @ID listFlowRuns
// @Description Use when listing runs, newest first, filtered by flow, status, concurrency value or creation time.
// @Tags Flow Runs
// @Produce json
// @Security ApiKeyAuth
// @Param filter query types.FlowRunFilter false "Filter"
// @Success 200 {object} dto.ListFlowRunsResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 403 {object} ierr.ErrorResponse "Flows are not enabled for this environment"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /flow-runs [get]
func (h *FlowRunHandler) ListFlowRuns(c *gin.Context) {
	filter := types.NewFlowRunFilter()
	if err := c.ShouldBindQuery(filter); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid filter parameters").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.service.ListRuns(c.Request.Context(), filter)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Get flow run
// @ID getFlowRun
// @Description Use when checking a run's outcome: its status, input, the version it executed, each step's result and, when it failed, the error with the failed step, code and message.
// @Tags Flow Runs
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Flow run ID"
// @Success 200 {object} dto.FlowRunResponse
// @Failure 403 {object} ierr.ErrorResponse "Flows are not enabled for this environment"
// @Failure 404 {object} ierr.ErrorResponse "Flow run not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /flow-runs/{id} [get]
func (h *FlowRunHandler) GetFlowRun(c *gin.Context) {
	resp, err := h.service.GetRun(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}
