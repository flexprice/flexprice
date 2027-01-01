package v1

import (
	"net/http"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/temporal/models"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
)

type PlanHandler struct {
	service            service.PlanService
	entitlementService service.EntitlementService
	creditGrantService service.CreditGrantService
	temporalService    temporalservice.TemporalService
	cfg                *config.Configuration
	log                *logger.Logger
}

func NewPlanHandler(
	service service.PlanService,
	entitlementService service.EntitlementService,
	creditGrantService service.CreditGrantService,
	temporalService temporalservice.TemporalService,
	cfg *config.Configuration,
	log *logger.Logger,
) *PlanHandler {
	return &PlanHandler{
		service:            service,
		entitlementService: entitlementService,
		creditGrantService: creditGrantService,
		temporalService:    temporalService,
		cfg:                cfg,
		log:                log,
	}
}

// @Summary Create plan
// @ID createPlan
// @Description Use when defining a new pricing plan (e.g. Free, Pro, Enterprise). Attach prices and entitlements; customers subscribe to plans.
// @Tags Plans
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param plan body dto.CreatePlanRequest true "Plan configuration"
// @Success 201 {object} dto.PlanResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /plans [post]
func (h *PlanHandler) CreatePlan(c *gin.Context) {
	var req dto.CreatePlanRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid request format").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.service.CreatePlan(c.Request.Context(), req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusCreated, resp)
}

// @Summary Get plan
// @ID getPlan
// @Description Use when you need to load a single plan (e.g. for display or to create a subscription).
// @Tags Plans
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Plan ID"
// @Success 200 {object} dto.PlanResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /plans/{id} [get]
func (h *PlanHandler) GetPlan(c *gin.Context) {
	id := c.Param("id")
	if id == "" {
		c.Error(ierr.NewError("plan ID is required").
			WithHint("Plan ID is required").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.service.GetPlan(c.Request.Context(), id)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

func (h *PlanHandler) ListPlans(c *gin.Context) {
	var filter types.PlanFilter
	if err := c.ShouldBindQuery(&filter); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid filter parameters").
			Mark(ierr.ErrValidation))
		return
	}

	if filter.GetLimit() == 0 {
		filter.Limit = lo.ToPtr(types.GetDefaultFilter().Limit)
	}

	resp, err := h.service.GetPlans(c.Request.Context(), &filter)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Update plan
// @ID updatePlan
// @Description Use when changing plan details (e.g. name, interval, or metadata). Partial update supported.
// @Tags Plans
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Plan ID"
// @Param plan body dto.UpdatePlanRequest true "Plan update"
// @Success 200 {object} dto.PlanResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /plans/{id} [put]
func (h *PlanHandler) UpdatePlan(c *gin.Context) {
	id := c.Param("id")
	if id == "" {
		c.Error(ierr.NewError("plan ID is required").
			WithHint("Plan ID is required").
			Mark(ierr.ErrValidation))
		return
	}

	var req dto.UpdatePlanRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid request format").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.service.UpdatePlan(c.Request.Context(), id, req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Delete plan
// @ID deletePlan
// @Description Use when retiring a plan (e.g. end-of-life). Existing subscriptions may be affected. Returns 200 with success message.
// @Tags Plans
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Plan ID"
// @Success 200 {object} dto.SuccessResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /plans/{id} [delete]
func (h *PlanHandler) DeletePlan(c *gin.Context) {
	id := c.Param("id")
	if id == "" {
		c.Error(ierr.NewError("plan ID is required").
			WithHint("Plan ID is required").
			Mark(ierr.ErrValidation))
		return
	}

	err := h.service.DeletePlan(c.Request.Context(), id)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "price deleted successfully"})
}

// @Summary Get plan entitlements
// @ID getPlanEntitlements
// @Description Use when checking what a plan includes (e.g. feature list or limits for display or gating).
// @Tags Entitlements
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Plan ID"
// @Success 200 {object} dto.ListEntitlementsResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /plans/{id}/entitlements [get]
func (h *PlanHandler) GetPlanEntitlements(c *gin.Context) {
	id := c.Param("id")
	if id == "" {
		c.Error(ierr.NewError("plan ID is required").
			WithHint("Plan ID is required").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.entitlementService.GetPlanEntitlements(c.Request.Context(), id)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Get plan credit grants
// @ID getPlanCreditGrants
// @Description Use when listing credits attached to a plan (e.g. included prepaid or promo credits).
// @Tags Credit Grants
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Plan ID"
// @Success 200 {object} dto.ListCreditGrantsResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /plans/{id}/creditgrants [get]
func (h *PlanHandler) GetPlanCreditGrants(c *gin.Context) {
	id := c.Param("id")
	if id == "" {
		c.Error(ierr.NewError("plan ID is required").
			WithHint("Plan ID is required").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.creditGrantService.GetCreditGrantsByPlan(c.Request.Context(), id)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Synchronize plan prices
// @ID syncPlanPrices
// @Description Use when you have changed plan prices and need to push them to all active subscriptions (e.g. global price update). Returns workflow ID.
// @Tags Plans
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Plan ID"
// @Success 200 {object} models.TemporalWorkflowResult
// @Failure 400 {object} ierr.ErrorResponse
// @Failure 404 {object} ierr.ErrorResponse
// @Failure 422 {object} ierr.ErrorResponse
// @Failure 500 {object} ierr.ErrorResponse
// @Router /plans/{id}/sync/subscriptions [post]
func (h *PlanHandler) SyncPlanPrices(c *gin.Context) {

	id := c.Param("id")

	if id == "" {
		c.Error(ierr.NewError("plan ID is required").
			WithHint("Plan ID is required").
			Mark(ierr.ErrValidation))
		return
	}
	// Verify that the plan exists
	_, err := h.service.GetPlan(c.Request.Context(), id)
	if err != nil {
		c.Error(err)
		return
	}
	// The workflow ID is fixed per plan, so Temporal rejects a second sync while one is running.
	workflowRun, err := h.temporalService.ExecuteWorkflow(c.Request.Context(), types.TemporalPriceSyncWorkflow, id)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, models.TemporalWorkflowResult{
		Message:    "price sync workflow started successfully",
		WorkflowID: workflowRun.GetID(),
		RunID:      workflowRun.GetRunID(),
	})
}

// @Summary Query plans
// @ID queryPlan
// @Description Use when listing or searching plans (e.g. plan picker or admin catalog). Returns a paginated list; supports filtering and sorting.
// @Tags Plans
// @x-scope "read"
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param filter body types.PlanFilter true "Filter"
// @Success 200 {object} dto.ListPlansResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /plans/search [post]
func (h *PlanHandler) QueryPlans(c *gin.Context) {
	var filter types.PlanFilter
	if err := c.ShouldBindJSON(&filter); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid filter parameters").
			Mark(ierr.ErrValidation))
		return
	}
	if filter.GetLimit() == 0 {
		filter.Limit = lo.ToPtr(types.GetDefaultFilter().Limit)
	}
	resp, err := h.service.GetPlans(c.Request.Context(), &filter)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Clone a plan
// @ID clonePlan
// @Description Clone an existing plan, copying its active prices, published entitlements, and published credit grants
// @Tags Plans
// @x-scope "write"
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Source Plan ID"
// @Param request body dto.ClonePlanRequest true "Clone configuration"
// @Success 201 {object} dto.PlanResponse
// @Failure 400 {object} ierr.ErrorResponse
// @Failure 404 {object} ierr.ErrorResponse
// @Failure 409 {object} ierr.ErrorResponse
// @Failure 500 {object} ierr.ErrorResponse
// @Router /plans/{id}/clone [post]
func (h *PlanHandler) ClonePlan(c *gin.Context) {
	id := c.Param("id")
	if id == "" {
		c.Error(ierr.NewError("plan ID is required").
			WithHint("Plan ID is required").
			Mark(ierr.ErrValidation))
		return
	}

	var req dto.ClonePlanRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid request format").
			Mark(ierr.ErrValidation))
		return
	}

	resp, err := h.service.ClonePlan(c.Request.Context(), id, req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusCreated, resp)
}

// SyncPlanPricesV2 publishes the plan's unpublished price changes to every subscription and starts
// the publish run. With nothing to publish it still starts the run of the latest version.
//
// Deprecated: use PublishPlanVersion with the everyone audience.
func (h *PlanHandler) SyncPlanPricesV2(c *gin.Context) {
	id := c.Param("id")
	if id == "" {
		c.Error(ierr.NewError("plan ID is required").
			WithHint("Plan ID is required").
			Mark(ierr.ErrValidation))
		return
	}

	ctx := c.Request.Context()
	req := dto.PublishPlanVersionRequest{Audience: types.PlanVersionAudienceEveryone}
	if _, err := h.service.PublishPlanVersion(ctx, id, req); err != nil && !ierr.IsInvalidOperation(err) {
		c.Error(err)
		return
	}

	// The workflow ID is fixed per plan, so Temporal rejects a second sync while one is running.
	workflowRun, err := h.temporalService.ExecuteWorkflow(ctx, types.TemporalPlanVersionPublishWorkflow, id)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, models.TemporalWorkflowResult{
		Message:    "price sync v2 workflow started",
		WorkflowID: workflowRun.GetID(),
		RunID:      workflowRun.GetRunID(),
	})
}

// @Summary List plan versions
// @ID listPlanVersions
// @Description Use when showing a plan's version history. Returns the plan's versions newest first by default, with the usage prices each added and ended and how many subscriptions are on it. Supports pagination and filtering by version, audience and publish time.
// @Tags Plans
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Plan ID"
// @Param filter query types.PlanVersionFilter false "Filter"
// @Success 200 {object} dto.ListPlanVersionsResponse
// @Failure 400 {object} ierr.ErrorResponse
// @Failure 404 {object} ierr.ErrorResponse
// @Failure 500 {object} ierr.ErrorResponse
// @Router /plans/{id}/versions [get]
func (h *PlanHandler) ListPlanVersions(c *gin.Context) {
	id := c.Param("id")
	if id == "" {
		c.Error(ierr.NewError("plan ID is required").
			WithHint("Plan ID is required").
			Mark(ierr.ErrValidation))
		return
	}

	var filter types.PlanVersionFilter
	if err := c.ShouldBindQuery(&filter); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid filter parameters").
			Mark(ierr.ErrValidation))
		return
	}

	if filter.GetLimit() == 0 {
		filter.Limit = lo.ToPtr(types.GetDefaultFilter().Limit)
	}

	resp, err := h.service.ListPlanVersions(c.Request.Context(), id, &filter)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// @Summary Publish plan version
// @ID publishPlanVersion
// @Description Use after changing a plan's prices. Publishes the unpublished price changes as the plan's next version to the chosen audience: new contracts only, or every existing subscription too. With nothing unpublished it starts the latest version's run again, to retry a run that failed or did not start. Returns 400 when the plan has never been published and has nothing to publish, and 409 while a publish is already running.
// @Tags Plans
// @x-scope "write"
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param id path string true "Plan ID"
// @Param request body dto.PublishPlanVersionRequest true "Audience"
// @Success 200 {object} dto.PublishPlanVersionResponse
// @Failure 400 {object} ierr.ErrorResponse
// @Failure 404 {object} ierr.ErrorResponse
// @Failure 409 {object} ierr.ErrorResponse
// @Failure 500 {object} ierr.ErrorResponse
// @Router /plans/{id}/versions/publish [post]
func (h *PlanHandler) PublishPlanVersion(c *gin.Context) {
	id := c.Param("id")
	if id == "" {
		c.Error(ierr.NewError("plan ID is required").
			WithHint("Plan ID is required").
			Mark(ierr.ErrValidation))
		return
	}

	var req dto.PublishPlanVersionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid request format").
			Mark(ierr.ErrValidation))
		return
	}

	ctx := c.Request.Context()
	resp, err := h.service.PublishPlanVersion(ctx, id, req)
	if err != nil {
		c.Error(err)
		return
	}

	// The workflow ID is fixed per plan, so Temporal rejects a second publish while one is running.
	// The version stays committed, and version_status counts the subscriptions it has not reached.
	workflowRun, err := h.temporalService.ExecuteWorkflow(ctx, types.TemporalPlanVersionPublishWorkflow, id)
	if err != nil {
		h.log.Error(ctx, "failed to start plan version publish",
			"error", err,
			"plan_id", id,
			"version", resp.Version)
		c.Error(err)
		return
	}
	resp.WorkflowID = workflowRun.GetID()
	resp.RunID = workflowRun.GetRunID()

	c.JSON(http.StatusOK, resp)
}
