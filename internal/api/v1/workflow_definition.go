package v1

import (
	"net/http"
	"strconv"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/rest/middleware"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/gin-gonic/gin"
)

type WorkflowDefinitionHandler struct {
	service service.WorkflowDefinitionService
	log     *logger.Logger
}

func NewWorkflowDefinitionHandler(service service.WorkflowDefinitionService, log *logger.Logger) *WorkflowDefinitionHandler {
	return &WorkflowDefinitionHandler{service: service, log: log}
}

// @Summary Create workflow definition
// @ID createWorkflowDefinition
// @Description Use when saving a new workflow: a named sequence of actions, such as finding or creating a customer and changing its plan, that later runs through POST /workflows/runs. The definition is validated step by step and saved as version 1. A 400 lists every invalid field in details.errors.
// @Tags Workflow
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param workflow body dto.CreateWorkflowDefinitionRequest true "Workflow"
// @Success 201 {object} dto.WorkflowDefinitionResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 403 {object} ierr.ErrorResponse "Workflows are disabled in this region"
// @Failure 409 {object} ierr.ErrorResponse "A workflow with this lookup key already exists"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /workflows/definitions [post]
func (h *WorkflowDefinitionHandler) CreateWorkflowDefinition(c *gin.Context) {
	var req dto.CreateWorkflowDefinitionRequest
	if err := middleware.BindJSONWithLimit(c, &req); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid request format").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.service.CreateWorkflowDefinition(c.Request.Context(), req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusCreated, resp)
}

// @Summary List workflow definitions
// @ID listWorkflowDefinitions
// @Description Use when listing the environment's workflows, each with its current version number. Definitions are not included; get a workflow by id for its definition.
// @Tags Workflow
// @Produce json
// @Security ApiKeyAuth
// @Param filter query types.WorkflowDefinitionFilter false "Filter"
// @Success 200 {object} dto.ListWorkflowDefinitionsResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 403 {object} ierr.ErrorResponse "Workflows are disabled in this region"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /workflows/definitions [get]
func (h *WorkflowDefinitionHandler) ListWorkflowDefinitions(c *gin.Context) {
	filter := types.NewWorkflowDefinitionFilter()
	if err := c.ShouldBindQuery(filter); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid filter parameters").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.service.ListWorkflowDefinitions(c.Request.Context(), filter)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Query workflow definitions
// @ID queryWorkflowDefinitions
// @Description Use when searching the environment's workflows with filters in the request body. Returns the same page as listing workflows.
// @Tags Workflow
// @x-scope "read"
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param filter body types.WorkflowDefinitionFilter true "Filter"
// @Success 200 {object} dto.ListWorkflowDefinitionsResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 403 {object} ierr.ErrorResponse "Workflows are disabled in this region"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /workflows/definitions/search [post]
func (h *WorkflowDefinitionHandler) QueryWorkflowDefinitions(c *gin.Context) {
	filter := types.NewWorkflowDefinitionFilter()
	if err := c.ShouldBindJSON(filter); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid filter parameters").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.service.ListWorkflowDefinitions(c.Request.Context(), filter)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Get workflow definition
// @ID getWorkflowDefinition
// @Description Use when you need a workflow and its current definition, for example to open it in the builder.
// @Tags Workflow
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Workflow ID"
// @Success 200 {object} dto.WorkflowDefinitionResponse
// @Failure 403 {object} ierr.ErrorResponse "Workflows are disabled in this region"
// @Failure 404 {object} ierr.ErrorResponse "Workflow not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /workflows/definitions/{id} [get]
func (h *WorkflowDefinitionHandler) GetWorkflowDefinition(c *gin.Context) {
	resp, err := h.service.GetWorkflowDefinition(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Get workflow definition by lookup key
// @ID getWorkflowDefinitionByLookupKey
// @Description Use when you know a workflow's lookup key (for example migrate-to-pro) and need the workflow and its current definition. Archived workflows are not found.
// @Tags Workflow
// @Produce json
// @Security ApiKeyAuth
// @Param lookup_key path string true "Workflow lookup key"
// @Success 200 {object} dto.WorkflowDefinitionResponse
// @Failure 403 {object} ierr.ErrorResponse "Workflows are disabled in this region"
// @Failure 404 {object} ierr.ErrorResponse "Workflow not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /workflows/definitions/lookup/{lookup_key} [get]
func (h *WorkflowDefinitionHandler) GetWorkflowDefinitionByLookupKey(c *gin.Context) {
	resp, err := h.service.GetWorkflowDefinitionByLookupKey(c.Request.Context(), c.Param("lookup_key"))
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Update workflow definition
// @ID updateWorkflowDefinition
// @Description Use when changing a workflow. Send the name and the whole definition; they are validated and saved as a new version, which new runs use at once. Runs already started keep their version.
// @Tags Workflow
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Workflow ID"
// @Param workflow body dto.UpdateWorkflowDefinitionRequest true "Workflow"
// @Success 200 {object} dto.WorkflowDefinitionResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 403 {object} ierr.ErrorResponse "Workflows are disabled in this region"
// @Failure 404 {object} ierr.ErrorResponse "Workflow not found"
// @Failure 409 {object} ierr.ErrorResponse "Another request saved this workflow at the same time"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /workflows/definitions/{id} [put]
func (h *WorkflowDefinitionHandler) UpdateWorkflowDefinition(c *gin.Context) {
	var req dto.UpdateWorkflowDefinitionRequest
	if err := middleware.BindJSONWithLimit(c, &req); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid request format").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.service.UpdateWorkflowDefinition(c.Request.Context(), c.Param("id"), req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Get workflow definition version
// @ID getWorkflowDefinitionVersion
// @Description Use when you need the definition of one saved version of a workflow, for example the version a run executed.
// @Tags Workflow
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Workflow ID"
// @Param version path int true "Version number"
// @Success 200 {object} dto.WorkflowDefinitionVersionResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 403 {object} ierr.ErrorResponse "Workflows are disabled in this region"
// @Failure 404 {object} ierr.ErrorResponse "Workflow or version not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /workflows/definitions/{id}/version/{version} [get]
func (h *WorkflowDefinitionHandler) GetWorkflowDefinitionVersion(c *gin.Context) {
	version, err := strconv.Atoi(c.Param("version"))
	if err != nil || version < 1 {
		c.Error(ierr.NewErrorf("invalid workflow definition version %q", c.Param("version")).
			WithHint("The version must be a positive whole number.").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.service.GetWorkflowDefinitionVersion(c.Request.Context(), c.Param("id"), version)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Delete workflow definition
// @ID deleteWorkflowDefinition
// @Description Use when retiring a workflow. The workflow is archived: new runs are refused, runs in flight finish, and its lookup key can be used by a new workflow.
// @Tags Workflow
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Workflow ID"
// @Success 200 {object} dto.SuccessResponse
// @Failure 403 {object} ierr.ErrorResponse "Workflows are disabled in this region"
// @Failure 404 {object} ierr.ErrorResponse "Workflow not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /workflows/definitions/{id} [delete]
func (h *WorkflowDefinitionHandler) DeleteWorkflowDefinition(c *gin.Context) {
	if err := h.service.ArchiveWorkflowDefinition(c.Request.Context(), c.Param("id")); err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "workflow archived successfully"})
}

// @Summary List workflow actions
// @ID listWorkflowActions
// @Description Use when building the workflow editor palette: the actions a workflow can use, with their kind, category and version.
// @Tags Workflow Actions
// @Produce json
// @Security ApiKeyAuth
// @Param filter query types.WorkflowActionFilter false "Filter"
// @Success 200 {object} dto.ListWorkflowActionsResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 403 {object} ierr.ErrorResponse "Workflows are disabled in this region"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /workflows/actions [get]
func (h *WorkflowDefinitionHandler) ListWorkflowActions(c *gin.Context) {
	filter := types.NewWorkflowActionFilter()
	if err := c.ShouldBindQuery(filter); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid filter parameters").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.service.ListActions(c.Request.Context(), filter)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Query workflow actions
// @ID queryWorkflowActions
// @Description Use when searching the action palette with filters in the request body, for example by category.
// @Tags Workflow Actions
// @x-scope "read"
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param filter body types.WorkflowActionFilter true "Filter"
// @Success 200 {object} dto.ListWorkflowActionsResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 403 {object} ierr.ErrorResponse "Workflows are disabled in this region"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /workflows/actions/search [post]
func (h *WorkflowDefinitionHandler) QueryWorkflowActions(c *gin.Context) {
	filter := types.NewWorkflowActionFilter()
	if err := c.ShouldBindJSON(filter); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid filter parameters").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.service.ListActions(c.Request.Context(), filter)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Get workflow action
// @ID getWorkflowAction
// @Description Use when rendering a step's form: the action's input and output JSON Schemas. x-entity marks a field filled from an entity list and x-format currency marks a currency field.
// @Tags Workflow Actions
// @Produce json
// @Security ApiKeyAuth
// @Param name path string true "Action name"
// @Param version query int false "Action version (default 1)"
// @Success 200 {object} dto.WorkflowActionSchemaResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 403 {object} ierr.ErrorResponse "Workflows are disabled in this region"
// @Failure 404 {object} ierr.ErrorResponse "Workflow action not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /workflows/actions/{name} [get]
func (h *WorkflowDefinitionHandler) GetWorkflowAction(c *gin.Context) {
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
