package v1

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/ee/service/banktransaction"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/binding"
	"github.com/samber/lo"
)

// PaymentMatchingHandler serves the transactions surface: bank statement imports, the staged bank lines with their
// match suggestions, the actions that confirm, undo or ignore them, and the payments no bank line wrote.
type PaymentMatchingHandler struct {
	matching banktransaction.PaymentMatchingService
	imports  banktransaction.PaymentImportService
}

func NewPaymentMatchingHandler(matching banktransaction.PaymentMatchingService, imports banktransaction.PaymentImportService) *PaymentMatchingHandler {
	return &PaymentMatchingHandler{matching: matching, imports: imports}
}

// @Summary List transactions
// @ID listTransactions
// @Description One row per bank statement line, in any status (kind is always bank_transaction; opening a line shows the payments its confirmation wrote per invoice or wallet). A confirmed line stays one row; its payments are not listed separately, and payments are listed by GET /payments. kind=payment is a 400. Newest money first. view picks a tab: needs_review is every pending line (with or without a suggestion; lines of a file still being classified join once classified), matched is confirmed lines, excluded is ignored and duplicate lines. include=summary adds tab counts and per-currency totals (never summed across currencies) and available_currencies. q searches payer, narration, customer name, invoice numbers a line is suggested for, applied to or has as candidates, the statement's transaction id, the line id, and the amount written with a currency symbol or code and grouping commas. file_sha256 (repeated or comma-separated, from GET /bank-transactions/imports) keeps only those statement files' lines, in the list and the summary.
// @Tags Transactions
// @Produce json
// @Security ApiKeyAuth
// @Param filter query types.TransactionFilter false "Filter"
// @Success 200 {object} dto.ListTransactionsResponse
// @Failure 400 {object} ierr.ErrorResponse
// @Router /transactions [get]
func (h *PaymentMatchingHandler) ListTransactions(c *gin.Context) {
	var filter types.TransactionFilter
	if err := c.ShouldBindQuery(&filter); err != nil {
		c.Error(ierr.WithError(err).WithHint("Invalid filter parameters").Mark(ierr.ErrValidation))
		return
	}
	if filter.QueryFilter == nil {
		filter.QueryFilter = &types.QueryFilter{}
	}
	if filter.GetLimit() == 0 {
		filter.Limit = lo.ToPtr(types.GetDefaultFilter().Limit)
	}
	resp, err := h.matching.ListTransactions(c.Request.Context(), &filter)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// @Summary Get a bank transaction
// @ID getBankTransaction
// @Description Gets a bank statement line: the line as read, the match suggestion (suggested customer and split), the person's customer and split, and once confirmed the payments it wrote, with can_undo and undo_blocked_reason.
// @Tags Transactions
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Bank transaction ID"
// @Success 200 {object} dto.BankTransactionResponse
// @Failure 404 {object} ierr.ErrorResponse
// @Router /bank-transactions/{id} [get]
func (h *PaymentMatchingHandler) GetBankTransaction(c *gin.Context) {
	resp, err := h.matching.GetBankTransaction(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// @Summary Edit a pending bank transaction
// @ID updateBankTransaction
// @Description Saves the person's customer and split on a PENDING line without moving money. customer_id "" clears the choice. The split's invoice amounts, credit_amount and written_off_amount must add up to the line's amount; every invoice must be the customer's, finalized, in the line's currency and owe at least its amount. 409 when the line is not PENDING.
// @Tags Transactions
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Bank transaction ID"
// @Param request body dto.UpdateBankTransactionRequest true "Customer and split"
// @Success 200 {object} dto.BankTransactionResponse
// @Failure 400 {object} ierr.ErrorResponse
// @Failure 409 {object} ierr.ErrorResponse
// @Router /bank-transactions/{id} [put]
func (h *PaymentMatchingHandler) UpdateBankTransaction(c *gin.Context) {
	var req dto.UpdateBankTransactionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("Invalid request body").Mark(ierr.ErrValidation))
		return
	}
	resp, err := h.matching.UpdateBankTransaction(c.Request.Context(), c.Param("id"), req)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// @Summary Confirm a bank transaction
// @ID confirmBankTransaction
// @Description Writes the line's money in one transaction: a SUCCEEDED payment per invoice in the split (applied to the invoice as a gateway payment would be), and for credit_amount a payment into the customer's prepaid wallet with a wallet credit. written_off_amount stays on the line. Uses the body's customer and split when sent, else the saved ones, else the suggestion. Confirming a CONFIRMED line again with no body, or with its confirmed customer and split, returns it unchanged (a safe retry); another customer or split is a 409: undo the confirmation first. 409 also when an invoice owes less than its amount now, or the line is IGNORED or DUPLICATE.
// @Tags Transactions
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Bank transaction ID"
// @Param request body dto.ConfirmBankTransactionRequest false "Customer and split; the saved or suggested ones when empty"
// @Success 200 {object} dto.BankTransactionResponse
// @Failure 400 {object} ierr.ErrorResponse
// @Failure 409 {object} ierr.ErrorResponse
// @Router /bank-transactions/{id}/confirm [post]
func (h *PaymentMatchingHandler) ConfirmBankTransaction(c *gin.Context) {
	var req dto.ConfirmBankTransactionRequest
	if err := bindOptionalJSON(c, &req); err != nil {
		c.Error(err)
		return
	}
	resp, err := h.matching.Confirm(c.Request.Context(), c.Param("id"), req)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// @Summary Confirm exact suggestions
// @ID confirmBankTransactionsBatch
// @Description Confirms PENDING lines whose suggestion is EXACT_MATCH, each in its own transaction: the listed ids, or every one received in the range when ids is empty; a request with neither ids nor received_from/received_to nor auto_apply is a 400. currency keeps only lines in that currency. Each line is checked under its lock: lines that are no longer exact suggestions (or in another currency) are skipped; one failing never stops the rest. With auto_apply the lines are those the auto-apply rule qualifies at the setting's min_confidence (the ids, else every pending line in the range and currency); with dry_run nothing is confirmed and would_confirm and by_currency count them.
// @Tags Transactions
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param request body dto.ConfirmBatchRequest true "Lines or range"
// @Success 200 {object} dto.ConfirmBatchResponse
// @Failure 400 {object} ierr.ErrorResponse
// @Router /bank-transactions/confirm-batch [post]
func (h *PaymentMatchingHandler) ConfirmBatch(c *gin.Context) {
	var req dto.ConfirmBatchRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("Invalid request body").Mark(ierr.ErrValidation))
		return
	}
	resp, err := h.matching.ConfirmBatch(c.Request.Context(), req)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// @Summary Reopen a bank transaction
// @ID reopenBankTransaction
// @Description Returns a line to PENDING. For a CONFIRMED line this is the undo: its payments are voided, their amounts taken back off the invoices and the credit taken back out of the wallet, in one transaction; what the invoices becoming paid triggered (a subscription activated) is not reversed. Undo is refused with 409 (see can_undo and undo_blocked_reason) once any payment or invoice of the line is synced to an external provider (QuickBooks, Xero, Zoho, Stripe and so on), once a payment was refunded or voided or an invoice it paid was voided since, or once some of the wallet credit is spent. For an IGNORED or DUPLICATE line it clears the mark.
// @Tags Transactions
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Bank transaction ID"
// @Param request body dto.BankTransactionReasonRequest true "Why"
// @Success 200 {object} dto.BankTransactionResponse
// @Failure 400 {object} ierr.ErrorResponse
// @Failure 409 {object} ierr.ErrorResponse
// @Router /bank-transactions/{id}/reopen [post]
func (h *PaymentMatchingHandler) ReopenBankTransaction(c *gin.Context) {
	var req dto.BankTransactionReasonRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("Invalid request body").Mark(ierr.ErrValidation))
		return
	}
	resp, err := h.matching.Reopen(c.Request.Context(), c.Param("id"), req)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// @Summary Ignore a bank transaction
// @ID ignoreBankTransaction
// @Description Marks a PENDING line IGNORED with a reason, for money that is not a customer payment (a processor payout, a refund, interest). Nothing else changes. 409 when the line is not PENDING.
// @Tags Transactions
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Bank transaction ID"
// @Param request body dto.BankTransactionReasonRequest true "Why"
// @Success 200 {object} dto.BankTransactionResponse
// @Failure 400 {object} ierr.ErrorResponse
// @Failure 409 {object} ierr.ErrorResponse
// @Router /bank-transactions/{id}/ignore [post]
func (h *PaymentMatchingHandler) IgnoreBankTransaction(c *gin.Context) {
	var req dto.BankTransactionReasonRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("Invalid request body").Mark(ierr.ErrValidation))
		return
	}
	resp, err := h.matching.Ignore(c.Request.Context(), c.Param("id"), req)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// @Summary Mark a bank transaction a duplicate
// @ID markBankTransactionDuplicate
// @Description Marks a PENDING line DUPLICATE of another line, named in duplicate_of_id. 409 when the line is not PENDING.
// @Tags Transactions
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Bank transaction ID"
// @Param request body dto.MarkDuplicateRequest true "The line it repeats"
// @Success 200 {object} dto.BankTransactionResponse
// @Failure 400 {object} ierr.ErrorResponse
// @Failure 409 {object} ierr.ErrorResponse
// @Router /bank-transactions/{id}/duplicate [post]
func (h *PaymentMatchingHandler) MarkBankTransactionDuplicate(c *gin.Context) {
	var req dto.MarkDuplicateRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).WithHint("Invalid request body").Mark(ierr.ErrValidation))
		return
	}
	resp, err := h.matching.MarkDuplicate(c.Request.Context(), c.Param("id"), req)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// @Summary Classify bank transactions
// @ID classifyBankTransactions
// @Description Runs the matching rules over the pending lines and stores a suggestion for each. When auto-apply is on, the lines it classifies that qualify are confirmed by the system, as after an import. Without ids it classifies every pending line, and is a 400 when there are more than 1,000: send their ids, up to 1,000 per request.
// @Tags Transactions
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param request body dto.ClassifyBankTransactionsRequest false "Lines to classify; every pending line when empty"
// @Success 200 {object} dto.ClassifyBankTransactionsResponse
// @Router /bank-transactions/classify [post]
func (h *PaymentMatchingHandler) Classify(c *gin.Context) {
	var req dto.ClassifyBankTransactionsRequest
	if err := bindOptionalJSON(c, &req); err != nil {
		c.Error(err)
		return
	}
	resp, err := h.matching.Classify(c.Request.Context(), req)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// @Summary Bank transactions that could pay an invoice
// @ID getInvoicePaymentCandidates
// @Description Pending bank lines in the invoice's currency that could pay it, best first, with why; at most 50.
// @Tags Invoices
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Invoice ID"
// @Success 200 {object} dto.InvoicePaymentCandidatesResponse
// @Failure 404 {object} ierr.ErrorResponse
// @Router /invoices/{id}/payment-candidates [get]
func (h *PaymentMatchingHandler) InvoiceCandidates(c *gin.Context) {
	resp, err := h.matching.InvoiceCandidates(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// @Summary Preview a bank statement
// @ID previewPaymentImport
// @Description Reads a statement (CSV, XLSX, or an HTML table or XML spreadsheet saved as .xls; a legacy binary .xls is a 400 asking for .xlsx or CSV, so the console converts it in the browser first) and says what importing it would do: the format is read from the content, the header row is found after any title block, columns are mapped, and the bank account and currency are read from the statement or remembered from the account's last import. Columns it cannot map are listed in missing_columns and every row stays unparseable until they are mapped. Nothing is stored: to change a choice, send the file again with it. new_lines is how many rows a commit would write; already_imported_file is set when this same file (by content) was imported before. Only an unreadable or oversized file, or an invalid choice, is a 400.
// @Tags Transactions
// @Accept multipart/form-data
// @Produce json
// @Security ApiKeyAuth
// @Param file formData file true "Statement (CSV or XLSX, or an HTML or XML spreadsheet saved as .xls), up to 10 MB and 50,000 rows"
// @Param mapping formData string false "Column per field, as a JSON object of field to header name (fields: date, narration, credit, debit, amount, dr_cr, balance, reference, payer, payer_account, account, currency, transaction_id)"
// @Param date_order formData string false "DAY_FIRST or MONTH_FIRST"
// @Param sheet formData string false "Worksheet to read (XLSX, XML spreadsheet)"
// @Param header_row_index formData int false "Zero-based row holding the column names"
// @Param confirm_date_order formData bool false "Commit although date_order_warning says the other date order reads more credits; those credits are left out"
// @Param entered_lines formData string false "Credits typed on the import screen, as a JSON array of {source_row_index?, date (YYYY-MM-DD), amount, currency?, payer?, reference?, narration?}; source_row_index replaces that UNPARSEABLE row"
// @Param bank_account_label formData string false "The bank account the person chose (a known_accounts label or a new one); wins over the account the statement names. Required when the statement names no account number: without it the request is a 400 whose details.known_accounts lists the remembered accounts"
// @Param currency formData string false "Currency, when the statement does not state it"
// @Success 200 {object} dto.PaymentImportResponse
// @Failure 400 {object} ierr.ErrorResponse
// @x-scope "read"
// @Router /bank-transactions/imports/preview [post]
func (h *PaymentMatchingHandler) PreviewImport(c *gin.Context) {
	upload, err := paymentImportUpload(c)
	if err != nil {
		c.Error(err)
		return
	}
	resp, err := h.imports.Preview(c.Request.Context(), upload)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// @Summary Commit a bank statement
// @ID commitPaymentImport
// @Description Reads the statement again with the choices sent, as a preview would, and imports its new credits as PENDING bank transactions, then classifies them. Nothing reaches payments or invoices until a line is confirmed. The mapping must name date, narration and amount columns; bank_account_label is required when the statement names no account number (otherwise a 400 asking to choose the bank account, with details.known_accounts) and wins over a detected account; date_order is required when the preview's date_order_source is GUESSED. Each line records the file in file_name and file_sha256. The account's mapping, date order and currency are remembered for its next statement. A statement with no new row writes nothing: 409 when its credits are already imported (the same file again, or rows another file brought), 400 when it has no readable credit.
// @Tags Transactions
// @Accept multipart/form-data
// @Produce json
// @Security ApiKeyAuth
// @Param file formData file true "Statement (CSV or XLSX, or an HTML or XML spreadsheet saved as .xls), up to 10 MB and 50,000 rows"
// @Param mapping formData string false "Column per field, as a JSON object of field to header name (fields: date, narration, credit, debit, amount, dr_cr, balance, reference, payer, payer_account, account, currency, transaction_id)"
// @Param date_order formData string false "DAY_FIRST or MONTH_FIRST"
// @Param sheet formData string false "Worksheet to read (XLSX, XML spreadsheet)"
// @Param header_row_index formData int false "Zero-based row holding the column names"
// @Param confirm_date_order formData bool false "Commit although date_order_warning says the other date order reads more credits; those credits are left out"
// @Param entered_lines formData string false "Credits typed on the import screen, as a JSON array of {source_row_index?, date (YYYY-MM-DD), amount, currency?, payer?, reference?, narration?}; source_row_index replaces that UNPARSEABLE row"
// @Param bank_account_label formData string false "The bank account the person chose (a known_accounts label or a new one); wins over the account the statement names. Required when the statement names no account number: without it the request is a 400 whose details.known_accounts lists the remembered accounts"
// @Param currency formData string false "Currency, when the statement does not state it"
// @Success 200 {object} dto.PaymentImportResponse
// @Failure 400 {object} ierr.ErrorResponse
// @Failure 409 {object} ierr.ErrorResponse
// @Router /bank-transactions/imports/commit [post]
func (h *PaymentMatchingHandler) CommitImport(c *gin.Context) {
	upload, err := paymentImportUpload(c)
	if err != nil {
		c.Error(err)
		return
	}
	resp, err := h.imports.Commit(c.Request.Context(), upload)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// @Summary List statement imports
// @ID listPaymentImports
// @Description The statement files imported in this environment, newest first, from the bank transactions they wrote: content_sha256, the name the file was first imported under, first_imported_at, lines, pending (lines still PENDING) and currencies. Filter GET /transactions by one or more files with file_sha256.
// @Tags Transactions
// @Produce json
// @Security ApiKeyAuth
// @x-scope "read"
// @Param limit query int false "Page size, default 50, at most 1000"
// @Param offset query int false "Offset"
// @Success 200 {object} dto.ListPaymentImportsResponse
// @Failure 400 {object} ierr.ErrorResponse
// @Router /bank-transactions/imports [get]
func (h *PaymentMatchingHandler) ListImports(c *gin.Context) {
	filter := types.NewDefaultQueryFilter()
	if err := c.ShouldBindQuery(filter); err != nil {
		c.Error(ierr.WithError(err).WithHint("Invalid filter parameters").Mark(ierr.ErrValidation))
		return
	}
	resp, err := h.imports.ListImports(c.Request.Context(), filter)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// @Summary Get a statement import's progress
// @ID getPaymentImportProgress
// @Description Use while a committed statement is being classified, to drive a progress screen. Steps: reading_file, saving_transactions, identifying_customers (the AI reads each row and the rules settle the customer), matching_invoices, ready_for_review; each is queued, working or done with done, total and percent. state is running while this server classifies the file, ready when every row is classified, and interrupted when rows are left unclassified with no run in flight (resume with POST /bank-transactions/imports/{content_sha256}/classify). eta_seconds is an estimate while running. Counts come from the stored lines; lines already confirmed, ignored or marked duplicate count as done, so polling after closing and reopening the dialog shows where the run is.
// @Tags Transactions
// @Produce json
// @Security ApiKeyAuth
// @Param content_sha256 path string true "The file's content_sha256, from the commit response"
// @Success 200 {object} dto.PaymentImportProgressResponse
// @Failure 404 {object} ierr.ErrorResponse
// @Router /bank-transactions/imports/{content_sha256}/progress [get]
func (h *PaymentMatchingHandler) GetImportProgress(c *gin.Context) {
	resp, err := h.imports.Progress(c.Request.Context(), c.Param("content_sha256"))
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// @Summary Resume a statement import's classification
// @ID resumePaymentImportClassification
// @Description Use when a statement import's progress is interrupted (rows left unclassified, for example after a restart): classifies its unclassified rows in the background and returns the progress. Does nothing new when the file is already being classified, or when every row is classified by the current rules; a pending row classified by older rules is classified again.
// @Tags Transactions
// @Produce json
// @Security ApiKeyAuth
// @Param content_sha256 path string true "The file's content_sha256, from the commit response"
// @Success 202 {object} dto.PaymentImportProgressResponse
// @Failure 404 {object} ierr.ErrorResponse
// @Router /bank-transactions/imports/{content_sha256}/classify [post]
func (h *PaymentMatchingHandler) ResumeImportClassification(c *gin.Context) {
	resp, err := h.imports.Resume(c.Request.Context(), c.Param("content_sha256"))
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusAccepted, resp)
}

// paymentImportUpload reads the statement file and the choices sent beside it as form fields; mapping is JSON.
func paymentImportUpload(c *gin.Context) (banktransaction.PaymentImportUpload, error) {
	file, header, err := c.Request.FormFile("file")
	if err != nil {
		return banktransaction.PaymentImportUpload{}, ierr.WithError(err).WithHint("Attach the statement as the file field, up to 10 MB").Mark(ierr.ErrValidation)
	}
	defer file.Close() // #nosec G104 -- multipart file, read-only
	data, err := io.ReadAll(io.LimitReader(file, types.MaxBankStatementBytes+1))
	if err != nil {
		return banktransaction.PaymentImportUpload{}, ierr.WithError(err).WithHint("The statement could not be read").Mark(ierr.ErrValidation)
	}

	req := dto.PaymentImportRequest{
		DateOrder:        types.StatementDateOrder(c.PostForm("date_order")),
		BankAccountLabel: c.PostForm("bank_account_label"),
		Currency:         c.PostForm("currency"),
	}
	if sheet, ok := c.GetPostForm("sheet"); ok && sheet != "" {
		req.Sheet = &sheet
	}
	if raw := c.PostForm("header_row_index"); raw != "" {
		index, err := strconv.Atoi(raw)
		if err != nil {
			return banktransaction.PaymentImportUpload{}, ierr.WithError(err).WithHint("header_row_index must be a whole number").Mark(ierr.ErrValidation)
		}
		req.HeaderRowIndex = &index
	}
	if raw := c.PostForm("mapping"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &req.Mapping); err != nil {
			return banktransaction.PaymentImportUpload{}, ierr.WithError(err).WithHint("mapping must be a JSON object of field to column name").Mark(ierr.ErrValidation)
		}
	}
	if raw := c.PostForm("confirm_date_order"); raw != "" {
		confirm, err := strconv.ParseBool(raw)
		if err != nil {
			return banktransaction.PaymentImportUpload{}, ierr.WithError(err).WithHint("confirm_date_order must be true or false").Mark(ierr.ErrValidation)
		}
		req.ConfirmDateOrder = confirm
	}
	if raw := c.PostForm("entered_lines"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &req.EnteredLines); err != nil {
			return banktransaction.PaymentImportUpload{}, ierr.WithError(err).WithHint("entered_lines must be a JSON array of typed credits").Mark(ierr.ErrValidation)
		}
	}
	return banktransaction.PaymentImportUpload{FileName: header.Filename, Data: data, Request: req}, nil
}

// @Summary List customer aliases
// @ID listCustomerAliases
// @Description Lists the active customer aliases (payer accounts and names) and the customer each resolves to, with where each was learned.
// @Tags Customers
// @Produce json
// @Security ApiKeyAuth
// @Param customer_id query string false "Only this customer's aliases"
// @Param limit query int false "Page size"
// @Param offset query int false "Offset"
// @Success 200 {object} dto.ListCustomerAliasesResponse
// @Router /customer-aliases [get]
func (h *PaymentMatchingHandler) ListCustomerAliases(c *gin.Context) {
	var filter types.QueryFilter
	if err := c.ShouldBindQuery(&filter); err != nil {
		c.Error(ierr.WithError(err).WithHint("Invalid filter parameters").Mark(ierr.ErrValidation))
		return
	}
	resp, err := h.matching.ListCustomerAliases(c.Request.Context(), c.Query("customer_id"), &filter)
	if err != nil {
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// @Summary Turn off a customer alias
// @ID deleteCustomerAlias
// @Description Stops an alias from resolving to its customer.
// @Tags Customers
// @Security ApiKeyAuth
// @Param id path string true "Customer alias ID"
// @Success 204
// @Failure 404 {object} ierr.ErrorResponse
// @Router /customer-aliases/{id} [delete]
func (h *PaymentMatchingHandler) DeleteCustomerAlias(c *gin.Context) {
	if err := h.matching.DeleteCustomerAlias(c.Request.Context(), c.Param("id")); err != nil {
		c.Error(err)
		return
	}
	c.Status(http.StatusNoContent)
}

// bindOptionalJSON binds a JSON body that may be left out: an empty body, whatever its Content-Length says (chunked
// requests send -1), leaves req as it is; a malformed one is a 400.
func bindOptionalJSON(c *gin.Context, req any) error {
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		return ierr.WithError(err).WithHint("Invalid request body").Mark(ierr.ErrValidation)
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	if err := binding.JSON.BindBody(body, req); err != nil {
		return ierr.WithError(err).WithHint("Invalid request body").Mark(ierr.ErrValidation)
	}
	return nil
}
