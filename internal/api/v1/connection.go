package v1

import (
	"net/http"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
)

type ConnectionHandler struct {
	service service.ConnectionService
	// mailboxes connects mailboxes, each a Nylas connection, through their provider's sign-in.
	mailboxes service.MailboxService
	log       *logger.Logger
}

func NewConnectionHandler(
	service service.ConnectionService,
	mailboxes service.MailboxService,
	log *logger.Logger,
) *ConnectionHandler {
	return &ConnectionHandler{
		service:   service,
		mailboxes: mailboxes,
		log:       log,
	}
}

func (h *ConnectionHandler) CreateConnection(c *gin.Context) {
	var req dto.CreateConnectionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid request format").
			Mark(ierr.ErrValidation))
		return
	}

	if req.ProviderType == types.SecretProviderNylas {
		// A mailbox is connected through its provider's authorization, which proves the address; see /connections/mailbox/oauth/start.
		c.Error(ierr.NewError("mailbox connections cannot be created directly").
			WithHint("Connect a mailbox from Integrations > Email").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.service.CreateConnection(c.Request.Context(), req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusCreated, resp)
}

func (h *ConnectionHandler) GetConnection(c *gin.Context) {
	id := c.Param("id")

	resp, err := h.service.GetConnection(c.Request.Context(), id)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

func (h *ConnectionHandler) ListConnections(c *gin.Context) {
	var filter types.ConnectionFilter
	if err := c.ShouldBindQuery(&filter); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid filter parameters").
			Mark(ierr.ErrValidation))
		return
	}

	if filter.GetLimit() == 0 {
		filter.Limit = lo.ToPtr(types.GetDefaultFilter().Limit)
	}

	resp, err := h.service.GetConnections(c.Request.Context(), &filter)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

func (h *ConnectionHandler) UpdateConnection(c *gin.Context) {
	id := c.Param("id")

	var req dto.UpdateConnectionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid request format").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.service.UpdateConnection(c.Request.Context(), id, req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

func (h *ConnectionHandler) DeleteConnection(c *gin.Context) {
	id := c.Param("id")

	err := h.service.DeleteConnection(c.Request.Context(), id)
	if err != nil {
		c.Error(err)
		return
	}

	c.Status(http.StatusNoContent)
}

func (h *ConnectionHandler) QueryConnections(c *gin.Context) {
	var filter types.ConnectionFilter
	if err := c.ShouldBindJSON(&filter); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid filter parameters").
			Mark(ierr.ErrValidation))
		return
	}

	if filter.GetLimit() == 0 {
		filter.Limit = lo.ToPtr(types.GetDefaultFilter().Limit)
	}

	resp, err := h.service.GetConnections(c.Request.Context(), &filter)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// StartMailboxOAuth godoc
// @Summary Start a Nylas mailbox connection
// @ID startMailboxOAuth
// @Tags Connections
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "write"
// @Param request body dto.StartMailboxOAuthRequest true "Mailbox provider"
// @Success 200 {object} dto.StartMailboxOAuthResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /connections/mailbox/oauth/start [post]
func (h *ConnectionHandler) StartMailboxOAuth(c *gin.Context) {
	var req dto.StartMailboxOAuthRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("Invalid request").Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.mailboxes.StartOAuth(c.Request.Context(), &req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// CompleteMailboxOAuth connects the mailbox of an authorization this user started.
// @Summary Complete a Nylas mailbox connection
// @ID completeMailboxOAuth
// @Tags Connections
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "write"
// @Param request body dto.CompleteMailboxOAuthRequest true "Code and state returned by Nylas"
// @Success 200 {object} dto.CompleteMailboxOAuthResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid or expired authorization"
// @Failure 403 {object} ierr.ErrorResponse "Authorization started by another session"
// @Router /connections/mailbox/oauth/complete [post]
func (h *ConnectionHandler) CompleteMailboxOAuth(c *gin.Context) {
	var req dto.CompleteMailboxOAuthRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("Send the code and state returned by the mailbox provider").Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.mailboxes.CompleteOAuth(c.Request.Context(), &req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}
