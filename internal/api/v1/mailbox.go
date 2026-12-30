package v1

import (
	"net/http"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/gin-gonic/gin"
)

// MailboxHandler connects mailboxes, each a Nylas connection, through their provider's sign-in.
type MailboxHandler struct {
	service service.MailboxService
	log     *logger.Logger
}

func NewMailboxHandler(service service.MailboxService, log *logger.Logger) *MailboxHandler {
	return &MailboxHandler{
		service: service,
		log:     log,
	}
}

// StartOAuth godoc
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
func (h *MailboxHandler) StartOAuth(c *gin.Context) {
	var req dto.StartMailboxOAuthRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("Invalid request").Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.service.StartOAuth(c.Request.Context(), &req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// CompleteOAuth connects the mailbox of an authorization this user started.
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
func (h *MailboxHandler) CompleteOAuth(c *gin.Context) {
	var req dto.CompleteMailboxOAuthRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("Send the code and state returned by the mailbox provider").Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.service.CompleteOAuth(c.Request.Context(), &req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}
