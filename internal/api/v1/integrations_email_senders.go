package v1

import (
	"net/http"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/gin-gonic/gin"
)

// EmailSenderHandler serves the mailboxes the console connects under Integrations.
type EmailSenderHandler struct {
	service service.EmailSenderService
	log     *logger.Logger
}

func NewEmailSenderHandler(service service.EmailSenderService, log *logger.Logger) *EmailSenderHandler {
	return &EmailSenderHandler{service: service, log: log}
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
func (h *EmailSenderHandler) ListEmailSenders(c *gin.Context) {
	resp, err := h.service.ListEmailSenders(c.Request.Context())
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
func (h *EmailSenderHandler) StartEmailSenderOAuth(c *gin.Context) {
	var req dto.StartEmailSenderOAuthRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("Invalid request").Mark(ierr.ErrValidation))
		return
	}
	resp, err := h.service.StartEmailSenderOAuth(c.Request.Context(), &req)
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
func (h *EmailSenderHandler) EmailSenderOAuthCallback(c *gin.Context) {
	redirectURL, err := h.service.EmailSenderOAuthCallback(c.Query("code"), c.Query("state"), c.Query("error"))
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
func (h *EmailSenderHandler) CompleteEmailSenderOAuth(c *gin.Context) {
	var req dto.CompleteEmailSenderOAuthRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("Send the code and state returned by the mailbox provider").Mark(ierr.ErrValidation))
		return
	}
	resp, err := h.service.CompleteEmailSenderOAuth(c.Request.Context(), &req)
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
func (h *EmailSenderHandler) DeleteEmailSender(c *gin.Context) {
	if err := h.service.DeleteEmailSender(c.Request.Context(), c.Param("id")); err != nil {
		c.Error(err)
		return
	}
	c.Status(http.StatusNoContent)
}
