package v1

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/automation"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/gin-gonic/gin"
)

// AutomationHandler serves Playbooks.
type AutomationHandler struct {
	service service.AutomationService
	logger  *logger.Logger
}

func NewAutomationHandler(s service.AutomationService, log *logger.Logger) *AutomationHandler {
	return &AutomationHandler{service: s, logger: log}
}

func bindJSON(c *gin.Context, v any) bool {
	if err := c.ShouldBindJSON(v); err != nil {
		c.Error(ierr.WithError(err).WithHint("Invalid request format").Mark(ierr.ErrValidation))
		return false
	}
	return true
}

func respond(c *gin.Context, status int, v any, err error) {
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(status, v)
}

func intQuery(c *gin.Context, name string, def int) int {
	if v, err := strconv.Atoi(c.Query(name)); err == nil {
		return v
	}
	return def
}

func listQuery(c *gin.Context, name string) []string {
	v := strings.TrimSpace(c.Query(name))
	if v == "" {
		return nil
	}
	return strings.Split(v, ",")
}

// Catalog godoc
// @Summary List what Playbooks can select and do
// @ID getPlaybookCatalog
// @Tags Playbooks
// @Security ApiKeyAuth
// @Success 200 {object} dto.CatalogResponse
// @Router /automations/catalog [get]
func (h *AutomationHandler) Catalog(c *gin.Context) {
	resp, err := h.service.Catalog(c.Request.Context())
	respond(c, http.StatusOK, resp, err)
}

// Create godoc
// @Summary Create a Playbook with a draft
// @ID createPlaybook
// @Tags Playbooks
// @Security ApiKeyAuth
// @Param playbook body dto.CreateAutomationRequest true "Playbook"
// @Success 201 {object} dto.AutomationResponse
// @Failure 400 {object} ierr.ErrorResponse
// @Router /automations [post]
func (h *AutomationHandler) Create(c *gin.Context) {
	var req dto.CreateAutomationRequest
	if !bindJSON(c, &req) {
		return
	}
	resp, err := h.service.Create(c.Request.Context(), &req)
	respond(c, http.StatusCreated, resp, err)
}

// List godoc
// @Summary List Playbooks
// @ID listPlaybooks
// @Tags Playbooks
// @Security ApiKeyAuth
// @Param state query string false "Comma-separated states: draft, active, paused, archived"
// @Param resource query string false "Resource type"
// @Param search query string false "Name contains"
// @Param limit query int false "Page size"
// @Param offset query int false "Offset"
// @Success 200 {object} dto.ListAutomationsResponse
// @Router /automations [get]
func (h *AutomationHandler) List(c *gin.Context) {
	resp, err := h.service.List(c.Request.Context(), automation.ListFilter{
		States: listQuery(c, "state"), ResourceType: c.Query("resource"), Search: c.Query("search"),
		Limit: intQuery(c, "limit", 50), Offset: intQuery(c, "offset", 0),
	})
	respond(c, http.StatusOK, resp, err)
}

// Get godoc
// @Summary Get a Playbook with its draft and published versions
// @ID getPlaybook
// @Tags Playbooks
// @Security ApiKeyAuth
// @Param id path string true "Playbook ID"
// @Success 200 {object} dto.AutomationResponse
// @Failure 404 {object} ierr.ErrorResponse
// @Router /automations/{id} [get]
func (h *AutomationHandler) Get(c *gin.Context) {
	resp, err := h.service.Get(c.Request.Context(), c.Param("id"))
	respond(c, http.StatusOK, resp, err)
}

// SaveDraft godoc
// @Summary Save the draft; the published version does not change
// @ID savePlaybookDraft
// @Tags Playbooks
// @Security ApiKeyAuth
// @Param id path string true "Playbook ID"
// @Param draft body dto.SaveDraftRequest true "Draft"
// @Success 200 {object} dto.AutomationResponse
// @Failure 409 {object} ierr.ErrorResponse "Changed by someone else"
// @Router /automations/{id}/draft [put]
func (h *AutomationHandler) SaveDraft(c *gin.Context) {
	var req dto.SaveDraftRequest
	if !bindJSON(c, &req) {
		return
	}
	resp, err := h.service.SaveDraft(c.Request.Context(), c.Param("id"), &req)
	respond(c, http.StatusOK, resp, err)
}

func (h *AutomationHandler) versioned(c *gin.Context, fn func(*dto.VersionedRequest) (*dto.AutomationResponse, error)) {
	var req dto.VersionedRequest
	if !bindJSON(c, &req) {
		return
	}
	resp, err := fn(&req)
	respond(c, http.StatusOK, resp, err)
}

// DiscardDraft godoc
// @Summary Discard unpublished changes
// @ID discardPlaybookDraft
// @Tags Playbooks
// @Security ApiKeyAuth
// @Param id path string true "Playbook ID"
// @Param body body dto.VersionedRequest true "Expected version"
// @Success 200 {object} dto.AutomationResponse
// @Router /automations/{id}/draft/discard [post]
func (h *AutomationHandler) DiscardDraft(c *gin.Context) {
	h.versioned(c, func(r *dto.VersionedRequest) (*dto.AutomationResponse, error) {
		return h.service.DiscardDraft(c.Request.Context(), c.Param("id"), r)
	})
}

// Publish godoc
// @Summary Publish the draft for new runs
// @ID publishPlaybook
// @Tags Playbooks
// @Security ApiKeyAuth
// @Param id path string true "Playbook ID"
// @Param body body dto.VersionedRequest true "Expected version"
// @Success 200 {object} dto.AutomationResponse
// @Failure 400 {object} ierr.ErrorResponse "Configuration problems"
// @Router /automations/{id}/publish [post]
func (h *AutomationHandler) Publish(c *gin.Context) {
	h.versioned(c, func(r *dto.VersionedRequest) (*dto.AutomationResponse, error) {
		return h.service.Publish(c.Request.Context(), c.Param("id"), r)
	})
}

// Pause godoc
// @Summary Pause scheduled and event runs
// @ID pausePlaybook
// @Tags Playbooks
// @Security ApiKeyAuth
// @Param id path string true "Playbook ID"
// @Param body body dto.VersionedRequest true "Expected version"
// @Success 200 {object} dto.AutomationResponse
// @Router /automations/{id}/pause [post]
func (h *AutomationHandler) Pause(c *gin.Context) {
	h.versioned(c, func(r *dto.VersionedRequest) (*dto.AutomationResponse, error) {
		return h.service.Pause(c.Request.Context(), c.Param("id"), r)
	})
}

// Resume godoc
// @Summary Resume the published version
// @ID resumePlaybook
// @Tags Playbooks
// @Security ApiKeyAuth
// @Param id path string true "Playbook ID"
// @Param body body dto.VersionedRequest true "Expected version"
// @Success 200 {object} dto.AutomationResponse
// @Router /automations/{id}/resume [post]
func (h *AutomationHandler) Resume(c *gin.Context) {
	h.versioned(c, func(r *dto.VersionedRequest) (*dto.AutomationResponse, error) {
		return h.service.Resume(c.Request.Context(), c.Param("id"), r)
	})
}

// Archive godoc
// @Summary Archive: stop new runs and cancel waiting work; history is kept
// @ID archivePlaybook
// @Tags Playbooks
// @Security ApiKeyAuth
// @Param id path string true "Playbook ID"
// @Param body body dto.VersionedRequest true "Expected version"
// @Success 200 {object} dto.AutomationResponse
// @Router /automations/{id}/archive [post]
func (h *AutomationHandler) Archive(c *gin.Context) {
	h.versioned(c, func(r *dto.VersionedRequest) (*dto.AutomationResponse, error) {
		return h.service.Archive(c.Request.Context(), c.Param("id"), r)
	})
}

// ListRevisions godoc
// @Summary List a Playbook's versions
// @ID listPlaybookRevisions
// @Tags Playbooks
// @Security ApiKeyAuth
// @Param id path string true "Playbook ID"
// @Success 200 {array} automation.Revision
// @Router /automations/{id}/revisions [get]
func (h *AutomationHandler) ListRevisions(c *gin.Context) {
	resp, err := h.service.ListRevisions(c.Request.Context(), c.Param("id"))
	respond(c, http.StatusOK, resp, err)
}

// RestoreRevision godoc
// @Summary Copy an earlier version into the draft
// @ID restorePlaybookRevision
// @Tags Playbooks
// @Security ApiKeyAuth
// @Param id path string true "Playbook ID"
// @Param revision_id path string true "Revision ID"
// @Param body body dto.VersionedRequest true "Expected version"
// @Success 200 {object} dto.AutomationResponse
// @Router /automations/{id}/revisions/{revision_id}/restore [post]
func (h *AutomationHandler) RestoreRevision(c *gin.Context) {
	h.versioned(c, func(r *dto.VersionedRequest) (*dto.AutomationResponse, error) {
		return h.service.RestoreRevision(c.Request.Context(), c.Param("id"), c.Param("revision_id"), r)
	})
}

// Preview godoc
// @Summary Evaluate a version against current records without any effect
// @ID previewPlaybook
// @Tags Playbooks
// @Security ApiKeyAuth
// @Param id path string true "Playbook ID"
// @Param body body dto.PreviewAutomationRequest false "Version and sample size"
// @Success 200 {object} dto.PreviewAutomationResponse
// @Router /automations/{id}/preview [post]
func (h *AutomationHandler) Preview(c *gin.Context) {
	var req dto.PreviewAutomationRequest
	if c.Request.ContentLength > 0 && !bindJSON(c, &req) {
		return
	}
	resp, err := h.service.Preview(c.Request.Context(), c.Param("id"), &req)
	respond(c, http.StatusOK, resp, err)
}

// StartRun godoc
// @Summary Run the published version now
// @ID startPlaybookRun
// @Tags Playbooks
// @Security ApiKeyAuth
// @Param id path string true "Playbook ID"
// @Param body body dto.StartRunRequest false "One record, or a rerun"
// @Success 202 {object} automation.Run
// @Router /automations/{id}/runs [post]
func (h *AutomationHandler) StartRun(c *gin.Context) {
	var req dto.StartRunRequest
	if c.Request.ContentLength > 0 && !bindJSON(c, &req) {
		return
	}
	resp, err := h.service.StartRun(c.Request.Context(), c.Param("id"), &req)
	respond(c, http.StatusAccepted, resp, err)
}

// ListRuns godoc
// @Summary List a Playbook's runs, newest first
// @ID listPlaybookRuns
// @Tags Playbooks
// @Security ApiKeyAuth
// @Param id path string true "Playbook ID"
// @Param outcome query string false "Comma-separated business outcomes"
// @Param limit query int false "Page size"
// @Param offset query int false "Offset"
// @Success 200 {object} dto.ListRunsResponse
// @Router /automations/{id}/runs [get]
func (h *AutomationHandler) ListRuns(c *gin.Context) {
	resp, err := h.service.ListRuns(c.Request.Context(), automation.RunFilter{
		AutomationID: c.Param("id"), Outcomes: listQuery(c, "outcome"),
		Limit: intQuery(c, "limit", 25), Offset: intQuery(c, "offset", 0),
	})
	respond(c, http.StatusOK, resp, err)
}

// Stats godoc
// @Summary Summarise a Playbook's runs and step outcomes
// @ID getPlaybookStats
// @Tags Playbooks
// @Security ApiKeyAuth
// @Param id path string true "Playbook ID"
// @Param days query int false "Days to look back (default 30)"
// @Success 200 {object} dto.AutomationStatsResponse
// @Router /automations/{id}/stats [get]
func (h *AutomationHandler) Stats(c *gin.Context) {
	resp, err := h.service.Stats(c.Request.Context(), c.Param("id"), intQuery(c, "days", 30))
	respond(c, http.StatusOK, resp, err)
}

// GetRun godoc
// @Summary Get a run with per-step counts
// @ID getPlaybookRun
// @Tags Playbooks
// @Security ApiKeyAuth
// @Param run_id path string true "Run ID"
// @Success 200 {object} dto.RunResponse
// @Router /automations/runs/{run_id} [get]
func (h *AutomationHandler) GetRun(c *gin.Context) {
	resp, err := h.service.GetRun(c.Request.Context(), c.Param("run_id"))
	respond(c, http.StatusOK, resp, err)
}

// ListRunResults godoc
// @Summary List a run's step results
// @ID listPlaybookRunResults
// @Tags Playbooks
// @Security ApiKeyAuth
// @Param run_id path string true "Run ID"
// @Param step_id query string false "Step"
// @Param target_id query string false "Record"
// @Param state query string false "Comma-separated states"
// @Param limit query int false "Page size"
// @Param offset query int false "Offset"
// @Success 200 {object} dto.ListResultsResponse
// @Router /automations/runs/{run_id}/results [get]
func (h *AutomationHandler) ListRunResults(c *gin.Context) {
	resp, err := h.service.ListResults(c.Request.Context(), automation.ResultFilter{
		RunID: c.Param("run_id"), StepID: c.Query("step_id"), TargetID: c.Query("target_id"),
		States: listQuery(c, "state"), Limit: intQuery(c, "limit", 50), Offset: intQuery(c, "offset", 0),
	})
	respond(c, http.StatusOK, resp, err)
}

// ListApprovals godoc
// @Summary List reviews and approvals waiting for a decision
// @ID listPlaybookApprovals
// @Tags Playbooks
// @Security ApiKeyAuth
// @Param automation_id query string false "Playbook ID"
// @Param target_id query string false "Record ID"
// @Param limit query int false "Page size"
// @Param offset query int false "Offset"
// @Success 200 {object} dto.ListResultsResponse
// @Router /automations/approvals [get]
func (h *AutomationHandler) ListApprovals(c *gin.Context) {
	resp, err := h.service.ListResults(c.Request.Context(), automation.ResultFilter{
		AutomationID: c.Query("automation_id"), States: []string{automation.ResultWaiting},
		Limit: intQuery(c, "limit", 50), Offset: intQuery(c, "offset", 0),
	})
	respond(c, http.StatusOK, resp, err)
}

// Decide godoc
// @Summary Approve or reject a waiting review or approval
// @ID decidePlaybookStep
// @Tags Playbooks
// @Security ApiKeyAuth
// @Param result_id path string true "Step result ID"
// @Param body body dto.DecideRequest true "Decision"
// @Success 200 {object} dto.StepResultView
// @Failure 409 {object} ierr.ErrorResponse "Already decided or past its deadline"
// @Router /automations/results/{result_id}/decision [post]
func (h *AutomationHandler) Decide(c *gin.Context) {
	var req dto.DecideRequest
	if !bindJSON(c, &req) {
		return
	}
	resp, err := h.service.Decide(c.Request.Context(), c.Param("result_id"), &req)
	respond(c, http.StatusOK, resp, err)
}
