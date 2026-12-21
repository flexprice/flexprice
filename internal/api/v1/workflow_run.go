package v1

import (
	"net/http"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/ee/service/workflows"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/rest/middleware"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
)

type WorkflowRunHandler struct {
	service workflows.RunService
	log     *logger.Logger
}

func NewWorkflowRunHandler(service workflows.RunService, log *logger.Logger) *WorkflowRunHandler {
	return &WorkflowRunHandler{service: service, log: log}
}

// @Summary Trigger workflow run
// @ID createWorkflowRun
// @Description Use when starting a workflow, by workflow_definition_lookup_key or workflow_definition_id, with its input. The run executes the workflow's current version in the background: 202 returns it queued, and GET /workflows/runs/{id} or the workflow_run.completed and workflow_run.failed webhooks give the outcome. Sending the same idempotency_key and request again returns the same run with 200.
// @Tags Workflow Runs
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param workflow_run body dto.CreateWorkflowRunRequest true "Workflow run"
// @Success 200 {object} dto.WorkflowRunResponse "Run already created for this idempotency_key"
// @Success 202 {object} dto.WorkflowRunResponse "Run accepted"
// @Failure 400 {object} ierr.ErrorResponse "Invalid request or input"
// @Failure 403 {object} ierr.ErrorResponse "Workflows are disabled in this region"
// @Failure 404 {object} ierr.ErrorResponse "Workflow not found"
// @Failure 409 {object} ierr.ErrorResponse "details.reason is idempotency_key_reused: the same idempotency_key was sent with a different request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /workflows/runs [post]
func (h *WorkflowRunHandler) CreateWorkflowRun(c *gin.Context) {
	var req dto.CreateWorkflowRunRequest
	if err := middleware.BindJSONWithLimit(c, &req); err != nil {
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

// @Summary List workflow runs
// @ID listWorkflowRuns
// @Description Use when listing runs, newest first, filtered by workflow, status or creation time.
// @Tags Workflow Runs
// @Produce json
// @Security ApiKeyAuth
// @Param filter query types.WorkflowRunFilter false "Filter"
// @Success 200 {object} dto.ListWorkflowRunsResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 403 {object} ierr.ErrorResponse "Workflows are disabled in this region"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /workflows/runs [get]
func (h *WorkflowRunHandler) ListWorkflowRuns(c *gin.Context) {
	filter := types.NewWorkflowRunFilter()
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

// @Summary Query workflow runs
// @ID queryWorkflowRuns
// @Description Use when searching runs with filters in the request body. Returns the same page as listing runs.
// @Tags Workflow Runs
// @x-scope "read"
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param filter body types.WorkflowRunFilter true "Filter"
// @Success 200 {object} dto.ListWorkflowRunsResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 403 {object} ierr.ErrorResponse "Workflows are disabled in this region"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /workflows/runs/search [post]
func (h *WorkflowRunHandler) QueryWorkflowRuns(c *gin.Context) {
	filter := types.NewWorkflowRunFilter()
	if err := c.ShouldBindJSON(filter); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid filter parameters").
			Mark(ierr.ErrValidation))
		return
	}

	// A null limit would read every row.
	if filter.Limit == nil {
		filter.Limit = lo.ToPtr(types.GetDefaultFilter().Limit)
	}

	resp, err := h.service.ListRuns(c.Request.Context(), filter)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Get workflow run
// @ID getWorkflowRun
// @Description Use when checking a run's outcome: its status, input, the version it executed, each step's result and, when it failed, the error with the failed step and message.
// @Tags Workflow Runs
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Workflow run ID"
// @Success 200 {object} dto.WorkflowRunResponse
// @Failure 403 {object} ierr.ErrorResponse "Workflows are disabled in this region"
// @Failure 404 {object} ierr.ErrorResponse "Workflow run not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /workflows/runs/{id} [get]
func (h *WorkflowRunHandler) GetWorkflowRun(c *gin.Context) {
	resp, err := h.service.GetRun(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}
