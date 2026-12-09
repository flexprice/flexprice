package v1

import (
	"net/http"
	"strconv"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/gin-gonic/gin"
)

type FlowHandler struct {
	service service.FlowService
	log     *logger.Logger
}

func NewFlowHandler(service service.FlowService, log *logger.Logger) *FlowHandler {
	return &FlowHandler{service: service, log: log}
}

// @Summary Create flow
// @ID createFlow
// @Description Use when saving a new flow: a named sequence of actions, such as ensuring a customer and moving it to a plan, that later runs through POST /flow-runs. The definition is validated step by step and saved as version 1. A 400 lists every problem in details.errors.
// @Tags Flows
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param flow body dto.CreateFlowRequest true "Flow"
// @Success 201 {object} dto.FlowResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 403 {object} ierr.ErrorResponse "Flows are not enabled for this environment"
// @Failure 409 {object} ierr.ErrorResponse "A flow with this lookup key already exists"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /flows [post]
func (h *FlowHandler) CreateFlow(c *gin.Context) {
	var req dto.CreateFlowRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid request format").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.service.CreateFlow(c.Request.Context(), req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusCreated, resp)
}

// @Summary List flows
// @ID listFlows
// @Description Use when listing the environment's flows, each with its current version number. Definitions are not included; get a flow by id for its definition.
// @Tags Flows
// @Produce json
// @Security ApiKeyAuth
// @Param filter query types.FlowFilter false "Filter"
// @Success 200 {object} dto.ListFlowsResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 403 {object} ierr.ErrorResponse "Flows are not enabled for this environment"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /flows [get]
func (h *FlowHandler) ListFlows(c *gin.Context) {
	filter := types.NewFlowFilter()
	if err := c.ShouldBindQuery(filter); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid filter parameters").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.service.ListFlows(c.Request.Context(), filter)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Get flow
// @ID getFlow
// @Description Use when you need a flow and its current definition, for example to open it in the builder.
// @Tags Flows
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Flow ID"
// @Success 200 {object} dto.FlowResponse
// @Failure 403 {object} ierr.ErrorResponse "Flows are not enabled for this environment"
// @Failure 404 {object} ierr.ErrorResponse "Flow not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /flows/{id} [get]
func (h *FlowHandler) GetFlow(c *gin.Context) {
	resp, err := h.service.GetFlow(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Get flow by lookup key
// @ID getFlowByLookupKey
// @Description Use when you know a flow's lookup key (for example migrate-to-pro) and need the flow and its current definition. Archived flows are not found.
// @Tags Flows
// @Produce json
// @Security ApiKeyAuth
// @Param lookup_key path string true "Flow lookup key"
// @Success 200 {object} dto.FlowResponse
// @Failure 403 {object} ierr.ErrorResponse "Flows are not enabled for this environment"
// @Failure 404 {object} ierr.ErrorResponse "Flow not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /flows/lookup/{lookup_key} [get]
func (h *FlowHandler) GetFlowByLookupKey(c *gin.Context) {
	resp, err := h.service.GetFlowByLookupKey(c.Request.Context(), c.Param("lookup_key"))
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Update flow
// @ID updateFlow
// @Description Use when changing a flow. Send the name and the whole definition; they are validated and saved as a new version, which new runs use at once. Runs already started keep their version.
// @Tags Flows
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Flow ID"
// @Param flow body dto.UpdateFlowRequest true "Flow"
// @Success 200 {object} dto.FlowResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 403 {object} ierr.ErrorResponse "Flows are not enabled for this environment"
// @Failure 404 {object} ierr.ErrorResponse "Flow not found"
// @Failure 409 {object} ierr.ErrorResponse "Another request saved this flow at the same time"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /flows/{id} [put]
func (h *FlowHandler) UpdateFlow(c *gin.Context) {
	var req dto.UpdateFlowRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid request format").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.service.UpdateFlow(c.Request.Context(), c.Param("id"), req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Get flow version
// @ID getFlowVersion
// @Description Use when you need the definition of one saved version of a flow, for example the version a run executed.
// @Tags Flows
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Flow ID"
// @Param version path int true "Version number"
// @Success 200 {object} dto.FlowVersionResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 403 {object} ierr.ErrorResponse "Flows are not enabled for this environment"
// @Failure 404 {object} ierr.ErrorResponse "Flow or version not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /flows/{id}/versions/{version} [get]
func (h *FlowHandler) GetFlowVersion(c *gin.Context) {
	version, err := strconv.Atoi(c.Param("version"))
	if err != nil || version < 1 {
		c.Error(ierr.NewErrorf("invalid flow version %q", c.Param("version")).
			WithHint("The version must be a positive whole number.").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.service.GetFlowVersion(c.Request.Context(), c.Param("id"), version)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Delete flow
// @ID deleteFlow
// @Description Use when retiring a flow. The flow is archived: new runs are refused, runs in flight finish, and its lookup key can be used by a new flow.
// @Tags Flows
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Flow ID"
// @Success 200 {object} dto.SuccessResponse
// @Failure 403 {object} ierr.ErrorResponse "Flows are not enabled for this environment"
// @Failure 404 {object} ierr.ErrorResponse "Flow not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /flows/{id} [delete]
func (h *FlowHandler) DeleteFlow(c *gin.Context) {
	if err := h.service.ArchiveFlow(c.Request.Context(), c.Param("id")); err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "flow archived successfully"})
}

// @Summary List flow actions
// @ID listFlowActions
// @Description Use when building the flow editor palette: every action and control step a flow can use, with its kind, category and version.
// @Tags Flow Actions
// @Produce json
// @Security ApiKeyAuth
// @Success 200 {object} dto.ListFlowActionsResponse
// @Failure 403 {object} ierr.ErrorResponse "Flows are not enabled for this environment"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /flow-actions [get]
func (h *FlowHandler) ListFlowActions(c *gin.Context) {
	resp, err := h.service.ListActions(c.Request.Context())
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Get flow action
// @ID getFlowAction
// @Description Use when rendering a step's form: the action's input and output JSON Schemas. x-entity marks a field filled from an entity list, x-format currency marks a currency field and x-show-when shows a group only when a sibling has a value.
// @Tags Flow Actions
// @Produce json
// @Security ApiKeyAuth
// @Param name path string true "Action name"
// @Param version query int false "Action version (default 1)"
// @Success 200 {object} dto.FlowActionSchemaResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 403 {object} ierr.ErrorResponse "Flows are not enabled for this environment"
// @Failure 404 {object} ierr.ErrorResponse "Flow action not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /flow-actions/{name} [get]
func (h *FlowHandler) GetFlowAction(c *gin.Context) {
	version := 0
	if raw := c.Query("version"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 1 {
			c.Error(ierr.NewErrorf("invalid action version %q", raw).
				WithHint("The version must be a positive whole number.").
				Mark(ierr.ErrValidation))
			return
		}
		version = v
	}

	resp, err := h.service.GetAction(c.Request.Context(), c.Param("name"), version)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}
