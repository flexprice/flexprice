package v1

import (
	"io"
	"net/http"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/rest/middleware"
	"github.com/gin-gonic/gin"
)

type ReminderHandler struct {
	service service.ReminderService
	log     *logger.Logger
}

func NewReminderHandler(service service.ReminderService, log *logger.Logger) *ReminderHandler {
	return &ReminderHandler{service: service, log: log}
}

// ListReminders godoc
// @Summary List reminder drafts
// @ID listReminderDrafts
// @Description Use when you need the payment reminder of each overdue invoice with its tone, text and status. A reminder nobody acted on is rendered when read and stored nowhere; only edits and decisions are stored. The id of a reminder is its invoice id. The list is paged and nothing is sent. Order: status=approved lists the newest approval first (ties by invoice id); every other list puts the largest remaining balance first (ties by invoice id). Approvals made after as_of are left out of the list and the summary. from and to narrow the list and the summary by due date (invoices without a due date are left out when either is given); The summary (counts per status, totals per currency) follows from, to, currency and q like the board, and ignores status and customer_id so the status tabs count every status; available_currencies lists the currencies of open invoices and of invoices paid in the last 7 days, regardless of filters.
// @Tags Collections
// @Produce json
// @Security ApiKeyAuth
// @x-scope "read"
// @Param status query string false "pending, approved, held or skipped"
// @Param q query string false "Match customer name, email or invoice number"
// @Param customer_id query string false "Customer ID"
// @Param currency query string false "Currency code"
// @Param limit query int false "Page size (1-100, default 15)"
// @Param page query int false "Page number, from 1 (default 1); page times limit may not exceed 5000"
// @Param from query string false "Start of the due date range, YYYY-MM-DD (UTC, inclusive); applies to the list and the summary"
// @Param to query string false "End of the due date range, YYYY-MM-DD (UTC, inclusive); at most 5 years after from"
// @Param as_of query string false "as_of (RFC3339) of an earlier response; within the last 24 hours and not in the future"
// @Success 200 {object} dto.ListRemindersResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Failure 403 {object} ierr.ErrorResponse "Collections is not enabled for this environment"
// @Router /collections/reminders [get]
func (h *ReminderHandler) ListReminders(c *gin.Context) {
	var req dto.ListRemindersRequest
	if err := c.ShouldBindQuery(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("Invalid query parameters").Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.service.List(c.Request.Context(), &req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// GetReminder godoc
// @Summary Get reminder draft
// @ID getReminderDraft
// @Description Use when you need the reminder of one overdue invoice. The id is the invoice id; 404 when the invoice is not open and overdue.
// @Tags Collections
// @Produce json
// @Security ApiKeyAuth
// @x-scope "read"
// @Param id path string true "Invoice ID"
// @Success 200 {object} dto.InvoiceReminderResponse
// @Failure 404 {object} ierr.ErrorResponse "Not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Failure 403 {object} ierr.ErrorResponse "Collections is not enabled for this environment"
// @Router /collections/reminders/{id} [get]
func (h *ReminderHandler) GetReminder(c *gin.Context) {
	resp, err := h.service.Get(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// ListReminderThreads godoc
// @Summary List email conversations for a reminder
// @ID listReminderEmailThreads
// @Tags Collections
// @Produce json
// @Security ApiKeyAuth
// @x-scope "read"
// @Param id path string true "Invoice ID"
// @Success 200 {object} dto.EmailThreadsResponse
// @Failure 403 {object} ierr.ErrorResponse "Collections is not enabled for this environment"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /collections/reminders/{id}/threads [get]
func (h *ReminderHandler) ListReminderThreads(c *gin.Context) {
	resp, err := h.service.ListThreads(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// ReplyToReminderThread godoc
// @Summary Reply to a reminder email thread
// @ID replyToReminderThread
// @Tags Collections
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "write"
// @Param id path string true "Invoice ID"
// @Param thread_id path string true "Email thread ID"
// @Param Idempotency-Key header string false "Stable key for this reply attempt; or idempotency_key in the body"
// @Param request body dto.SendEmailThreadReplyRequest true "Reply text"
// @Success 200 {object} dto.EmailMessageResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Thread not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /collections/reminders/{id}/threads/{thread_id}/messages [post]
func (h *ReminderHandler) ReplyToReminderThread(c *gin.Context) {
	var req dto.SendEmailThreadReplyRequest
	if err := middleware.BindJSONWithLimit(c, &req); err != nil {
		c.Error(ierr.WithError(err).WithHint("Invalid request").Mark(ierr.ErrValidation))
		return
	}
	key := c.GetHeader("Idempotency-Key")
	if key == "" {
		key = req.IdempotencyKey
	}
	resp, err := h.service.ReplyToThread(c.Request.Context(), c.Param("id"), c.Param("thread_id"), key, &req)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// TriageReminderReply godoc
// @Summary Settle a reading of a customer reply
// @ID triageReminderReply
// @Description Use when an operator accepts, edits, rejects or changes the intent of Ferry's reading of a customer reply on an overdue invoice. Accepting or editing a promise_to_pay records the promise (one per tranche), supersedes the invoice's older open promises and holds its pending reminder. With send_reply the settled draft is sent into the reply's thread (or thread_id) after the decision is saved, keyed by the suggestion id so a retry sends it once. 409 when the reading was already settled.
// @Tags Collections
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "write"
// @Param id path string true "Invoice ID"
// @Param request body dto.TriageReplyRequest true "Decision"
// @Success 200 {object} dto.TriageReplyResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 403 {object} ierr.ErrorResponse "Collections is not enabled for this environment"
// @Failure 404 {object} ierr.ErrorResponse "Suggestion not found"
// @Failure 409 {object} ierr.ErrorResponse "The reading was already settled"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /collections/reminders/{id}/triage [post]
func (h *ReminderHandler) TriageReminderReply(c *gin.Context) {
	var req dto.TriageReplyRequest
	if err := middleware.BindJSONWithLimit(c, &req); err != nil {
		c.Error(ierr.WithError(err).WithHint("Invalid request").Mark(ierr.ErrValidation))
		return
	}
	resp, err := h.service.TriageReply(c.Request.Context(), c.Param("id"), &req)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// UpdateCollectionsPromise godoc
// @Summary Date, move or cancel a promise to pay
// @ID updateCollectionsPromise
// @Description Use when a customer's promise to pay needs a date (setting promised_date activates it), moves to another date (the old promise is superseded by a new one, which is returned), or is cancelled (cancel=true; the reminder it held is released when no other promise holds the invoice). 409 when the promise is no longer open.
// @Tags Collections
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "write"
// @Param id path string true "Promise ID"
// @Param request body dto.UpdatePromiseRequest true "New date or cancel"
// @Success 200 {object} dto.PromiseResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 403 {object} ierr.ErrorResponse "Collections is not enabled for this environment"
// @Failure 404 {object} ierr.ErrorResponse "Promise not found"
// @Failure 409 {object} ierr.ErrorResponse "The promise is no longer open"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /collections/promises/{id} [patch]
func (h *ReminderHandler) UpdateCollectionsPromise(c *gin.Context) {
	var req dto.UpdatePromiseRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("Invalid request").Mark(ierr.ErrValidation))
		return
	}
	resp, err := h.service.UpdatePromise(c.Request.Context(), c.Param("id"), &req)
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
func (h *ReminderHandler) ListEmailSenders(c *gin.Context) {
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
func (h *ReminderHandler) StartEmailSenderOAuth(c *gin.Context) {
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
func (h *ReminderHandler) EmailSenderOAuthCallback(c *gin.Context) {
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
func (h *ReminderHandler) CompleteEmailSenderOAuth(c *gin.Context) {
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

// UpdateEmailSender godoc
// @Summary Update a connected email sender
// @ID updateEmailSender
// @Tags Integrations
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "write"
// @Param id path string true "Connection ID"
// @Param request body dto.UpdateEmailSenderRequest true "Purpose and default sender"
// @Success 204
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Sender not found"
// @Router /integrations/email-senders/{id} [patch]
func (h *ReminderHandler) UpdateEmailSender(c *gin.Context) {
	var req dto.UpdateEmailSenderRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("Invalid request").Mark(ierr.ErrValidation))
		return
	}
	if err := h.service.UpdateEmailSender(c.Request.Context(), c.Param("id"), &req); err != nil {
		c.Error(err)
		return
	}
	c.Status(http.StatusNoContent)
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
func (h *ReminderHandler) DeleteEmailSender(c *gin.Context) {
	if err := h.service.DeleteEmailSender(c.Request.Context(), c.Param("id")); err != nil {
		c.Error(err)
		return
	}
	c.Status(http.StatusNoContent)
}

// NylasWebhookChallenge answers the verification GET Nylas sends when the webhook is created.
func (h *ReminderHandler) NylasWebhookChallenge(c *gin.Context) {
	c.Data(http.StatusOK, "text/plain", []byte(c.Query("challenge")))
}

// HandleNylasWebhook records mailbox notifications from Nylas: replies to dunning emails and expired grants.
// One URL per deployment serves every tenant; the signature is checked against the deployment's webhook secret.
func (h *ReminderHandler) HandleNylasWebhook(c *gin.Context) {
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.Error(ierr.WithError(err).WithHint("Failed to read request body").Mark(ierr.ErrValidation))
		return
	}
	if err := h.service.HandleNylasWebhook(c.Request.Context(), body, c.Request.Header); err != nil {
		c.Error(err)
		return
	}
	c.Status(http.StatusOK)
}

// UpdateReminder godoc
// @Summary Update reminder
// @ID updateReminderDraft
// @Description Use when you need to approve, hold, skip or reopen (status pending) a reminder, edit its tone, subject or body, or both at once. The request decides: status is pending, approved, held or skipped (omit it to keep the current one); status_reason is required for held and optional for skipped. A tone change rewrites subject and body from that tone's template, then a subject or body in the same request is applied on top. Allowed moves: pending to approved, held or skipped; held to pending, approved or skipped; approved or skipped to pending. Mail can only be edited while pending or held. Where emails are on for the environment, approving queues the email and fails with 400 when the customer has no email address (customer_email is empty and no contact person lists invoice_payment_reminder in email_types) or the tenant has no reply-to email; where emails are off, approving only records the decision.
// @Tags Collections
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "write"
// @Param id path string true "Invoice ID"
// @Param request body dto.UpdateReminderRequest true "Target status and/or mail changes"
// @Success 200 {object} dto.InvoiceReminderResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Invoice is not open and overdue"
// @Failure 409 {object} ierr.ErrorResponse "Not allowed in the reminder's status, or changed by someone else"
// @Failure 403 {object} ierr.ErrorResponse "Collections is not enabled for this environment"
// @Router /collections/reminders/update/{id} [put]
func (h *ReminderHandler) UpdateReminder(c *gin.Context) {
	var req dto.UpdateReminderRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("Invalid request format").Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.service.UpdateReminder(c.Request.Context(), c.Param("id"), &req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// BulkUpdateReminders godoc
// @Summary Update reminders in bulk
// @ID bulkUpdateReminderDrafts
// @Description Use when you want to apply one status (and optionally tone) change to up to 200 invoices at once, with the same rules as updating one reminder. Subject and body are not allowed. All or nothing: if any invoice cannot take the change (unknown or not overdue, a change not legal for its status, someone changed it meanwhile, or, where emails are on, an approval for a customer without an email address), the request fails and no invoice changes. The error details name the invoice. Approving queues each email for the dispatcher.
// @Tags Collections
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "write"
// @Param request body dto.BulkUpdateRemindersRequest true "Invoice IDs and the change"
// @Success 200 {object} dto.BulkUpdateRemindersResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "An invoice was not found"
// @Failure 409 {object} ierr.ErrorResponse "An invoice cannot take the change or was changed meanwhile"
// @Failure 403 {object} ierr.ErrorResponse "Collections is not enabled for this environment"
// @Router /collections/reminders/bulk-update [put]
func (h *ReminderHandler) BulkUpdateReminders(c *gin.Context) {
	var req dto.BulkUpdateRemindersRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("Invalid request format").Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.service.BulkUpdateReminders(c.Request.Context(), &req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}
