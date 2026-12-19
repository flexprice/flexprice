package v1

import (
	"errors"
	"io"
	"net/http"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/temporal/models"
	invoiceModels "github.com/flexprice/flexprice/internal/temporal/models/invoice"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
)

type InvoiceHandler struct {
	invoiceService service.InvoiceService
	config         *config.Configuration
	logger         *logger.Logger
}

func NewInvoiceHandler(invoiceService service.InvoiceService, cfg *config.Configuration, logger *logger.Logger) *InvoiceHandler {
	return &InvoiceHandler{
		invoiceService: invoiceService,
		config:         cfg,
		logger:         logger,
	}
}

// CreateOneOffInvoice godoc
// @Summary Create one-off invoice
// @ID createInvoice
// @Description Use when creating a manual or one-off invoice (e.g. custom charge or non-recurring billing). Invoice is created in draft; finalize when ready.
// @Description Pass a `checkout` object to gate the invoice behind a hosted payment session: the invoice stays DRAFT with no invoice number, and the response carries `checkout_session.payment_action.url` for the customer to pay. It finalizes only when the payment webhook lands; if the session expires the invoice is voided and archived. Poll `GET /checkout/sessions/{id}` until `terminal` is true. One-off invoices only.
// @Tags Invoices
// @Accept json
// @Security ApiKeyAuth
// @Produce json
// @Param invoice body dto.CreateInvoiceRequest true "Invoice details"
// @Success 201 {object} dto.InvoiceResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /invoices [post]
func (h *InvoiceHandler) CreateOneOffInvoice(c *gin.Context) {
	var req dto.CreateInvoiceRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		h.logger.Error(c.Request.Context(), "failed to bind request", "error", err)
		c.Error(ierr.WithError(err).WithHint("invalid request").Mark(ierr.ErrValidation))
		return
	}

	if err := req.ValidateClientMetadata(); err != nil {
		c.Error(err)
		return
	}

	invoice, err := h.invoiceService.CreateOneOffInvoice(c.Request.Context(), req)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to create invoice", "error", err)
		c.Error(err)
		return
	}

	c.JSON(http.StatusCreated, invoice)
}

// GetInvoice godoc
// @Summary Get invoice
// @ID getInvoice
// @Description Use when loading an invoice for display or editing (e.g. portal or reconciliation). Supports group_by for usage breakdown and force_runtime_recalculation.
// @Tags Invoices
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Invoice ID"
// @Param expand_by_source query bool false "Include source-level price breakdown for usage line items (legacy)"
// @Param group_by query []string false "Group usage breakdown by specified fields (e.g., source, feature_id, properties.org_id)"
// @Param expand query string false "Comma-separated related fields to include. Supports 'tax_applied.tax_rate' to attach rate details to each applied tax."
// @Success 200 {object} dto.InvoiceResponse
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /invoices/{id} [get]
func (h *InvoiceHandler) GetInvoice(c *gin.Context) {
	id := c.Param("id")
	if id == "" {
		c.Error(ierr.NewError("invalid invoice id").Mark(ierr.ErrValidation))
		return
	}

	groupByParams := c.QueryArray("group_by")

	forceRuntimeRecalculation := c.Query("force_runtime_recalculation") == "true"

	// Use the new service method that handles breakdown logic internally
	req := dto.GetInvoiceWithBreakdownRequest{
		ID:                        id,
		GroupBy:                   groupByParams,
		ForceRuntimeRecalculation: forceRuntimeRecalculation,
		Expand:                    c.Query("expand"),
	}

	invoice, err := h.invoiceService.GetInvoiceWithBreakdown(c.Request.Context(), req)
	if err != nil {
		c.Error(err)
		return
	}
	if err := h.invoiceService.WithHostedInvoiceURLs(c.Request.Context(), invoice); err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, invoice)
}

func (h *InvoiceHandler) ListInvoices(c *gin.Context) {
	var filter types.InvoiceFilter
	if err := c.ShouldBindQuery(&filter); err != nil {
		h.logger.Error(c.Request.Context(), "Failed to bind query parameters", "error", err)
		c.Error(ierr.WithError(err).WithHint("invalid query parameters").Mark(ierr.ErrValidation))
		return
	}

	if filter.GetLimit() == 0 {
		filter.Limit = lo.ToPtr(types.GetDefaultFilter().Limit)
	}

	// Validate filter
	if err := filter.Validate(); err != nil {
		h.logger.Error(c.Request.Context(), "Invalid filter parameters", "error", err)
		c.Error(ierr.WithError(err).WithHint("invalid filter parameters").Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.invoiceService.ListInvoices(c.Request.Context(), &filter)
	if err != nil {
		h.logger.Error(c.Request.Context(), "Failed to list invoices", "error", err)
		c.Error(err)
		return
	}
	if err := h.invoiceService.WithHostedInvoiceURLs(c.Request.Context(), resp.Items...); err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// FinalizeInvoice godoc
// @Summary Finalize invoice
// @ID finalizeInvoice
// @Description Use when locking an invoice for payment (e.g. after review). Once finalized, line items are locked; invoice can be paid or voided.
// @Tags Invoices
// @x-scope "delete"
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Invoice ID"
// @Success 200 {object} dto.SuccessResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /invoices/{id}/finalize [post]
func (h *InvoiceHandler) FinalizeInvoice(c *gin.Context) {
	id := c.Param("id")
	if id == "" {
		c.Error(ierr.NewError("invalid invoice id").Mark(ierr.ErrValidation))
		return
	}

	if err := h.invoiceService.FinalizeInvoice(c.Request.Context(), id, dto.FinalizeInvoiceRequest{}); err != nil {
		h.logger.Error(c.Request.Context(), "failed to finalize invoice", "error", err, "invoice_id", id)
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "invoice finalized successfully"})
}

// ComputeInvoice godoc
// @Summary Compute invoice
// @ID computeInvoice
// @Description Use when a draft or skipped invoice needs its line items, discounts and totals brought up to date (e.g. after usage or subscription changes, before finalizing). Only draft or skipped invoices can be computed; any other status returns a validation error. Only subscription invoices are recomputed from current usage and prices: a one-off or credit invoice keeps its existing line items and amounts, and the compute still reports success. The invoice is not finalized and no payment is attempted. When a renewal invoice ends up skipped, the compute also tries to release the new period's held credit grants. This is best effort: if the release fails, the error is logged, the compute still succeeds and the grants can stay pending, so a successful compute does not confirm that they were applied.
// @Description By default the compute runs asynchronously: the response is 202 with workflow_id, run_id and message, and it confirms only that the workflow started, so fetch the invoice afterwards to see the result. Pass sync=true to compute within the request and get 200 with the invoice and a skipped flag.
// @Tags Invoices
// @Produce json
// @Security ApiKeyAuth
// @x-scope "write"
// @Param id path string true "Invoice ID"
// @Param sync query bool false "Compute within the request and return the invoice (default: false, runs asynchronously)"
// @Success 200 {object} dto.ComputeInvoiceResponse "Computed within the request (sync=true)"
// @Success 202 {object} models.TemporalWorkflowResult "Compute workflow started"
// @Failure 400 {object} ierr.ErrorResponse "Invalid request or invoice not in draft or skipped status"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /invoices/{id}/compute [post]
func (h *InvoiceHandler) ComputeInvoice(c *gin.Context) {
	id := c.Param("id")
	if id == "" {
		c.Error(ierr.NewError("invalid invoice id").Mark(ierr.ErrValidation))
		return
	}

	ctx := c.Request.Context()
	existing, err := h.invoiceService.GetInvoice(ctx, id)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to get invoice for compute", "error", err, "invoice_id", id)
		c.Error(err)
		return
	}
	if existing.InvoiceStatus != types.InvoiceStatusDraft && existing.InvoiceStatus != types.InvoiceStatusSkipped {
		c.Error(ierr.NewError("invoice is not in draft or skipped status").
			WithHint("Only draft or skipped invoices can be computed").
			WithReportableDetails(map[string]interface{}{
				"invoice_id":     id,
				"current_status": existing.InvoiceStatus.String(),
			}).
			Mark(ierr.ErrValidation))
		return
	}

	syncMode := c.Query("sync") == "true"

	// Try Temporal workflow execution
	temporalSvc := temporalservice.GetGlobalTemporalService()
	if temporalSvc != nil {
		workflowInput := invoiceModels.ComputeInvoiceWorkflowInput{
			InvoiceID: id,
		}

		if syncMode {
			// Synchronous: execute workflow and wait for result
			_, skipped, err := h.invoiceService.ComputeInvoice(ctx, id, nil)
			if err != nil {
				h.logger.Error(c.Request.Context(), "failed to compute invoice", "error", err, "invoice_id", id)
				c.Error(err)
				return
			}

			// Fetch the updated invoice to return
			invoice, err := h.invoiceService.GetInvoice(ctx, id)
			if err != nil {
				h.logger.Error(c.Request.Context(), "failed to get invoice after compute", "error", err, "invoice_id", id)
				c.Error(err)
				return
			}

			c.JSON(http.StatusOK, dto.ComputeInvoiceResponse{
				Invoice: invoice,
				Skipped: skipped,
			})
			return
		}

		// Async mode (default): start workflow and return workflow ID
		workflowRun, err := temporalSvc.ExecuteWorkflow(ctx, types.TemporalComputeInvoiceWorkflow, workflowInput)
		if err != nil {
			h.logger.Error(c.Request.Context(), "failed to start compute invoice workflow", "error", err, "invoice_id", id)
			c.Error(err)
			return
		}

		c.JSON(http.StatusAccepted, models.TemporalWorkflowResult{
			Message:    "compute invoice workflow started",
			WorkflowID: workflowRun.GetID(),
			RunID:      workflowRun.GetRunID(),
		})
		return
	}

	// Fallback: no Temporal available, call service directly (always sync)
	var reqPtr *dto.InvoiceComputeRequest
	var body dto.InvoiceComputeRequest
	if err := c.ShouldBindJSON(&body); err != nil {
		if errors.Is(err, io.EOF) {
			reqPtr = nil
		} else {
			h.logger.Error(c.Request.Context(), "failed to bind compute request", "error", err, "invoice_id", id)
			c.Error(ierr.WithError(err).WithHint("invalid request").Mark(ierr.ErrValidation))
			return
		}
	} else {
		reqPtr = &body
	}

	_, skipped, err := h.invoiceService.ComputeInvoice(ctx, id, reqPtr)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to compute invoice", "error", err, "invoice_id", id)
		c.Error(err)
		return
	}

	invoice, err := h.invoiceService.GetInvoice(ctx, id)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to get invoice after compute", "error", err, "invoice_id", id)
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, dto.ComputeInvoiceResponse{
		Invoice: invoice,
		Skipped: skipped,
	})
}

// VoidInvoice godoc
// @Summary Void invoice
// @ID voidInvoice
// @Description Use when cancelling an invoice (e.g. order cancelled or duplicate). Only unpaid invoices can be voided.
// @Tags Invoices
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Invoice ID"
// @Success 200 {object} dto.SuccessResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /invoices/{id}/void [post]
func (h *InvoiceHandler) VoidInvoice(c *gin.Context) {
	id := c.Param("id")
	var req dto.InvoiceVoidRequest

	if id == "" {
		c.Error(ierr.NewError("invalid invoice id").Mark(ierr.ErrValidation))
		return
	}

	// This will handle empty body gracefully and only bind if there's valid JSON
	if err := c.ShouldBindJSON(&req); err != nil {
		// Check if it's actually an EOF error (empty body)
		if err == io.EOF {
			// Empty body is fine, use zero value
			req = dto.InvoiceVoidRequest{}
		} else {
			h.logger.Error(c.Request.Context(), "Failed to parse request body", "error", err)
			c.Error(ierr.WithError(err).WithHint("failed to parse request body").Mark(ierr.ErrValidation))
			return
		}
	}

	if _, err := h.invoiceService.VoidInvoice(c.Request.Context(), id, req); err != nil {
		h.logger.Error(c.Request.Context(), "failed to void invoice", "error", err, "invoice_id", id)
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "invoice voided successfully"})
}

// RecalculateInvoice godoc
// @Summary Recalculate invoice (voided invoice)
// @ID recalculateInvoice
// @Description Starts an async workflow that creates a fresh replacement invoice for a voided SUBSCRIPTION invoice (same billing period). Returns workflow_id and run_id; poll workflow status or GET the new invoice via recalculated_invoice_id after completion.
// @Tags Invoices
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Invoice ID"
// @Success 202 {object} models.TemporalWorkflowResult
// @Failure 400 {object} ierr.ErrorResponse "Invalid request or invoice already recalculated"
// @Failure 404 {object} ierr.ErrorResponse "Invoice not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /invoices/{id}/recalculate [post]
func (h *InvoiceHandler) RecalculateInvoice(c *gin.Context) {
	id := c.Param("id")
	if id == "" {
		c.Error(ierr.NewError("invalid invoice id").Mark(ierr.ErrValidation))
		return
	}

	temporalSvc := temporalservice.GetGlobalTemporalService()
	if temporalSvc == nil {
		h.logger.Info(c.Request.Context(), "temporal service not available for recalculate invoice", "invoice_id", id)
		c.Error(ierr.NewError("temporal service not available").
			WithHint("Try again later.").
			Mark(ierr.ErrServiceUnavailable))
		return
	}

	ctx := c.Request.Context()
	workflowInput := invoiceModels.RecalculateInvoiceWorkflowInput{
		InvoiceID:     id,
		TenantID:      types.GetTenantID(ctx),
		EnvironmentID: types.GetEnvironmentID(ctx),
		UserID:        types.GetUserID(ctx),
	}

	workflowRun, err := temporalSvc.ExecuteWorkflow(ctx, types.TemporalRecalculateInvoiceWorkflow, workflowInput)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to start recalculate invoice workflow", "error", err, "invoice_id", id)
		c.Error(err)
		return
	}

	c.JSON(http.StatusAccepted, models.TemporalWorkflowResult{
		Message:    "recalculate invoice workflow started",
		WorkflowID: workflowRun.GetID(),
		RunID:      workflowRun.GetRunID(),
	})
}

func (h *InvoiceHandler) TriggerFinalizeDraftInvoiceWorkflow(c *gin.Context) {
	invoiceID := c.Param("invoice_id")
	if invoiceID == "" {
		c.Error(ierr.NewError("invoice_id is required").
			WithHint("Please provide a valid invoice ID").
			Mark(ierr.ErrValidation))
		return
	}

	ctx := c.Request.Context()
	inv, err := h.invoiceService.GetInvoice(ctx, invoiceID)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to load invoice for finalize draft workflow", "error", err, "invoice_id", invoiceID)
		c.Error(err)
		return
	}
	if inv.InvoiceStatus != types.InvoiceStatusDraft {
		c.Error(ierr.NewError("invoice must be in draft status to trigger finalize draft workflow").
			WithHintf("Current status is %s", inv.InvoiceStatus).
			Mark(ierr.ErrValidation))
		return
	}

	temporalSvc := temporalservice.GetGlobalTemporalService()
	if temporalSvc == nil {
		h.logger.Error(c.Request.Context(), "temporal service not available for finalize draft invoice", "invoice_id", invoiceID, "error", err)
		c.Error(ierr.NewError("temporal service not available").
			WithHint("Try again later.").
			Mark(ierr.ErrServiceUnavailable))
		return
	}

	workflowInput := invoiceModels.ProcessInvoiceWorkflowInput{
		InvoiceID:     invoiceID,
		TenantID:      types.GetTenantID(ctx),
		EnvironmentID: types.GetEnvironmentID(ctx),
		UserID:        types.GetUserID(ctx),
	}

	workflowRun, err := temporalSvc.ExecuteWorkflow(ctx, types.TemporalFinalizeDraftInvoiceWorkflow, workflowInput)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to start finalize draft invoice workflow", "error", err, "invoice_id", invoiceID)
		c.Error(err)
		return
	}

	c.JSON(http.StatusAccepted, models.TemporalWorkflowResult{
		Message:    "finalize draft invoice workflow started",
		WorkflowID: workflowRun.GetID(),
		RunID:      workflowRun.GetRunID(),
	})
}

// UpdatePaymentStatus godoc
// @Summary Update invoice payment status
// @ID updateInvoicePaymentStatus
// @Description Use when reconciling payment status from an external gateway or manual entry (e.g. mark paid after bank confirmation).
// @Tags Invoices
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Invoice ID"
// @Param request body dto.UpdatePaymentStatusRequest true "Payment Status Update Request"
// @Success 200 {object} dto.InvoiceResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /invoices/{id}/payment [put]
func (h *InvoiceHandler) UpdatePaymentStatus(c *gin.Context) {
	id := c.Param("id")
	var req dto.UpdatePaymentStatusRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		h.logger.Error(c.Request.Context(), "Failed to bind request body", "error", err)
		c.Error(ierr.WithError(err).WithHint("failed to bind request body").Mark(ierr.ErrValidation))
		return
	}

	if err := h.invoiceService.UpdatePaymentStatus(c.Request.Context(), id, req.PaymentStatus, req.Amount); err != nil {
		if errors.Is(err, ierr.ErrNotFound) {
			c.Error(ierr.WithError(err).WithHint("invoice not found").Mark(ierr.ErrNotFound))
			return
		}
		if errors.Is(err, ierr.ErrValidation) {
			c.Error(ierr.WithError(err).WithHint("invalid request").Mark(ierr.ErrValidation))
			return
		}
		h.logger.Error(c.Request.Context(), "Failed to update invoice payment status",
			"invoice_id", id,
			"payment_status", req.PaymentStatus,
			"error", err,
		)
		c.Error(err)
		return
	}

	// Get updated invoice
	resp, err := h.invoiceService.GetInvoice(c.Request.Context(), id)
	if err != nil {
		h.logger.Error(c.Request.Context(), "Failed to get updated invoice",
			"invoice_id", id,
			"error", err,
		)
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// GetPreviewInvoice godoc
// @Summary Get invoice preview
// @ID getInvoicePreview
// @Description Use when showing a customer what they will be charged (e.g. preview before checkout or plan change). No invoice is created.
// @Tags Invoices
// @x-scope "read"
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param request body dto.GetPreviewInvoiceRequest true "Preview Invoice Request"
// @Success 200 {object} dto.InvoiceResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /invoices/preview [post]
func (h *InvoiceHandler) GetPreviewInvoice(c *gin.Context) {
	var req dto.GetPreviewInvoiceRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		h.logger.Error(c.Request.Context(), "Failed to bind request body", "error", err)
		c.Error(ierr.WithError(err).WithHint("failed to bind request body").Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.invoiceService.GetPreviewInvoice(c.Request.Context(), req)
	if err != nil {
		h.logger.Error(c.Request.Context(), "Failed to get preview invoice", "error", err)
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

func (h *InvoiceHandler) GetInternalPreviewInvoice(c *gin.Context) {
	var req dto.GetPreviewInvoiceRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		h.logger.Error(c.Request.Context(), "Failed to bind request body", "error", err)
		c.Error(ierr.WithError(err).WithHint("failed to bind request body").Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.invoiceService.GetInternalPreviewInvoice(c.Request.Context(), req)
	if err != nil {
		h.logger.Error(c.Request.Context(), "Failed to get internal preview invoice", "error", err)
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// GetCustomerInvoiceSummary godoc
// @Summary Get customer invoice summary
// @ID getCustomerInvoiceSummary
// @Description Use when showing a customer's invoice overview (e.g. billing portal or balance summary). Includes totals and multi-currency breakdown.
// @Tags Invoices
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Customer ID"
// @Success 200 {object} dto.CustomerMultiCurrencyInvoiceSummary
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /customers/{id}/invoices/summary [get]
func (h *InvoiceHandler) GetCustomerInvoiceSummary(c *gin.Context) {
	id := c.Param("id")

	resp, err := h.invoiceService.GetCustomerMultiCurrencyInvoiceSummary(c.Request.Context(), id)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to get customer invoice summary", "error", err, "customer_id", id)
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// AttemptPayment godoc
// @Summary Attempt invoice payment
// @ID attemptInvoicePayment
// @Description Use when paying an invoice with the customer's wallet balance (e.g. prepaid credits or balance applied at checkout).
// @Tags Invoices
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Invoice ID"
// @Success 200 {object} dto.SuccessResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /invoices/{id}/payment/attempt [post]
func (h *InvoiceHandler) AttemptPayment(c *gin.Context) {
	id := c.Param("id")
	if id == "" {
		c.Error(ierr.NewError("invalid invoice id").
			WithHint("Invalid invoice id").
			Mark(ierr.ErrValidation),
		)
		return
	}

	if err := h.invoiceService.AttemptPayment(c.Request.Context(), id); err != nil {
		h.logger.Error(c.Request.Context(), "failed to attempt payment for invoice", "error", err, "invoice_id", id)
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "payment processed successfully"})
}

// GetInvoicePDF godoc
// @Summary Get invoice PDF
// @ID getInvoicePdf
// @Description Use when delivering an invoice PDF to the customer (e.g. email attachment or download). Use url=true for a presigned URL instead of binary. Use force_generate=true to regenerate and re-upload the PDF even if one already exists in S3.
// @Tags Invoices
// @Security ApiKeyAuth
// @Param id path string true "Invoice ID"
// @Param url query bool false "Return presigned URL from s3 instead of PDF"
// @Param force_generate query bool false "Force regeneration of the PDF even if one already exists in S3 (default: false). Note: force_generate has no effect if invoice_pdf_url is already set on the invoice."
// @Success 200 {file} application/pdf
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /invoices/{id}/pdf [get]
func (h *InvoiceHandler) GetInvoicePDF(c *gin.Context) {
	id := c.Param("id")
	if id == "" {
		c.Error(ierr.NewError("invalid invoice id").WithHint("invalid invoice id").Mark(ierr.ErrValidation))
		return
	}

	req := dto.InvoicePDFRequest{
		InvoiceID:     id,
		ForceGenerate: c.Query("force_generate") == "true",
	}

	if c.Query("url") == "true" {
		url, err := h.invoiceService.GetInvoicePDFUrl(c.Request.Context(), req)
		if err != nil {
			h.logger.Error(c.Request.Context(), "failed to get invoice pdf url", "error", err, "invoice_id", id)
			c.Error(err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"presigned_url": url})
		return
	}

	pdf, err := h.invoiceService.GetInvoicePDF(c.Request.Context(), req)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to generate invoice pdf", "error", err, "invoice_id", id)
		c.Error(err)
		return
	}

	c.Data(http.StatusOK, "application/pdf", pdf)
}

// RecalculateInvoiceV2 godoc
// @Summary Recalculate draft invoice (v2)
// @ID recalculateInvoiceV2
// @Description Recalculates a draft SUBSCRIPTION invoice in-place (replaces line items, reapplies credits/coupons/taxes). Use when subscription or usage data changed before finalizing.
// @Tags Invoices
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Invoice ID"
// @Param finalize query bool false "Whether to finalize the invoice after recalculation (default: true)"
// @Success 200 {object} dto.InvoiceResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /invoices/{id}/recalculate-v2 [post]
func (h *InvoiceHandler) RecalculateInvoiceV2(c *gin.Context) {
	id := c.Param("id")
	if id == "" {
		c.Error(ierr.NewError("invalid invoice id").Mark(ierr.ErrValidation))
		return
	}

	// Parse finalize query parameter (default: true)
	finalizeParam := c.DefaultQuery("finalize", "true")
	finalize := finalizeParam == "true"

	invoice, err := h.invoiceService.RecalculateInvoiceV2(c.Request.Context(), id, finalize)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to recalculate invoice v2", "error", err, "invoice_id", id)
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, invoice)
}

// UpdateInvoice godoc
// @Summary Update invoice
// @ID updateInvoice
// @Description Use when updating invoice metadata or due date (e.g. PDF URL, net terms), or when recalculating this draft invoice's discount from its current standing coupon associations via apply_discount:true (idempotent, does not attach a new coupon). Allowed for invoices in draft or finalized status.
// @Tags Invoices
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Invoice ID"
// @Param request body dto.UpdateInvoiceRequest true "Invoice Update Request"
// @Success 200 {object} dto.InvoiceResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /invoices/{id} [put]
func (h *InvoiceHandler) UpdateInvoice(c *gin.Context) {
	id := c.Param("id")
	if id == "" {
		c.Error(ierr.NewError("invalid invoice id").Mark(ierr.ErrValidation))
		return
	}

	var req dto.UpdateInvoiceRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		h.logger.Error(c.Request.Context(), "failed to bind request", "error", err)
		c.Error(ierr.WithError(err).WithHint("invalid request").Mark(ierr.ErrValidation))
		return
	}

	invoice, err := h.invoiceService.UpdateInvoice(c.Request.Context(), id, req)
	if err != nil {
		h.logger.Error(c.Request.Context(), "failed to update invoice", "error", err, "invoice_id", id)
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, invoice)
}

// @Summary Query invoices
// @ID queryInvoice
// @Description Use when listing or searching invoices (e.g. admin view or customer history). Returns a paginated list; supports filtering by customer, status, date range.
// @Tags Invoices
// @x-scope "read"
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param filter body types.InvoiceFilter true "Filter"
// @Success 200 {object} dto.ListInvoicesResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /invoices/search [post]
func (h *InvoiceHandler) QueryInvoices(c *gin.Context) {
	var filter types.InvoiceFilter
	if err := c.ShouldBindJSON(&filter); err != nil {
		h.logger.Error(c.Request.Context(), "Failed to bind request body", "error", err)
		c.Error(ierr.WithError(err).WithHint("invalid request body").Mark(ierr.ErrValidation))
		return
	}

	if err := filter.Validate(); err != nil {
		h.logger.Error(c.Request.Context(), "Invalid filter parameters", "error", err)
		c.Error(ierr.WithError(err).WithHint("invalid filter parameters").Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.invoiceService.ListInvoices(c.Request.Context(), &filter)
	if err != nil {
		h.logger.Error(c.Request.Context(), "Failed to list invoices", "error", err)
		c.Error(err)
		return
	}
	if err := h.invoiceService.WithHostedInvoiceURLs(c.Request.Context(), resp.Items...); err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// TriggerCommunication godoc
// @Summary Trigger invoice communication webhook
// @ID triggerInvoiceCommsWebhook
// @Description Use when sending an invoice to the customer (e.g. trigger email or Slack). Payload includes full invoice details for your integration.
// @Tags Invoices
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Invoice ID"
// @Success 200 {object} dto.SuccessResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /invoices/{id}/comms/trigger [post]
func (h *InvoiceHandler) TriggerCommunication(c *gin.Context) {
	id := c.Param("id")
	if id == "" {
		c.Error(ierr.NewError("invalid invoice id").Mark(ierr.ErrValidation))
		return
	}

	if err := h.invoiceService.TriggerCommunication(c.Request.Context(), id); err != nil {
		h.logger.Error(c.Request.Context(), "failed to trigger communication", "error", err, "invoice_id", id)
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "communication triggered successfully"})
}

func (h *InvoiceHandler) TriggerWebhook(c *gin.Context) {
	id := c.Param("id")
	if id == "" {
		c.Error(ierr.NewError("invalid invoice id").Mark(ierr.ErrValidation))
		return
	}

	eventName := c.Query("event_name")
	if eventName == "" {
		c.Error(ierr.NewError("event_name query parameter is required").
			WithHint("Please provide event_name query parameter").
			Mark(ierr.ErrValidation))
		return
	}

	if err := h.invoiceService.TriggerWebhook(c.Request.Context(), id, types.WebhookEventName(eventName)); err != nil {
		h.logger.Error(c.Request.Context(), "failed to trigger webhook", "error", err, "invoice_id", id, "event_name", eventName)
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "webhook triggered successfully", "event_name": eventName})
}
