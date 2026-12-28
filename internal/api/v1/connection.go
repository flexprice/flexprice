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
	// emailSenders connects mailboxes, each a Nylas connection, through their provider's sign-in.
	emailSenders service.EmailSenderService
	log          *logger.Logger
}

func NewConnectionHandler(
	service service.ConnectionService,
	emailSenders service.EmailSenderService,
	log *logger.Logger,
) *ConnectionHandler {
	return &ConnectionHandler{
		service:      service,
		emailSenders: emailSenders,
		log:          log,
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
		// A mailbox is connected through its provider's authorization, which proves the address; see /integrations/email-senders.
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

// ListEmailSenders godoc
// @Summary List connected email senders
// @ID listEmailSenders
// @Tags Integrations
// @Produce json
// @Security ApiKeyAuth
// @x-scope "read"
// @Success 200 {object} dto.ListEmailSendersResponse
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /integrations/email-senders [get]
func (h *ConnectionHandler) ListEmailSenders(c *gin.Context) {
	resp, err := h.emailSenders.ListEmailSenders(c.Request.Context())
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// StartEmailSenderOAuth godoc
// @Summary Start a Nylas mailbox connection
// @ID startEmailSenderOAuth
// @Tags Integrations
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "write"
// @Param request body dto.StartEmailSenderOAuthRequest true "Mailbox provider"
// @Success 200 {object} dto.StartEmailSenderOAuthResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /integrations/email-senders/oauth/start [post]
func (h *ConnectionHandler) StartEmailSenderOAuth(c *gin.Context) {
	var req dto.StartEmailSenderOAuthRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("Invalid request").Mark(ierr.ErrValidation))
		return
	}
	resp, err := h.emailSenders.StartEmailSenderOAuth(c.Request.Context(), &req)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// EmailSenderOAuthCallback handles the Nylas Hosted OAuth redirect by handing the code to the console.
// @Summary Return from Nylas mailbox authorization
// @ID emailSenderOAuthCallback
// @Tags Integrations
// @Produce plain
// @Param code query string false "Nylas authorization code"
// @Param state query string true "Signed connection state"
// @Param error query string false "Provider error when authorization was declined"
// @Success 302 {string} string "Redirects to the console Integrations page"
// @Router /integrations/email-senders/oauth/callback [get]
func (h *ConnectionHandler) EmailSenderOAuthCallback(c *gin.Context) {
	redirectURL, err := h.emailSenders.EmailSenderOAuthCallback(c.Query("code"), c.Query("state"), c.Query("error"))
	if err != nil {
		c.Error(err)
		return
	}
	c.Redirect(http.StatusFound, redirectURL)
}

// CompleteEmailSenderOAuth connects the mailbox of an authorization this user started.
// @Summary Complete a Nylas mailbox connection
// @ID completeEmailSenderOAuth
// @Tags Integrations
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "write"
// @Param request body dto.CompleteEmailSenderOAuthRequest true "Code and state returned by Nylas"
// @Success 200 {object} dto.CompleteEmailSenderOAuthResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid or expired authorization"
// @Failure 403 {object} ierr.ErrorResponse "Authorization started by another session"
// @Router /integrations/email-senders/oauth/complete [post]
func (h *ConnectionHandler) CompleteEmailSenderOAuth(c *gin.Context) {
	var req dto.CompleteEmailSenderOAuthRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("Send the code and state returned by the mailbox provider").Mark(ierr.ErrValidation))
		return
	}
	resp, err := h.emailSenders.CompleteEmailSenderOAuth(c.Request.Context(), &req)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// DeleteEmailSender godoc
// @Summary Disconnect an email sender
// @ID deleteEmailSender
// @Tags Integrations
// @Produce json
// @Security ApiKeyAuth
// @x-scope "write"
// @Param id path string true "Connection ID"
// @Success 204
// @Failure 404 {object} ierr.ErrorResponse "Sender not found"
// @Router /integrations/email-senders/{id} [delete]
func (h *ConnectionHandler) DeleteEmailSender(c *gin.Context) {
	if err := h.emailSenders.DeleteEmailSender(c.Request.Context(), c.Param("id")); err != nil {
		c.Error(err)
		return
	}
	c.Status(http.StatusNoContent)
}
