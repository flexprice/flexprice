package v1

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/ee/service/collections"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
)

type PlaybookHandler struct {
	playbooks collections.PlaybookService
	dunning   collections.DunningService
	log       *logger.Logger
}

func NewPlaybookHandler(playbooks collections.PlaybookService, dunning collections.DunningService, log *logger.Logger) *PlaybookHandler {
	return &PlaybookHandler{
		playbooks: playbooks,
		dunning:   dunning,
		log:       log,
	}
}

// ListPlaybooks godoc
// @Summary List Playbooks
// @ID listPlaybooks
// @Description Use when you need the environment's Dunning Playbooks in match order: an overdue invoice runs the first enabled Playbook whose conditions it meets, and the locked catch-all (is_default) is always last. The first read creates the catch-all. Each Playbook carries its current config and stats: in_progress is how many invoices it is chasing now, and recovered_30d is what invoices it chased paid in the last 30 days, per currency, counting a payment only when the Playbook sent a step in the 30 days before it.
// @Tags Playbooks
// @Produce json
// @Security ApiKeyAuth
// @x-scope "read"
// @Param limit query int false "Page size (default 50)"
// @Param offset query int false "Offset"
// @Success 200 {object} dto.ListPlaybooksResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 403 {object} ierr.ErrorResponse "Collections is not enabled for this environment"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /playbooks [get]
func (h *PlaybookHandler) ListPlaybooks(c *gin.Context) {
	filter := types.NewDefaultQueryFilter()
	if err := c.ShouldBindQuery(filter); err != nil {
		c.Error(ierr.WithError(err).WithHint("Invalid query parameters").Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.playbooks.ListPlaybooks(c.Request.Context(), filter)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// CreatePlaybook godoc
// @Summary Create Playbook
// @ID createPlaybook
// @Description Use when adding a Dunning Playbook. It goes just above the catch-all; reorder to move it. The config is validated and stored as version 1; an environment can have at most 50 Playbooks.
// @Tags Playbooks
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "write"
// @Param request body dto.CreatePlaybookRequest true "Name, config and whether it is on"
// @Success 201 {object} dto.PlaybookResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request or config"
// @Failure 403 {object} ierr.ErrorResponse "Collections is not enabled for this environment"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /playbooks [post]
func (h *PlaybookHandler) CreatePlaybook(c *gin.Context) {
	var req dto.CreatePlaybookRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("Invalid request format").Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.playbooks.CreatePlaybook(c.Request.Context(), req)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusCreated, resp)
}

// GetPlaybook godoc
// @Summary Get Playbook
// @ID getPlaybook
// @Description Use when you need one Playbook with its current config and stats.
// @Tags Playbooks
// @Produce json
// @Security ApiKeyAuth
// @x-scope "read"
// @Param id path string true "Playbook ID"
// @Success 200 {object} dto.PlaybookResponse
// @Failure 403 {object} ierr.ErrorResponse "Collections is not enabled for this environment"
// @Failure 404 {object} ierr.ErrorResponse "Playbook not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /playbooks/{id} [get]
func (h *PlaybookHandler) GetPlaybook(c *gin.Context) {
	resp, err := h.playbooks.GetPlaybook(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// UpdatePlaybook godoc
// @Summary Update Playbook
// @ID updatePlaybook
// @Description Use when renaming a Playbook, switching it on or off ({"enabled": false}), or changing its config. A config saves a new immutable version; invoices already running keep the version they started with. Renaming or switching on or off saves no version. The catch-all can be renamed and its steps changed, but it can't have conditions or be switched off.
// @Tags Playbooks
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "write"
// @Param id path string true "Playbook ID"
// @Param request body dto.UpdatePlaybookRequest true "Fields to change"
// @Success 200 {object} dto.PlaybookResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request or config"
// @Failure 403 {object} ierr.ErrorResponse "Collections is not enabled for this environment"
// @Failure 404 {object} ierr.ErrorResponse "Playbook not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /playbooks/{id} [patch]
func (h *PlaybookHandler) UpdatePlaybook(c *gin.Context) {
	var req dto.UpdatePlaybookRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("Invalid request format").Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.playbooks.UpdatePlaybook(c.Request.Context(), c.Param("id"), req)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// DeletePlaybook godoc
// @Summary Delete Playbook
// @ID deletePlaybook
// @Description Use when removing a Playbook. Invoices it is already chasing keep running it; new overdue invoices skip it. The catch-all can't be deleted.
// @Tags Playbooks
// @Produce json
// @Security ApiKeyAuth
// @x-scope "delete"
// @Param id path string true "Playbook ID"
// @Success 204
// @Failure 400 {object} ierr.ErrorResponse "The catch-all can't be deleted"
// @Failure 403 {object} ierr.ErrorResponse "Collections is not enabled for this environment"
// @Failure 404 {object} ierr.ErrorResponse "Playbook not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /playbooks/{id} [delete]
func (h *PlaybookHandler) DeletePlaybook(c *gin.Context) {
	if err := h.playbooks.DeletePlaybook(c.Request.Context(), c.Param("id")); err != nil {
		c.Error(err)
		return
	}
	c.Status(http.StatusNoContent)
}

// ReorderPlaybooks godoc
// @Summary Reorder Playbooks
// @ID reorderPlaybooks
// @Description Use when changing the match order. ids lists every Playbook except the catch-all exactly once, first match first; the catch-all stays last. Invoices already running keep their Playbook. Returns every Playbook in the new order.
// @Tags Playbooks
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "write"
// @Param request body dto.ReorderPlaybooksRequest true "Playbook ids in match order, without the catch-all"
// @Success 200 {object} dto.ListPlaybooksResponse
// @Failure 400 {object} ierr.ErrorResponse "ids is not every Playbook except the catch-all"
// @Failure 403 {object} ierr.ErrorResponse "Collections is not enabled for this environment"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /playbooks/reorder [put]
func (h *PlaybookHandler) ReorderPlaybooks(c *gin.Context) {
	var req dto.ReorderPlaybooksRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("Invalid request format").Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.playbooks.ReorderPlaybooks(c.Request.Context(), req)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// PreviewPlaybook godoc
// @Summary Preview Playbook
// @ID previewPlaybook
// @Description Use when showing what a draft config would do before saving it. Nothing is written. matched_invoices is the open overdue invoices (up to 200, largest balance first) whose first matching Playbook would be the draft, placed where playbook_id sits in the match order, or just above the catch-all when playbook_id is omitted. timelines simulates the run for an invoice going overdue today (UTC) under each sample scenario (none, promise_kept, promise_missed, keeps_promising, dispute), or only the one given; every staged step is treated as approved when due.
// @Tags Playbooks
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "read"
// @Param request body dto.PreviewPlaybookRequest true "Draft config and an optional scenario"
// @Success 200 {object} dto.PreviewPlaybookResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request or config"
// @Failure 403 {object} ierr.ErrorResponse "Collections is not enabled for this environment"
// @Failure 404 {object} ierr.ErrorResponse "playbook_id not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /playbooks/preview [post]
func (h *PlaybookHandler) PreviewPlaybook(c *gin.Context) {
	var req dto.PreviewPlaybookRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("Invalid request format").Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.playbooks.PreviewPlaybook(c.Request.Context(), req)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// GetInvoiceDunning godoc
// @Summary Get invoice Dunning run
// @ID getInvoiceDunning
// @Description Use when you need what an overdue invoice's running Playbook does next: next.kind is wait, step, hold_end, stop or done with next.at; plus the active promise hold, promises used of the limit, pauses and the step waiting for a decision. 404 when the invoice has no running Dunning run.
// @Tags Playbooks
// @Produce json
// @Security ApiKeyAuth
// @x-scope "read"
// @Param id path string true "Invoice ID"
// @Success 200 {object} dto.InvoiceDunningResponse
// @Failure 403 {object} ierr.ErrorResponse "Collections is not enabled for this environment"
// @Failure 404 {object} ierr.ErrorResponse "Invoice not found or no running Dunning run"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /invoices/{id}/dunning [get]
func (h *PlaybookHandler) GetInvoiceDunning(c *gin.Context) {
	resp, err := h.dunning.GetInvoiceDunning(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// RecordInvoicePromise godoc
// @Summary Record promise to pay
// @ID recordInvoicePromise
// @Description Use when a customer promised to pay an overdue invoice, for example on a call. The running Playbook decides: accepted holds reminders until the promised date plus grace days; needs_approval stores nothing, so send it again with approved true; review stores it past the promise limit and holds nothing. 404 when the invoice has no running Dunning run.
// @Tags Playbooks
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "write"
// @Param id path string true "Invoice ID"
// @Param request body dto.RecordPromiseRequest true "Promise"
// @Success 200 {object} dto.RecordPromiseResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request, or the run ended"
// @Failure 403 {object} ierr.ErrorResponse "Collections is not enabled for this environment"
// @Failure 404 {object} ierr.ErrorResponse "Invoice not found or no running Dunning run"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /invoices/{id}/dunning/promises [post]
func (h *PlaybookHandler) RecordInvoicePromise(c *gin.Context) {
	var req dto.RecordPromiseRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("Invalid request format").Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.dunning.RecordPromise(c.Request.Context(), c.Param("id"), &req)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}
