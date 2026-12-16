package v1

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/flexprice/flexprice/internal/api/dto"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/ee/service/banktransaction"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/rest/middleware"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
)

// BankTransactionHandler serves bank statement imports and the bank lines they wrote, and what a person decides for
// each line.
type BankTransactionHandler struct {
	service banktransaction.BankTransactionService
}

func NewBankTransactionHandler(service banktransaction.BankTransactionService) *BankTransactionHandler {
	return &BankTransactionHandler{service: service}
}

// @Summary List transactions
// @ID listTransactions
// @Description Use to list bank statement lines, newest money first. view picks a tab: needs_review is every pending line, matched is confirmed lines, excluded is ignored lines. q searches the payer, narration and amount; file_sha256 (repeated, from GET /transactions/imports) keeps only those files' lines. expand=summary adds tab counts and per-currency totals, never summed across currencies.
// @Tags Transactions
// @Produce json
// @Security ApiKeyAuth
// @Param filter query types.BankTransactionFilter false "Filter"
// @Success 200 {object} dto.ListBankTransactionsResponse
// @Failure 400 {object} ierr.ErrorResponse
// @Router /transactions [get]
func (h *BankTransactionHandler) ListTransactions(c *gin.Context) {
	var filter types.BankTransactionFilter
	if err := c.ShouldBindQuery(&filter); err != nil {
		c.Error(ierr.WithError(err).WithHint("Invalid filter parameters").Mark(ierr.ErrValidation))
		return
	}
	if filter.QueryFilter == nil {
		filter.QueryFilter = types.NewDefaultQueryFilter()
	}
	if filter.GetLimit() == 0 {
		filter.Limit = lo.ToPtr(types.GetDefaultFilter().Limit)
	}
	ctx := c.Request.Context()
	lines, total, err := h.service.List(ctx, &filter)
	if err != nil {
		c.Error(err)
		return
	}
	resp := &dto.ListBankTransactionsResponse{
		Items: lo.Map(lines, func(l *bankline.BankTransaction, _ int) *dto.BankTransactionResponse {
			return &dto.BankTransactionResponse{BankTransaction: l}
		}),
		Pagination: types.NewPaginationResponse(total, filter.GetLimit(), filter.GetOffset()),
	}
	if filter.GetExpand().Has(types.ExpandSummary) {
		if resp.Summary, err = h.service.Summary(ctx, &filter); err != nil {
			c.Error(err)
			return
		}
	}
	c.JSON(http.StatusOK, resp)
}

// @Summary Get a bank transaction
// @ID getBankTransaction
// @Description Use to show one bank statement line: the line as read, what matching suggests, and once confirmed the customer and the split.
// @Tags Transactions
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Bank transaction ID"
// @Success 200 {object} dto.BankTransactionResponse
// @Failure 404 {object} ierr.ErrorResponse
// @Router /transactions/{id} [get]
func (h *BankTransactionHandler) GetBankTransaction(c *gin.Context) {
	line, err := h.service.Get(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, &dto.BankTransactionResponse{BankTransaction: line})
}

// @Summary Confirm a bank transaction
// @ID confirmBankTransaction
// @Description Use when a person settles which customer a pending line paid and how much goes to each invoice. Pays every invoice in lines through a succeeded offline payment, in one transaction; what the lines leave stays on the bank line as unapplied. Every invoice must be the customer's, finalized, in the line's currency and owe at least its amount. Confirming again with the same customer and lines returns the line; anything else on a confirmed or ignored line is a 409. Confirmed is final.
// @Tags Transactions
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Bank transaction ID"
// @Param request body dto.ConfirmBankTransactionRequest true "Customer and invoice amounts"
// @Success 200 {object} dto.BankTransactionResponse
// @Failure 400 {object} ierr.ErrorResponse
// @Failure 409 {object} ierr.ErrorResponse
// @Router /transactions/{id}/confirm [post]
func (h *BankTransactionHandler) ConfirmBankTransaction(c *gin.Context) {
	var req dto.ConfirmBankTransactionRequest
	if err := middleware.BindJSONWithLimit(c, &req); err != nil {
		c.Error(ierr.WithError(err).WithHint("Invalid request body").Mark(ierr.ErrValidation))
		return
	}
	if err := validator.ValidateRequest(&req); err != nil {
		c.Error(err)
		return
	}
	line, err := h.service.Confirm(c.Request.Context(), c.Param("id"), req.CustomerID, req.Lines)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, &dto.BankTransactionResponse{BankTransaction: line})
}

// @Summary Ignore a bank transaction
// @ID ignoreBankTransaction
// @Description Use for money that is not a customer payment (a processor payout, a refund, interest): sets a pending line aside with a reason. Ignoring an ignored line returns it; a confirmed line is a 409.
// @Tags Transactions
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Bank transaction ID"
// @Param request body dto.BankTransactionReasonRequest true "Why"
// @Success 200 {object} dto.BankTransactionResponse
// @Failure 400 {object} ierr.ErrorResponse
// @Failure 409 {object} ierr.ErrorResponse
// @Router /transactions/{id}/ignore [post]
func (h *BankTransactionHandler) IgnoreBankTransaction(c *gin.Context) {
	var req dto.BankTransactionReasonRequest
	if err := middleware.BindJSONWithLimit(c, &req); err != nil {
		c.Error(ierr.WithError(err).WithHint("Invalid request body").Mark(ierr.ErrValidation))
		return
	}
	if err := validator.ValidateRequest(&req); err != nil {
		c.Error(err)
		return
	}
	line, err := h.service.Ignore(c.Request.Context(), c.Param("id"), req.Reason)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, &dto.BankTransactionResponse{BankTransaction: line})
}

// @Summary Reopen a bank transaction
// @ID reopenBankTransaction
// @Description Use to return an ignored line to pending, with a reason. Reopening a pending line returns it; a confirmed line is a 409.
// @Tags Transactions
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Bank transaction ID"
// @Param request body dto.BankTransactionReasonRequest true "Why"
// @Success 200 {object} dto.BankTransactionResponse
// @Failure 400 {object} ierr.ErrorResponse
// @Failure 409 {object} ierr.ErrorResponse
// @Router /transactions/{id}/reopen [post]
func (h *BankTransactionHandler) ReopenBankTransaction(c *gin.Context) {
	var req dto.BankTransactionReasonRequest
	if err := middleware.BindJSONWithLimit(c, &req); err != nil {
		c.Error(ierr.WithError(err).WithHint("Invalid request body").Mark(ierr.ErrValidation))
		return
	}
	if err := validator.ValidateRequest(&req); err != nil {
		c.Error(err)
		return
	}
	line, err := h.service.Reopen(c.Request.Context(), c.Param("id"), req.Reason)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, &dto.BankTransactionResponse{BankTransaction: line})
}

// @Summary Preview a bank statement
// @ID previewStatementImport
// @Description Use before importing, to show what importing a statement would do row by row. Reads CSV or .xlsx (the console converts other spreadsheets to .xlsx first), finds the header row, maps the columns and reads the bank account and currency. Rows already imported are marked already_imported. Nothing is stored: to change a choice, send the file again with it.
// @Tags Transactions
// @Accept multipart/form-data
// @Produce json
// @Security ApiKeyAuth
// @x-scope "read"
// @Param file formData file true "Statement, CSV or .xlsx, up to 10 MB"
// @Param mapping formData string false "Columns to set, as a JSON object of field to header name; fields not sent keep their detected column"
// @Param date_order formData string false "day_first or month_first"
// @Param currency formData string false "Currency of the statement's amounts, when it does not say"
// @Success 200 {object} dto.StatementImportResponse
// @Failure 400 {object} ierr.ErrorResponse
// @Router /transactions/imports/preview [post]
func (h *BankTransactionHandler) PreviewImport(c *gin.Context) {
	h.importStatement(c, h.service.PreviewImport)
}

// @Summary Import a bank statement
// @ID commitStatementImport
// @Description Use to import a statement after its preview: reads it again with the choices sent and writes its new credits as pending bank transactions, then suggests a customer and invoices for them in the background (poll GET /transactions/imports/{file_sha256}/progress). Rows already imported are skipped. Nothing reaches payments or invoices until a line is confirmed.
// @Tags Transactions
// @Accept multipart/form-data
// @Produce json
// @Security ApiKeyAuth
// @Param file formData file true "Statement, CSV or .xlsx, up to 10 MB"
// @Param mapping formData string false "Columns to set, as a JSON object of field to header name; fields not sent keep their detected column"
// @Param date_order formData string false "day_first or month_first"
// @Param currency formData string false "Currency of the statement's amounts, when it does not say"
// @Success 200 {object} dto.StatementImportResponse
// @Failure 400 {object} ierr.ErrorResponse
// @Router /transactions/imports/commit [post]
func (h *BankTransactionHandler) CommitImport(c *gin.Context) {
	h.importStatement(c, h.service.ImportStatement)
}

// importStatement reads the statement file and the choices sent beside it as form fields, then runs read on them.
func (h *BankTransactionHandler) importStatement(c *gin.Context, read func(context.Context, *bankline.StatementImportRequest) (*bankline.StatementImport, error)) {
	file, header, err := c.Request.FormFile("file")
	var tooLarge *http.MaxBytesError
	switch {
	case ierr.As(err, &tooLarge):
		c.Error(ierr.NewError("statement file is over 10 MB").
			WithHint("The file is over 10 MB; split the statement or export a shorter period").
			Mark(ierr.ErrValidation))
		return
	case err != nil:
		c.Error(ierr.WithError(err).WithHint("Attach the statement as the file field, up to 10 MB").Mark(ierr.ErrValidation))
		return
	}
	defer file.Close() // #nosec G104 -- multipart file, read-only
	data, err := io.ReadAll(io.LimitReader(file, types.MaxBankStatementBytes+1))
	if err != nil {
		c.Error(ierr.WithError(err).WithHint("The statement could not be read").Mark(ierr.ErrValidation))
		return
	}

	req := &bankline.StatementImportRequest{
		FileName:  header.Filename,
		Data:      data,
		DateOrder: types.StatementDateOrder(c.PostForm("date_order")),
		Currency:  c.PostForm("currency"),
	}
	if raw := c.PostForm("mapping"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &req.Mapping); err != nil {
			c.Error(ierr.WithError(err).WithHint("mapping must be a JSON object of field to column name").Mark(ierr.ErrValidation))
			return
		}
	}
	resp, err := read(c.Request.Context(), req)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, &dto.StatementImportResponse{StatementImport: resp})
}

// @Summary List statement imports
// @ID listStatementImports
// @Description Use to list the statement files imported in this environment, newest first, with their lines, the lines still pending and their currencies. Filter GET /transactions by a file with file_sha256.
// @Tags Transactions
// @Produce json
// @Security ApiKeyAuth
// @Param limit query int false "Page size, default 50, at most 1000"
// @Param offset query int false "Offset"
// @Success 200 {object} dto.ListStatementImportsResponse
// @Failure 400 {object} ierr.ErrorResponse
// @Router /transactions/imports [get]
func (h *BankTransactionHandler) ListImports(c *gin.Context) {
	filter := types.NewDefaultQueryFilter()
	if err := c.ShouldBindQuery(filter); err != nil {
		c.Error(ierr.WithError(err).WithHint("Invalid filter parameters").Mark(ierr.ErrValidation))
		return
	}
	files, total, err := h.service.ListImports(c.Request.Context(), filter)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, &dto.ListStatementImportsResponse{
		Items:      files,
		Pagination: types.NewPaginationResponse(total, filter.GetLimit(), filter.GetOffset()),
	})
}

// @Summary Retry matching for a statement's failed lines
// @ID retryStatementMatching
// @Description Use when matching failed for some of an imported statement's lines (classification suggestion_failed), for example because the AI provider was out of credit or slow. Those lines go back to matching under the same 5-minute budget; poll the import's progress until classified equals total. Confirmed, ignored and person-edited lines are left alone. With all_pending, every pending line no person has handled (no customer or split chosen, not confirmed or ignored) goes back to matching, whatever matching made of it. A call with nothing to reset while some lines are still unclassified returns reset 0 and starts a run for them. When the run cannot be started the call fails with 503 and every reset line goes back to what it was, so it can be retried.
// @Tags Transactions
// @Produce json
// @Security ApiKeyAuth
// @Param file_sha256 path string true "The file's file_sha256, from the import response"
// @Param request body dto.RetryStatementMatchingRequest false "all_pending: match again every pending line no person handled"
// @Accept json
// @Success 202 {object} dto.RetryStatementMatchingResponse
// @Failure 400 {object} ierr.ErrorResponse
// @Failure 403 {object} ierr.ErrorResponse
// @Failure 404 {object} ierr.ErrorResponse
// @Failure 503 {object} ierr.ErrorResponse
// @Router /transactions/imports/{file_sha256}/retry [post]
func (h *BankTransactionHandler) RetryMatching(c *gin.Context) {
	// The body is optional: none means failed lines only.
	var req dto.RetryStatementMatchingRequest
	if err := middleware.BindJSONWithLimit(c, &req); err != nil && !errors.Is(err, io.EOF) {
		c.Error(ierr.WithError(err).WithHint("Invalid request body").Mark(ierr.ErrValidation))
		return
	}
	ctx, fileSHA256 := c.Request.Context(), c.Param("file_sha256")
	reset, err := h.service.RetryMatching(ctx, fileSHA256, req.AllPending)
	if err != nil {
		c.Error(err)
		return
	}
	progress, err := h.service.ImportProgress(ctx, fileSHA256)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusAccepted, &dto.RetryStatementMatchingResponse{ImportProgress: progress, Reset: reset})
}

// @Summary Get a statement import's progress
// @ID getStatementImportProgress
// @Description Use while an imported statement's lines are being classified, to drive a progress screen: total lines and how many are classified (lines a person already decided count as classified), with counts per classification.
// @Tags Transactions
// @Produce json
// @Security ApiKeyAuth
// @Param file_sha256 path string true "The file's file_sha256, from the import response"
// @Success 200 {object} dto.StatementImportProgressResponse
// @Failure 404 {object} ierr.ErrorResponse
// @Router /transactions/imports/{file_sha256}/progress [get]
func (h *BankTransactionHandler) GetImportProgress(c *gin.Context) {
	progress, err := h.service.ImportProgress(c.Request.Context(), c.Param("file_sha256"))
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, &dto.StatementImportProgressResponse{ImportProgress: progress})
}
