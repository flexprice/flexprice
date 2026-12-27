package v1

import (
	"mime"
	"net/http"

	"github.com/flexprice/flexprice/internal/api/dto"
	contractsvc "github.com/flexprice/flexprice/internal/ee/service/contract"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	contractRepo "github.com/flexprice/flexprice/internal/repository/contract"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/gin-gonic/gin"
)

const maxContractUploadBodyBytes = 21 << 20

type ContractHandler struct {
	service contractsvc.ContractService
	ingest  contractsvc.ContractIngestService
	log     *logger.Logger
}

func NewContractHandler(service contractsvc.ContractService, ingest contractsvc.ContractIngestService, log *logger.Logger) *ContractHandler {
	return &ContractHandler{service: service, ingest: ingest, log: log}
}

// @Summary Upload contract
// @ID uploadContract
// @Description Use when you have a signed contract file to read. Stores the file, creates a draft contract with extraction_status pending and queues AI extraction. Poll GET /contracts/{id} until extraction_status is completed or failed.
// @Tags Contracts
// @Accept multipart/form-data
// @Produce json
// @Security ApiKeyAuth
// @x-scope "write"
// @Param file formData file true "Contract file (PDF, PNG or JPG, up to 20 MB)"
// @Success 202 {object} dto.ContractResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Failure 503 {object} ierr.ErrorResponse "Contract processing unavailable"
// @Router /contracts/upload [post]
func (h *ContractHandler) UploadContract(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxContractUploadBodyBytes)

	data, filename, err := readUploadedFile(c, "file", "Attach the contract as the multipart field \"file\", up to 20 MB", "The contract file must be 20 MB or smaller")
	if err != nil {
		c.Error(err)
		return
	}

	created, err := h.ingest.Upload(c.Request.Context(), &contractsvc.UploadRequest{
		FileName: filename,
		Data:     data,
	})
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusAccepted, dto.NewContractResponse(created))
}

// @Summary Get contract
// @ID getContract
// @Description Use when you need to load a single revenue recognition contract with the subscriptions it covers. Contracts are derived from subscriptions and are read-only.
// @Tags Contracts
// @Produce json
// @Security ApiKeyAuth
// @x-scope "read"
// @Param id path string true "Contract ID"
// @Success 200 {object} dto.ContractResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /contracts/{id} [get]
func (h *ContractHandler) GetContract(c *gin.Context) {
	resp, err := h.service.GetContract(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Get contract document
// @ID getContractDocument
// @Description Use to open or download the file a contract was uploaded from, exactly as it was uploaded. Contracts that were not uploaded have none.
// @Tags Contracts
// @Produce application/pdf,png,jpeg
// @Security ApiKeyAuth
// @x-scope "read"
// @Param id path string true "Contract ID"
// @Success 200 {file} binary "The uploaded file (PDF, PNG or JPG)"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /contracts/{id}/document [get]
func (h *ContractHandler) GetContractDocument(c *gin.Context) {
	doc, data, err := h.ingest.DownloadDocument(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.Error(err)
		return
	}

	c.Header("Cache-Control", "no-store")
	c.Header("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": doc.FileName}))
	c.Data(http.StatusOK, doc.MediaType, data)
}

// @Summary Query contracts
// @ID queryContract
// @Description Use when searching revenue recognition contracts by customer, subscription or contract status. Returns a paginated list.
// @Tags Contracts
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "read"
// @Param filter body contractRepo.Filter true "Filter"
// @Success 200 {object} dto.ListContractsResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /contracts/search [post]
func (h *ContractHandler) QueryContracts(c *gin.Context) {
	var filter contractRepo.Filter
	if err := c.ShouldBindJSON(&filter); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid filter parameters").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.service.GetContracts(c.Request.Context(), &filter)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Get contract review
// @ID getContractReview
// @Description Use to load the reviewer's working copy of an uploaded contract's terms, with derived values and what is left to check. Before the first save it is the extraction.
// @Tags Contracts
// @Produce json
// @Security ApiKeyAuth
// @x-scope "read"
// @Param id path string true "Contract ID"
// @Success 200 {object} dto.ContractReviewResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /contracts/{id}/review [get]
func (h *ContractHandler) GetContractReview(c *gin.Context) {
	resp, err := h.ingest.GetReview(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Get contract validations
// @ID getContractValidations
// @Description Use to list what still stops an uploaded contract from being created from its saved review, for every stage at once. Empty when it can be created, and once it is.
// @Tags Contracts
// @Produce json
// @Security ApiKeyAuth
// @x-scope "read"
// @Param id path string true "Contract ID"
// @Success 200 {object} dto.ContractValidationsResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /contracts/{id}/validations [get]
func (h *ContractHandler) GetContractValidations(c *gin.Context) {
	resp, err := h.ingest.GetReviewValidations(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Get contract schedules
// @ID getContractSchedules
// @Description Use to show what an uploaded contract will invoice, recognize as revenue and add to ARR, by month and by product, from its saved review. Empty while its term, prices or invoice frequencies are missing or don't fit. Amounts exclude tax.
// @Tags Contracts
// @Produce json
// @Security ApiKeyAuth
// @x-scope "read"
// @Param id path string true "Contract ID"
// @Success 200 {object} dto.ContractSchedulesResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /contracts/{id}/schedules [get]
func (h *ContractHandler) GetContractSchedules(c *gin.Context) {
	resp, err := h.ingest.GetReviewSchedules(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Complete contract review
// @ID completeContractReview
// @Description Use to create and activate an uploaded contract from its saved review: its customer, products, subscription and performance obligations. Refused with the validations left in details while there are any, and once the contract is created. If activation fails the contract stays a completed draft to activate again.
// @Tags Contracts
// @Produce json
// @Security ApiKeyAuth
// @x-scope "write"
// @Param id path string true "Contract ID"
// @Success 200 {object} dto.ContractResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /contracts/{id}/review/complete [post]
func (h *ContractHandler) CompleteContractReview(c *gin.Context) {
	resp, err := h.ingest.CompleteReview(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Save contract review step
// @ID saveContractReviewStep
// @Description Use to save one review step (overview, products, invoicing or revenue) of an uploaded contract: edited term values, confirmed terms, on overview the customer decision, on products the product decisions and added and removed charges, and on revenue the performance obligations. The older steps customer, charges, promises and terms still work. Refused once the contract is created.
// @Tags Contracts
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "write"
// @Param id path string true "Contract ID"
// @Param step path string true "Review step" Enums(overview, products, invoicing, revenue, customer, charges, promises, terms)
// @Param request body dto.SaveContractReviewRequest true "Step edits"
// @Success 200 {object} dto.ContractReviewResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /contracts/{id}/review/{step} [put]
func (h *ContractHandler) SaveContractReviewStep(c *gin.Context) {
	var req dto.SaveContractReviewRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid request body").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.ingest.SaveReviewStep(c.Request.Context(), c.Param("id"), types.ContractReviewStep(c.Param("step")), &req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Complete draft contract
// @ID completeContractDraft
// @Description Use after reviewing a draft contract. Creates its subscription from the charges, and the given performance obligations, as drafts. With activate true, then activates the contract and its subscription; if activation fails the contract stays a completed draft to activate again. With revenue recognition on, its performance obligations follow asynchronously: active, or satisfied once their service has ended.
// @Tags Contracts
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "write"
// @Param id path string true "Contract ID"
// @Param request body dto.CompleteDraftRequest true "Customer, products, charges, performance obligations and activation"
// @Success 200 {object} dto.ContractResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /contracts/{id}/complete-draft [post]
func (h *ContractHandler) CompleteDraft(c *gin.Context) {
	var req dto.CompleteDraftRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid request body").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.ingest.CompleteDraft(c.Request.Context(), c.Param("id"), &req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Activate contract
// @ID activateContract
// @Description Use when a completed draft contract starts. Activates the contract and its draft subscriptions from term_start, which must not be before the term start it was completed with. With revenue recognition on, its performance obligations follow asynchronously: active, or satisfied once their service has ended.
// @Tags Contracts
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "write"
// @Param id path string true "Contract ID"
// @Param request body dto.ActivateContractRequest true "Term start"
// @Success 200 {object} dto.ContractResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /contracts/{id}/activate [post]
func (h *ContractHandler) Activate(c *gin.Context) {
	var req dto.ActivateContractRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid request body").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.ingest.Activate(c.Request.Context(), c.Param("id"), &req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}
