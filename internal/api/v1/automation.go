package v1

import (
	"encoding/json"
	"github.com/flexprice/flexprice/internal/domain/automation"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/gin-gonic/gin"
	"net/http"
)

// AutomationHandler exposes shared automation configuration and history.
type AutomationHandler struct{ service service.AutomationService }

// NewAutomationHandler binds the central automation service.
func NewAutomationHandler(s service.AutomationService) *AutomationHandler {
	return &AutomationHandler{service: s}
}

type automationQuery struct {
	Kind            string `form:"kind"`
	State           string `form:"state"`
	Cursor          string `form:"cursor"`
	Limit           int    `form:"limit"`
	ExpectedVersion int    `form:"expected_version"`
}
type automationMutation struct {
	ExpectedVersion int    `json:"expected_version"`
	RevisionID      string `json:"revision_id"`
}

// Create godoc
// @Summary Create automation draft
// @ID automationCreate
// @Tags Automations
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "write"
// @Param request body automation.Configuration true "Configuration or lifecycle request"
// @Success 201 {object} automation.Definition
// @Failure 400 {object} ierr.ErrorResponse
// @Router /automations [post]
func (h *AutomationHandler) Create(c *gin.Context) {
	var req automation.Configuration
	if !bindPlaybookJSON(c, &req) {
		return
	}
	resp, err := h.service.Create(c.Request.Context(), req)
	respondPlaybook(c, http.StatusCreated, resp, err)
}

// Get godoc
// @Summary Get automation configuration
// @ID automationGet
// @Tags Automations
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "read"
// @Param id path string true "Automation ID"
// @Success 200 {object} automation.Definition
// @Failure 400 {object} ierr.ErrorResponse
// @Router /automations/{id} [get]
func (h *AutomationHandler) Get(c *gin.Context) {
	resp, err := h.service.Get(c.Request.Context(), c.Param("id"))
	respondPlaybook(c, http.StatusOK, resp, err)
}

// List godoc
// @Summary List scoped automations
// @ID automationList
// @Tags Automations
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "read"
// @Param cursor query string false "Opaque page cursor"
// @Param limit query int false "Page size, 1-100"
// @Param kind query string false "Registered automation kind"
// @Param state query string false "Lifecycle state"
// @Success 200 {object} map[string]interface{}
// @Failure 400 {object} ierr.ErrorResponse
// @Router /automations [get]
func (h *AutomationHandler) List(c *gin.Context) {
	var q automationQuery
	if !bindPlaybookQuery(c, &q) {
		return
	}
	resp, err := h.service.List(c.Request.Context(), q.Cursor, q.Limit, automation.DefinitionFilter{Kind: q.Kind, State: q.State})
	respondPlaybook(c, http.StatusOK, automationPage(resp, q.Limit, func(item *automation.Definition) string { return item.ID }), err)
}

// Update godoc
// @Summary Update draft with optimistic version
// @ID automationUpdate
// @Tags Automations
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "write"
// @Param id path string true "Automation ID"
// @Param request body map[string]interface{} true "Configuration or lifecycle request"
// @Success 200 {object} automation.Definition
// @Failure 400 {object} ierr.ErrorResponse
// @Router /automations/{id} [patch]
func (h *AutomationHandler) Update(c *gin.Context) {
	var body json.RawMessage
	if !bindPlaybookJSON(c, &body) {
		return
	}
	resp, err := h.service.Patch(c.Request.Context(), c.Param("id"), body)
	respondPlaybook(c, http.StatusOK, resp, err)
}

// Archive godoc
// @Summary Archive automation and cancel pending work
// @ID automationArchive
// @Tags Automations
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "delete"
// @Param id path string true "Automation ID"
// @Param expected_version query int true "Current optimistic version"
// @Success 200 {object} automation.Definition
// @Failure 400 {object} ierr.ErrorResponse
// @Router /automations/{id} [delete]
// @Deprecated
func (h *AutomationHandler) Archive(c *gin.Context) {
	var q automationQuery
	if !bindPlaybookQuery(c, &q) {
		return
	}
	resp, err := h.service.Lifecycle(c.Request.Context(), c.Param("id"), q.ExpectedVersion, "archived", "")
	respondPlaybook(c, http.StatusOK, resp, err)
}

// Activate godoc
// @Summary Publish a draft revision
// @ID automationActivate
// @Tags Automations
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "write"
// @Param id path string true "Automation ID"
// @Param request body automationMutation true "Configuration or lifecycle request"
// @Success 200 {object} automation.Definition
// @Failure 400 {object} ierr.ErrorResponse
// @Router /automations/{id}/activate [post]
func (h *AutomationHandler) Activate(c *gin.Context) {
	var req automationMutation
	if !bindPlaybookJSON(c, &req) {
		return
	}
	resp, err := h.service.Lifecycle(c.Request.Context(), c.Param("id"), req.ExpectedVersion, "active", req.RevisionID)
	respondPlaybook(c, http.StatusOK, resp, err)
}

// Pause godoc
// @Summary Pause automation
// @ID automationPause
// @Tags Automations
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "write"
// @Param id path string true "Automation ID"
// @Param request body automationMutation true "Configuration or lifecycle request"
// @Success 200 {object} automation.Definition
// @Failure 400 {object} ierr.ErrorResponse
// @Router /automations/{id}/pause [post]
func (h *AutomationHandler) Pause(c *gin.Context) {
	var req automationMutation
	if !bindPlaybookJSON(c, &req) {
		return
	}
	resp, err := h.service.Lifecycle(c.Request.Context(), c.Param("id"), req.ExpectedVersion, "paused", "")
	respondPlaybook(c, http.StatusOK, resp, err)
}

// Resume godoc
// @Summary Resume the existing published automation
// @ID automationResume
// @Tags Automations
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "write"
// @Param id path string true "Automation ID"
// @Param request body automationMutation true "Expected version; no revision ID"
// @Success 200 {object} automation.Definition
// @Failure 400 {object} ierr.ErrorResponse
// @Router /automations/{id}/resume [post]
func (h *AutomationHandler) Resume(c *gin.Context) {
	var req automationMutation
	if !bindPlaybookJSON(c, &req) {
		return
	}
	resp, err := h.service.Lifecycle(c.Request.Context(), c.Param("id"), req.ExpectedVersion, "resume", req.RevisionID)
	respondPlaybook(c, http.StatusOK, resp, err)
}

// ArchiveVersion godoc
// @Summary Archive automation while preserving history
// @ID automationArchiveVersion
// @Tags Automations
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "delete"
// @Param id path string true "Automation ID"
// @Param request body automationMutation true "Expected version"
// @Success 200 {object} automation.Definition
// @Failure 400 {object} ierr.ErrorResponse
// @Router /automations/{id}/archive [post]
func (h *AutomationHandler) ArchiveVersion(c *gin.Context) {
	var req automationMutation
	if !bindPlaybookJSON(c, &req) {
		return
	}
	resp, err := h.service.Lifecycle(c.Request.Context(), c.Param("id"), req.ExpectedVersion, "archived", "")
	respondPlaybook(c, http.StatusOK, resp, err)
}

// Preview godoc
// @Summary Preview matching records without side effects
// @ID automationPreview
// @Tags Automations
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "read"
// @Param id path string true "Automation ID"
// @Param request body map[string]interface{} true "Configuration or lifecycle request"
// @Success 200 {object} map[string]interface{}
// @Failure 400 {object} ierr.ErrorResponse
// @Router /automations/{id}/preview [post]
func (h *AutomationHandler) Preview(c *gin.Context) {
	var req struct {
		RevisionID string `json:"revision_id"`
		Cursor     string `json:"cursor"`
		Limit      int    `json:"limit"`
	}
	if !bindOptionalPlaybookJSON(c, &req) {
		return
	}
	resp, err := h.service.Preview(c.Request.Context(), c.Param("id"), req.RevisionID, req.Cursor, req.Limit)
	respondPlaybook(c, http.StatusOK, resp, err)
}

// Executions godoc
// @Summary List business executions
// @ID automationExecutions
// @Tags Automations
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "read"
// @Param id path string true "Automation ID"
// @Param cursor query string false "Opaque page cursor"
// @Param limit query int false "Page size, 1-100"
// @Success 200 {object} map[string]interface{}
// @Failure 400 {object} ierr.ErrorResponse
// @Router /automations/{id}/executions [get]
func (h *AutomationHandler) Executions(c *gin.Context) {
	var q automationQuery
	if !bindPlaybookQuery(c, &q) {
		return
	}
	resp, err := h.service.Executions(c.Request.Context(), c.Param("id"), q.Cursor, q.Limit)
	respondPlaybook(c, http.StatusOK, automationPage(resp, q.Limit, func(item *automation.Execution) string { return item.ID }), err)
}

// Execution godoc
// @Summary Get action progress
// @ID automationExecution
// @Tags Automations
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "read"
// @Param id path string true "Automation ID"
// @Param execution_id path string true "Business execution ID"
// @Success 200 {object} map[string]interface{}
// @Failure 400 {object} ierr.ErrorResponse
// @Router /automations/{id}/executions/{execution_id} [get]
func (h *AutomationHandler) Execution(c *gin.Context) {
	resp, err := h.service.Execution(c.Request.Context(), c.Param("id"), c.Param("execution_id"))
	respondPlaybook(c, http.StatusOK, resp, err)
}

// Events godoc
// @Summary List execution events
// @ID automationEvents
// @Tags Automations
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "read"
// @Param id path string true "Automation ID"
// @Param execution_id path string true "Business execution ID"
// @Param cursor query string false "Opaque page cursor"
// @Param limit query int false "Page size, 1-100"
// @Success 200 {object} map[string]interface{}
// @Failure 400 {object} ierr.ErrorResponse
// @Router /automations/{id}/executions/{execution_id}/events [get]
func (h *AutomationHandler) Events(c *gin.Context) {
	var q automationQuery
	if !bindPlaybookQuery(c, &q) {
		return
	}
	resp, err := h.service.Events(c.Request.Context(), c.Param("id"), c.Param("execution_id"), q.Cursor, q.Limit)
	respondPlaybook(c, http.StatusOK, automationPage(resp, q.Limit, func(item automation.Event) string { return item.ID }), err)
}

// RetiredPlaybookMutation prevents the superseded product-specific engine from being enabled.
func RetiredPlaybookMutation(c *gin.Context) {
	c.Error(ierr.NewError("use the centralized /automations API; legacy playbook configuration is read-only").Mark(ierr.ErrInvalidOperation))
}

func automationPage[T any](items []T, limit int, id func(T) string) map[string]any {
	if limit < 1 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	more := len(items) > limit
	if more {
		items = items[:limit]
	}
	var cursor any
	if more && len(items) > 0 {
		cursor = id(items[len(items)-1])
	}
	return map[string]any{"items": items, "pagination": map[string]any{"next_cursor": cursor, "has_more": more}}
}

// EmailPreview renders draft text through the same HTML template used by email dispatch.
// @Summary Preview reminder email without sending
// @ID automationEmailPreview
// @Tags Automations
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "read"
// @Param id path string true "Automation ID"
// @Param request body automationEmailPreviewRequest true "Unsaved reminder copy"
// @Success 200 {object} map[string]string
// @Failure 400 {object} ierr.ErrorResponse
// @Router /automations/{id}/email-preview [post]
func (h *AutomationHandler) EmailPreview(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 128*1024)
	var req automationEmailPreviewRequest
	if !bindPlaybookJSON(c, &req) {
		return
	}
	result, err := h.service.EmailPreview(c.Request.Context(), c.Param("id"), req.Subject, req.Body)
	respondPlaybook(c, http.StatusOK, map[string]string{"subject": result.Subject, "html": result.HTML, "text": result.Text}, err)
}

type automationEmailPreviewRequest struct {
	Subject string `json:"subject"`
	Body    string `json:"body"`
}
