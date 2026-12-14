package v1

import (
	"net/http"
	"strconv"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
)

// WalletHandler handles wallet-related HTTP requests
type WalletHandler struct {
	walletService service.WalletService
	logger        *logger.Logger
}

// NewWalletHandler creates a new wallet handler
func NewWalletHandler(walletService service.WalletService, logger *logger.Logger) *WalletHandler {
	return &WalletHandler{
		walletService: walletService,
		logger:        logger,
	}
}

// CreateWallet godoc
// @Summary Create a new wallet
// @ID createWallet
// @Description Use when giving a customer a prepaid or credit balance (e.g. prepaid plans or promotional credits).
// @Tags Wallets
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param request body dto.CreateWalletRequest true "Create wallet request"
// @Success 200 {object} dto.WalletResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /wallets [post]
func (h *WalletHandler) CreateWallet(c *gin.Context) {
	var req dto.CreateWalletRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		h.logger.Error(c.Request.Context(), "Failed to bind JSON", "error", err)
		c.Error(ierr.WithError(err).
			WithHint("Invalid request format").
			Mark(ierr.ErrValidation))
		return
	}

	wallet, err := h.walletService.CreateWallet(c.Request.Context(), &req)
	if err != nil {
		h.logger.Error(c.Request.Context(), "Failed to create wallet", "error", err)
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, wallet)
}

// GetWalletsByCustomerID godoc
// @Summary Get wallets by customer ID
// @ID getWalletsByCustomerId
// @Description Use when showing a customer's wallets (e.g. balance overview by currency or in a billing portal). Supports optional expand for balance breakdown.
// @Tags Wallets
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Customer ID"
// @Success 200 {array} dto.WalletResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /customers/{id}/wallets [get]
func (h *WalletHandler) GetWalletsByCustomerID(c *gin.Context) {
	customerID := c.Param("id")
	if customerID == "" {
		c.Error(ierr.NewError("customer_id is required").
			WithHint("Customer ID is required").
			Mark(ierr.ErrValidation))
		return
	}

	// Parse and validate expand parameter
	expandParam := c.Query("expand")
	expand := types.NewExpand(expandParam)
	if !expand.IsEmpty() {
		if err := expand.Validate(types.WalletBalanceExpandConfig); err != nil {
			c.Error(err)
			return
		}
	}

	// Get wallets
	wallets, err := h.walletService.GetWalletsByCustomerID(c.Request.Context(), customerID)
	if err != nil {
		h.logger.Error(c.Request.Context(), "Failed to get wallets", "error", err)
		c.Error(err)
		return
	}

	// If expand is requested, add breakdown
	if expand.Has(types.ExpandCreditsAvailableBreakdown) {
		for _, w := range wallets {
			breakdown, err := h.walletService.GetCreditsAvailableBreakdown(c.Request.Context(), w.Wallet.ID)
			if err != nil {
				h.logger.Error(c.Request.Context(), "failed to get credits available breakdown",
					"error", err,
					"wallet_id", w.Wallet.ID)
				// Don't fail the request, just log the error and continue without breakdown
			} else {
				w.CreditsAvailableBreakdown = breakdown
			}
		}
	}

	c.JSON(http.StatusOK, wallets)
}

// GetCustomerWallets godoc
// @Summary Get Customer Wallets
// @ID getCustomerWallets
// @Description Use when resolving wallets by external customer id or lookup key (e.g. from your app's user id). Supports optional real-time balance and expand.
// @Tags Wallets
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param request query dto.GetCustomerWalletsRequest true "Get customer wallets request"
// @Success 200 {array} dto.WalletResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /customers/wallets [get]
func (h *WalletHandler) GetCustomerWallets(c *gin.Context) {
	var req dto.GetCustomerWalletsRequest
	// All data is present in the query params
	if err := c.ShouldBindQuery(&req); err != nil {
		h.logger.Error(c.Request.Context(), "Failed to bind query parameters", "error", err)
		c.Error(ierr.WithError(err).
			WithHint("Invalid request format").
			Mark(ierr.ErrValidation))
		return
	}

	// Parse optional x-max-live header (value in seconds)
	if maxLiveStr := c.GetHeader("x-max-live"); maxLiveStr != "" {
		if maxLive, err := strconv.ParseInt(maxLiveStr, 10, 64); err == nil && maxLive > 0 {
			req.MaxLiveSeconds = &maxLive
		}
	}

	// Parse and validate expand parameter
	expand := types.NewExpand(req.Expand)
	if !expand.IsEmpty() {
		if err := expand.Validate(types.WalletBalanceExpandConfig); err != nil {
			c.Error(err)
			return
		}
	}

	// Get wallets
	wallets, err := h.walletService.GetCustomerWallets(c.Request.Context(), &req)
	if err != nil {
		h.logger.Error(c.Request.Context(), "Failed to get customer wallets", "error", err)
		c.Error(err)
		return
	}

	// Handle expand: credits_available_breakdown
	if expand.Has(types.ExpandCreditsAvailableBreakdown) && req.IncludeRealTimeBalance {
		for _, wallet := range wallets {
			if wallet.Wallet != nil {
				breakdown, err := h.walletService.GetCreditsAvailableBreakdown(c.Request.Context(), wallet.Wallet.ID)
				if err != nil {
					h.logger.Error(c.Request.Context(), "failed to get credits available breakdown",
						"error", err,
						"wallet_id", wallet.Wallet.ID)
					// Don't fail the request, just log the error and continue without breakdown
				} else {
					wallet.CreditsAvailableBreakdown = breakdown
				}
			}
		}
	}

	c.JSON(http.StatusOK, wallets)
}

// GetWalletByID godoc
// @Summary Get wallet
// @ID getWallet
// @Description Use when you need to load a single wallet (e.g. for a balance or settings view).
// @Tags Wallets
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Wallet ID"
// @Success 200 {object} dto.WalletResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /wallets/{id} [get]
func (h *WalletHandler) GetWalletByID(c *gin.Context) {
	walletID := c.Param("id")
	if walletID == "" {
		c.Error(ierr.NewError("wallet_id is required").
			WithHint("Wallet ID is required").
			Mark(ierr.ErrValidation))
		return
	}

	wallet, err := h.walletService.GetWalletByID(c.Request.Context(), walletID)
	if err != nil {
		h.logger.Error(c.Request.Context(), "Failed to get wallet", "error", err)
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, wallet)
}

// GetWalletTransactions godoc
// @Summary Get wallet transactions
// @ID getWalletTransactions
// @Description Use when showing transaction history for a wallet (e.g. credit/debit log or audit). Returns a paginated list; supports limit, offset, and filters.
// @Tags Wallets
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Wallet ID"
// @Param filter query types.WalletTransactionFilter false "Filter"
// @Success 200 {object} dto.ListWalletTransactionsResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /wallets/{id}/transactions [get]
func (h *WalletHandler) GetWalletTransactions(c *gin.Context) {
	walletID := c.Param("id")
	if walletID == "" {
		c.Error(ierr.NewError("wallet_id is required").
			WithHint("Wallet ID is required").
			Mark(ierr.ErrValidation))
		return
	}

	var filter types.WalletTransactionFilter
	if err := c.ShouldBindQuery(&filter); err != nil {
		h.logger.Error(c.Request.Context(), "Failed to bind query", "error", err)
		c.Error(ierr.WithError(err).
			WithHint("Invalid filter parameters").
			Mark(ierr.ErrValidation))
		return
	}

	if filter.GetLimit() == 0 {
		filter.Limit = lo.ToPtr(types.GetDefaultFilter().Limit)
	}

	transactions, err := h.walletService.GetWalletTransactions(c.Request.Context(), walletID, &filter)
	if err != nil {
		h.logger.Error(c.Request.Context(), "Failed to get wallet transactions", "error", err)
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, transactions)
}

// TopUpWallet godoc
// @Summary Top up wallet
// @ID topUpWallet
// @Description Use when adding funds to a wallet (e.g. top-up, refund, or manual credit). Supports optional idempotency via reference.
// @Tags Wallets
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Wallet ID"
// @Param request body dto.TopUpWalletRequest true "Top up request"
// @Success 200 {object} dto.TopUpWalletResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /wallets/{id}/top-up [post]
func (h *WalletHandler) TopUpWallet(c *gin.Context) {
	walletID := c.Param("id")
	if walletID == "" {
		c.Error(ierr.NewError("wallet_id is required").
			WithHint("Wallet ID is required").
			Mark(ierr.ErrValidation))
		return
	}

	var req dto.TopUpWalletRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		h.logger.Error(c.Request.Context(), "Failed to bind JSON", "error", err)
		c.Error(ierr.WithError(err).
			WithHint("Invalid request format").
			Mark(ierr.ErrValidation))
		return
	}

	wallet, err := h.walletService.TopUpWallet(c.Request.Context(), walletID, &req)
	if err != nil {
		h.logger.Error(c.Request.Context(), "Failed to top up wallet", "error", err)
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, wallet)
}

// GetWalletBalance godoc
// @Summary Get wallet balance
// @ID getWalletBalance
// @Description Use when displaying or checking current wallet balance (e.g. before charging or in a portal). Supports optional expand for credits breakdown and from_cache.
// @Tags Wallets
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Wallet ID"
// @Param expand query string false "Expand fields (e.g., credits_available_breakdown)"
// @Success 200 {object} dto.WalletBalanceResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /wallets/{id}/balance/real-time [get]
func (h *WalletHandler) GetWalletBalance(c *gin.Context) {
	walletID := c.Param("id")
	if walletID == "" {
		c.Error(ierr.NewError("wallet_id is required").
			WithHint("Wallet ID is required").
			Mark(ierr.ErrValidation))
		return
	}

	// Parse and validate expand parameter
	expandParam := c.Query("expand")
	expand := types.NewExpand(expandParam)
	if !expand.IsEmpty() {
		if err := expand.Validate(types.WalletBalanceExpandConfig); err != nil {
			c.Error(err)
			return
		}
	}

	fromCache := c.Query("from_cache") == "true"
	// Get wallet balance
	var balance *dto.WalletBalanceResponse
	var err error
	if fromCache {
		balance, err = h.walletService.GetWalletBalanceFromCache(c.Request.Context(), walletID, nil)
	} else {
		balance, err = h.walletService.GetWalletBalanceV2(c.Request.Context(), walletID)
	}

	if err != nil {
		h.logger.Error(c.Request.Context(), "Failed to get wallet balance", "error", err)
		c.Error(err)
		return
	}

	// Handle expand: credits_available_breakdown
	if expand.Has(types.ExpandCreditsAvailableBreakdown) {
		breakdown, err := h.walletService.GetCreditsAvailableBreakdown(c.Request.Context(), walletID)
		if err != nil {
			h.logger.Error(c.Request.Context(), "failed to get credits available breakdown",
				"error", err,
				"wallet_id", walletID)
			// Don't fail the request, just log the error and continue without breakdown
		} else {
			balance.CreditsAvailableBreakdown = breakdown
		}
	}

	c.JSON(http.StatusOK, balance)
}

func (h *WalletHandler) GetWalletBalanceForceCached(c *gin.Context) {
	walletID := c.Param("id")
	if walletID == "" {
		c.Error(ierr.NewError("wallet_id is required").
			WithHint("Wallet ID is required").
			Mark(ierr.ErrValidation))
		return
	}

	// Parse and validate expand parameter
	expandParam := c.Query("expand")
	expand := types.NewExpand(expandParam)
	if !expand.IsEmpty() {
		if err := expand.Validate(types.WalletBalanceExpandConfig); err != nil {
			c.Error(err)
			return
		}
	}

	// Parse optional x-max-live header (value in seconds)
	var maxLiveSeconds *int64
	if maxLiveStr := c.GetHeader("x-max-live"); maxLiveStr != "" {
		if maxLive, err := strconv.ParseInt(maxLiveStr, 10, 64); err == nil && maxLive > 0 {
			maxLiveSeconds = &maxLive
		}
	}

	// Get wallet balance
	balance, err := h.walletService.GetWalletBalanceFromCache(c.Request.Context(), walletID, maxLiveSeconds)
	if err != nil {
		h.logger.Error(c.Request.Context(), "Failed to get wallet balance", "error", err)
		c.Error(err)
		return
	}

	// Handle expand: credits_available_breakdown
	if expand.Has(types.ExpandCreditsAvailableBreakdown) {
		breakdown, err := h.walletService.GetCreditsAvailableBreakdown(c.Request.Context(), walletID)
		if err != nil {
			h.logger.Error(c.Request.Context(), "failed to get credits available breakdown",
				"error", err,
				"wallet_id", walletID)
			// Don't fail the request, just log the error and continue without breakdown
		} else {
			balance.CreditsAvailableBreakdown = breakdown
		}
	}

	c.JSON(http.StatusOK, balance)
}

// TerminateWallet godoc
// @Summary Terminate a wallet
// @ID terminateWallet
// @Description Use when closing a customer wallet (e.g. churn or migration). Closes the wallet and applies remaining balance per policy (refund or forfeit).
// @Tags Wallets
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Wallet ID"
// @Success 200 {object} dto.WalletResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /wallets/{id}/terminate [post]
func (h *WalletHandler) TerminateWallet(c *gin.Context) {
	walletID := c.Param("id")
	if walletID == "" {
		c.Error(ierr.NewError("wallet_id is required").
			WithHint("Wallet ID is required").
			Mark(ierr.ErrValidation))
		return
	}

	err := h.walletService.TerminateWallet(c.Request.Context(), walletID)
	if err != nil {
		h.logger.Error(c.Request.Context(), "Failed to terminate wallet", "error", err)
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "wallet terminated successfully"})
}

// UpdateWallet godoc
// @Summary Update a wallet
// @ID updateWallet
// @Description Use when changing wallet settings (e.g. enabling or updating auto top-up thresholds).
// @Tags Wallets
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Wallet ID"
// @Param request body dto.UpdateWalletRequest true "Update wallet request"
// @Success 200 {object} dto.WalletResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /wallets/{id} [put]
func (h *WalletHandler) UpdateWallet(c *gin.Context) {
	ctx := c.Request.Context()
	id := c.Param("id")

	var req dto.UpdateWalletRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		h.logger.Error(c.Request.Context(), "Failed to bind JSON", "error", err)
		c.Error(ierr.WithError(err).
			WithHint("Invalid request format").
			Mark(ierr.ErrValidation))
		return
	}

	updated, err := h.walletService.UpdateWallet(ctx, id, &req)
	if err != nil {
		h.logger.Error(c.Request.Context(), "Failed to update wallet", "error", err)
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, dto.FromWallet(updated))
}

func (h *WalletHandler) ModifyWallet(c *gin.Context) {
	walletID := c.Param("id")
	if walletID == "" {
		c.Error(ierr.NewError("wallet_id is required").
			WithHint("Wallet ID is required").
			Mark(ierr.ErrValidation))
		return
	}

	var req dto.ModifyWalletRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		h.logger.Error(c.Request.Context(), "Failed to bind JSON", "error", err)
		c.Error(ierr.WithError(err).
			WithHint("Invalid request format").
			Mark(ierr.ErrValidation))
		return
	}

	modified, err := h.walletService.ModifyWallet(c.Request.Context(), walletID, &req)
	if err != nil {
		h.logger.Error(c.Request.Context(), "Failed to modify wallet", "error", err)
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, modified)
}

// ManualBalanceDebit godoc
// @Summary Debit wallet
// @ID debitWallet
// @Description Use when taking credits out of a customer's wallet for something they did (e.g. a credit-based product charging credits per export or search). Debits the given number of credits from an active wallet; a wallet that is not active returns an error. transaction_reason must be MANUAL_BALANCE_DEBIT. Send a non-empty idempotency_key that is unique per debit: reusing a non-empty key returns a 409 and debits nothing. Keys are shared by every wallet transaction in the environment, including top-ups and other wallets, so a 409 alone does not prove that this debit went through before. An empty key is accepted but gives no protection, so a retry with it debits again.
// @Description The debit is not refused when the balance is too low. Read the balance first (GET /wallets/{id}/balance/real-time) and block the action when real_time_credit_balance does not cover the debit. Do not rely on a response where is_cached_fallback is true: that balance can be older than the latest debits. Even a fresh check is not atomic: two debits at the same time can both pass it and take the balance below zero.
// @Tags Wallets
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Wallet ID"
// @Param request body dto.ManualBalanceDebitRequest true "Debit request"
// @Success 200 {object} dto.WalletResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request or wallet not active"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 409 {object} ierr.ErrorResponse "idempotency_key was already used in this environment; this request debited nothing"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /wallets/{id}/debit [post]
func (h *WalletHandler) ManualBalanceDebit(c *gin.Context) {
	walletID := c.Param("id")
	if walletID == "" {
		c.Error(ierr.NewError("wallet_id is required").
			WithHint("Wallet ID is required").
			Mark(ierr.ErrValidation))
		return
	}

	var req dto.ManualBalanceDebitRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		h.logger.Error(c.Request.Context(), "Failed to bind JSON", "error", err)
		c.Error(ierr.WithError(err).
			WithHint("Invalid request format").
			Mark(ierr.ErrValidation))
		return
	}

	wallet, err := h.walletService.ManualBalanceDebit(c.Request.Context(), walletID, &req)
	if err != nil {
		h.logger.Error(c.Request.Context(), "Failed to debit balance manually", "error", err)
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, wallet)
}

// @Summary Query wallet transactions
// @ID queryWalletTransaction
// @Description Use when searching or reporting on wallet transactions (e.g. cross-wallet history or reconciliation). Returns a paginated list; supports filtering by wallet, customer, type, date range.
// @Tags Wallets
// @x-scope "read"
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param filter body types.WalletTransactionFilter true "Filter"
// @Success 200 {object} dto.ListWalletTransactionsResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /wallets/transactions/search [post]
func (h *WalletHandler) QueryWalletTransactions(c *gin.Context) {
	var filter types.WalletTransactionFilter
	if err := c.ShouldBindJSON(&filter); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid filter parameters").
			Mark(ierr.ErrValidation))
		return
	}

	// Support expand as query parameter
	if expandParam := c.Query("expand"); expandParam != "" {
		if filter.QueryFilter == nil {
			filter.QueryFilter = types.NewDefaultQueryFilter()
		}
		filter.QueryFilter.Expand = &expandParam
	}

	if filter.GetLimit() == 0 {
		filter.Limit = lo.ToPtr(types.GetDefaultFilter().Limit)
	}

	resp, err := h.walletService.ListWalletTransactionsByFilter(c.Request.Context(), &filter)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

func (h *WalletHandler) ListWallets(c *gin.Context) {
	var filter types.WalletFilter
	if err := c.ShouldBindQuery(&filter); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid filter parameters").
			Mark(ierr.ErrValidation))
		return
	}

	if filter.QueryFilter == nil {
		filter.QueryFilter = types.NewDefaultQueryFilter()
	}
	if filter.GetLimit() == 0 {
		filter.Limit = lo.ToPtr(types.GetDefaultFilter().Limit)
	}

	// Parse and validate expand parameter
	var expand types.Expand
	if expandParam := c.Query("expand"); expandParam != "" {
		if filter.QueryFilter == nil {
			filter.QueryFilter = types.NewDefaultQueryFilter()
		}
		filter.QueryFilter.Expand = &expandParam

		expand = types.NewExpand(expandParam)
		if !expand.IsEmpty() {
			if err := expand.Validate(types.WalletBalanceExpandConfig); err != nil {
				c.Error(err)
				return
			}
		}
	}

	resp, err := h.walletService.GetWallets(c.Request.Context(), &filter)
	if err != nil {
		h.logger.Error(c.Request.Context(), "Failed to list wallets", "error", err)
		c.Error(err)
		return
	}

	// Convert domain models to DTOs
	items := make([]*dto.WalletResponse, len(resp.Items))
	for i, w := range resp.Items {
		items[i] = dto.FromWallet(w)

		// If expand is requested, add breakdown
		if expand.Has(types.ExpandCreditsAvailableBreakdown) {
			breakdown, err := h.walletService.GetCreditsAvailableBreakdown(c.Request.Context(), w.ID)
			if err != nil {
				h.logger.Error(c.Request.Context(), "failed to get credits available breakdown",
					"error", err,
					"wallet_id", w.ID)
				// Don't fail the request, just log the error and continue without breakdown
			} else {
				items[i].CreditsAvailableBreakdown = breakdown
			}
		}
	}

	response := &types.ListResponse[*dto.WalletResponse]{
		Items:      items,
		Pagination: resp.Pagination,
	}

	c.JSON(http.StatusOK, response)
}

// @Summary Query wallets
// @ID queryWallet
// @Description Use when listing or searching wallets (e.g. admin view or reporting). Returns a paginated list; supports filtering by customer and status.
// @Tags Wallets
// @x-scope "read"
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param filter body types.WalletFilter true "Filter"
// @Success 200 {object} types.ListResponse[dto.WalletResponse]
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /wallets/search [post]
func (h *WalletHandler) QueryWallets(c *gin.Context) {
	var filter types.WalletFilter
	if err := c.ShouldBindJSON(&filter); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid filter parameters").
			Mark(ierr.ErrValidation))
		return
	}

	if filter.GetLimit() == 0 {
		filter.Limit = lo.ToPtr(types.GetDefaultFilter().Limit)
	}

	// Parse and validate expand parameter
	var expand types.Expand
	if filter.QueryFilter != nil && filter.QueryFilter.Expand != nil {
		expand = types.NewExpand(*filter.QueryFilter.Expand)
		if !expand.IsEmpty() {
			if err := expand.Validate(types.WalletBalanceExpandConfig); err != nil {
				c.Error(err)
				return
			}
		}
	}

	resp, err := h.walletService.GetWallets(c.Request.Context(), &filter)
	if err != nil {
		h.logger.Error(c.Request.Context(), "Failed to list wallets", "error", err)
		c.Error(err)
		return
	}

	// Convert domain models to DTOs
	items := make([]*dto.WalletResponse, len(resp.Items))
	for i, w := range resp.Items {
		items[i] = dto.FromWallet(w)

		// If expand is requested, add breakdown
		if expand.Has(types.ExpandCreditsAvailableBreakdown) {
			breakdown, err := h.walletService.GetCreditsAvailableBreakdown(c.Request.Context(), w.ID)
			if err != nil {
				h.logger.Error(c.Request.Context(), "failed to get credits available breakdown",
					"error", err,
					"wallet_id", w.ID)
				// Don't fail the request, just log the error and continue without breakdown
			} else {
				items[i].CreditsAvailableBreakdown = breakdown
			}
		}
	}

	response := &types.ListResponse[*dto.WalletResponse]{
		Items:      items,
		Pagination: resp.Pagination,
	}

	c.JSON(http.StatusOK, response)
}
