package service

import (
	"context"
	"fmt"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/domain/creditgrant"
	domainCreditGrantApplication "github.com/flexprice/flexprice/internal/domain/creditgrantapplication"
	"github.com/flexprice/flexprice/internal/domain/proration"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/idempotency"
	"github.com/flexprice/flexprice/internal/types"
)

const (
	creditGrantApplyLockTTL           = 30 * time.Second
	creditGrantApplyLockAttempts      = 40
	creditGrantApplyLockRetryInterval = 250 * time.Millisecond
)

// CreditGrantService defines the interface for credit grant service
type CreditGrantService interface {
	// CreateCreditGrant creates a new credit grant
	CreateCreditGrant(ctx context.Context, req dto.CreateCreditGrantRequest) (*dto.CreditGrantResponse, error)

	// GetCreditGrant retrieves a credit grant by ID
	GetCreditGrant(ctx context.Context, id string) (*dto.CreditGrantResponse, error)

	// ListCreditGrants retrieves credit grants based on filter
	ListCreditGrants(ctx context.Context, filter *types.CreditGrantFilter) (*dto.ListCreditGrantsResponse, error)

	// UpdateCreditGrant updates an existing credit grant
	UpdateCreditGrant(ctx context.Context, id string, req dto.UpdateCreditGrantRequest) (*dto.CreditGrantResponse, error)

	// DeleteCreditGrant deletes a credit grant by ID
	DeleteCreditGrant(ctx context.Context, req dto.DeleteCreditGrantRequest) error

	// GetCreditGrantsByPlan retrieves credit grants for a specific plan
	GetCreditGrantsByPlan(ctx context.Context, planID string) (*dto.ListCreditGrantsResponse, error)

	// GetCreditGrantsBySubscription retrieves credit grants for a specific subscription
	GetCreditGrantsBySubscription(ctx context.Context, subscriptionID string) (*dto.ListCreditGrantsResponse, error)

	// GetCreditGrantsByAddon retrieves ADDON-scoped credit grants for a specific addon
	GetCreditGrantsByAddon(ctx context.Context, addonID string) (*dto.ListCreditGrantsResponse, error)

	// GetCreditGrantsByAddonIDs retrieves ADDON-scoped credit grants for several addons
	// in one read, keyed by addon ID. Addons with no grants are absent from the map.
	GetCreditGrantsByAddonIDs(ctx context.Context, addonIDs []string) (map[string][]*dto.CreditGrantResponse, error)

	// NOTE: THIS IS ONLY FOR CRON JOB SHOULD NOT BE USED ELSEWHERE IN OTHER WORKFLOWS
	// This runs every 15 mins
	// ProcessScheduledCreditGrantApplications processes scheduled credit grant applications
	ProcessScheduledCreditGrantApplications(ctx context.Context) (*dto.ProcessScheduledCreditGrantApplicationsResponse, error)

	// InitializeCreditGrantWorkflow initializes the workflow for a credit grant
	// This creates the first CGA and triggers eager application if applicable
	InitializeCreditGrantWorkflow(ctx context.Context, cg creditgrant.CreditGrant, prorationCfg *dto.FirstPeriodProration) (*creditgrant.CreditGrant, error)

	// ProcessCreditGrantApplication processes a single credit grant application
	// Use this to manually trigger processing of a pending/failed application
	ProcessCreditGrantApplication(ctx context.Context, applicationID string) error

	// CreateSubscriptionCreditGrants materializes the given credit grants onto a subscription,
	// anchoring the grant chain at the request's start date
	CreateSubscriptionCreditGrants(ctx context.Context, req dto.CreateSubscriptionCreditGrantsRequest) error

	// CancelFutureSubscriptionGrants cancels all future credit grants for this subscription
	// Sets the grant end date to the effective cancellation date (defaults to now if not provided), then archives the grants
	CancelFutureSubscriptionGrants(ctx context.Context, req dto.CancelFutureSubscriptionGrantsRequest) error

	// ListCreditGrantApplications retrieves credit grant applications based on filter
	ListCreditGrantApplications(ctx context.Context, filter *types.CreditGrantApplicationFilter) (*dto.ListCreditGrantApplicationsResponse, error)

	// ShouldGateApplicationOnPayment reports whether a recurring CGA waits for its renewal invoice to be paid.
	ShouldGateApplicationOnPayment(ctx context.Context, sub *subscription.Subscription, cga *domainCreditGrantApplication.CreditGrantApplication) (bool, error)
}

type creditGrantService struct {
	ServiceParams
}

func NewCreditGrantService(
	serviceParams ServiceParams,
) CreditGrantService {
	return &creditGrantService{
		ServiceParams: serviceParams,
	}
}

// creditGrantFollowsBilling reports whether a grant recurs on the subscription's billing period,
// the only case its first period is prorated: a onetime grant is a fixed lump, and a monthly grant
// on an annual subscription keeps recurring monthly.
// e.g. monthly 1000-credit grant on a calendar monthly sub from Jan 15: 548.39 now, 1000 every Feb 1 onward.
func creditGrantFollowsBilling(req dto.CreateCreditGrantRequest, sub *subscription.Subscription) bool {
	if req.Cadence != types.CreditGrantCadenceRecurring || req.Period == nil {
		return false
	}

	period, err := types.GetBillingPeriodFromCreditGrantPeriod(lo.FromPtr(req.Period))
	return err == nil && period == sub.BillingPeriod && lo.FromPtrOr(req.PeriodCount, 1) == max(sub.BillingPeriodCount, 1)
}

func (s *creditGrantService) CreateCreditGrant(ctx context.Context, req dto.CreateCreditGrantRequest) (*dto.CreditGrantResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	// Validate plan if plan_id is provided (plan_id presence is validated in DTO)
	if req.PlanID != nil && lo.FromPtr(req.PlanID) != "" {
		plan, err := s.PlanRepo.Get(ctx, lo.FromPtr(req.PlanID))
		if err != nil {
			return nil, err
		}
		if plan == nil {
			return nil, ierr.NewError("plan not found").
				WithHint(fmt.Sprintf("Plan with ID %s does not exist", lo.FromPtr(req.PlanID))).
				WithReportableDetails(map[string]interface{}{
					"plan_id": lo.FromPtr(req.PlanID),
				}).
				Mark(ierr.ErrNotFound)
		}

		if plan.Status != types.StatusPublished {
			return nil, ierr.NewError("plan is not published").
				WithHint("Plan is not published").
				WithReportableDetails(map[string]interface{}{
					"plan_id": lo.FromPtr(req.PlanID),
				}).
				Mark(ierr.ErrValidation)
		}
	}

	// Validate addon if addon_id is provided (addon_id presence is validated in DTO)
	if req.AddonID != nil && lo.FromPtr(req.AddonID) != "" {
		addon, err := s.AddonRepo.GetByID(ctx, lo.FromPtr(req.AddonID))
		if err != nil {
			return nil, err
		}
		if addon == nil {
			return nil, ierr.NewError("addon not found").
				WithHint(fmt.Sprintf("Addon with ID %s does not exist", lo.FromPtr(req.AddonID))).
				WithReportableDetails(map[string]interface{}{
					"addon_id": lo.FromPtr(req.AddonID),
				}).
				Mark(ierr.ErrNotFound)
		}

		if addon.Status != types.StatusPublished {
			return nil, ierr.NewError("addon is not published").
				WithHint("Addon is not published").
				WithReportableDetails(map[string]interface{}{
					"addon_id": lo.FromPtr(req.AddonID),
				}).
				Mark(ierr.ErrValidation)
		}
	}

	// Validate based on scope
	switch req.Scope {
	case types.CreditGrantScopePlan:
		existingGrants, err := s.GetCreditGrantsByPlan(ctx, lo.FromPtr(req.PlanID))
		if err != nil {
			return nil, err
		}

		if len(existingGrants.Items) > 0 {
			validationError := ierr.NewError("all credit grants for a plan must have the same conversion_rate and topup_conversion_rate").
				WithHint("All credit grants for a plan must have the same conversion rates").
				Mark(ierr.ErrValidation)

			for _, existingGrant := range existingGrants.Items {
				// Check if conversion_rate doesn't match
				if (req.ConversionRate == nil) != (existingGrant.ConversionRate == nil) ||
					(req.ConversionRate != nil && !req.ConversionRate.Equal(lo.FromPtr(existingGrant.ConversionRate))) {
					return nil, validationError
				}

				// Check if topup_conversion_rate doesn't match
				if (req.TopupConversionRate == nil) != (existingGrant.TopupConversionRate == nil) ||
					(req.TopupConversionRate != nil && !req.TopupConversionRate.Equal(lo.FromPtr(existingGrant.TopupConversionRate))) {
					return nil, validationError
				}
			}
		}
	case types.CreditGrantScopeAddon:
		existingGrants, err := s.GetCreditGrantsByAddon(ctx, lo.FromPtr(req.AddonID))
		if err != nil {
			return nil, err
		}

		if len(existingGrants.Items) > 0 {
			validationError := ierr.NewError("all credit grants for an addon must have the same conversion_rate and topup_conversion_rate").
				WithHint("All credit grants for an addon must have the same conversion rates").
				Mark(ierr.ErrValidation)

			for _, existingGrant := range existingGrants.Items {
				// Check if conversion_rate doesn't match
				if (req.ConversionRate == nil) != (existingGrant.ConversionRate == nil) ||
					(req.ConversionRate != nil && !req.ConversionRate.Equal(lo.FromPtr(existingGrant.ConversionRate))) {
					return nil, validationError
				}

				// Check if topup_conversion_rate doesn't match
				if (req.TopupConversionRate == nil) != (existingGrant.TopupConversionRate == nil) ||
					(req.TopupConversionRate != nil && !req.TopupConversionRate.Equal(lo.FromPtr(existingGrant.TopupConversionRate))) {
					return nil, validationError
				}
			}
		}
	case types.CreditGrantScopeSubscription:
		// Validate subscription exists and is not cancelled (subscription_id presence is validated in DTO)
		sub, err := s.SubRepo.Get(ctx, lo.FromPtr(req.SubscriptionID))
		if err != nil {
			return nil, err
		}
		if sub == nil {
			return nil, ierr.NewError("subscription not found").
				WithHint(fmt.Sprintf("Subscription with ID %s does not exist", lo.FromPtr(req.SubscriptionID))).
				WithReportableDetails(map[string]interface{}{
					"subscription_id": lo.FromPtr(req.SubscriptionID),
				}).
				Mark(ierr.ErrNotFound)
		}

		if sub.SubscriptionStatus == types.SubscriptionStatusCancelled {
			return nil, ierr.NewError("subscription is cancelled").
				WithHint("Subscription is cancelled").
				WithReportableDetails(map[string]interface{}{
					"subscription_id": lo.FromPtr(req.SubscriptionID),
				}).
				Mark(ierr.ErrValidation)
		}

		// Validate credit grant dates against subscription dates (start_date presence is validated in DTO)
		if req.StartDate.Before(sub.StartDate) {
			return nil, ierr.NewError("credit grant start_date must be greater than or equal to subscription start_date").
				WithHint("Credit grant start date cannot be before subscription start date").
				WithReportableDetails(map[string]interface{}{
					"credit_grant_start_date": req.StartDate,
					"subscription_start_date": sub.StartDate,
				}).
				Mark(ierr.ErrValidation)
		}

		if req.EndDate != nil {
			if sub.EndDate != nil && req.EndDate.After(lo.FromPtr(sub.EndDate)) {
				return nil, ierr.NewError("credit grant end_date must be less than or equal to subscription end_date").
					WithHint("Credit grant end date cannot be after subscription end date").
					WithReportableDetails(map[string]interface{}{
						"credit_grant_end_date": req.EndDate,
						"subscription_end_date": sub.EndDate,
					}).
					Mark(ierr.ErrValidation)
			}
		}

		// Only a grant on the subscription's billing period has a first period to prorate or align.
		if !creditGrantFollowsBilling(req, sub) {
			req.FirstPeriodProration = nil
		} else if req.FirstPeriodProration == nil && req.ProrationBehavior != "" {
			req.FirstPeriodProration = newSubscriptionGrantService(s.ServiceParams).creditGrantProration(
				ctx, sub, lo.FromPtr(req.StartDate), req.ProrationBehavior, grantProrationSourceCreditGrantCreate)
		}
		if req.FirstPeriodProration != nil {
			req.CreditGrantAnchor = lo.ToPtr(req.FirstPeriodProration.PeriodEnd)
		}

		// Set credit grant anchor to start date if not provided
		if req.CreditGrantAnchor == nil && req.StartDate != nil {
			req.CreditGrantAnchor = req.StartDate
		}

		// Validate billing anchor against subscription dates
		if req.CreditGrantAnchor != nil {
			if req.CreditGrantAnchor.Before(sub.StartDate) {
				return nil, ierr.NewError("credit_grant_anchor must be greater than or equal to subscription start_date").
					WithHint("Credit grant anchor cannot be before subscription start date").
					WithReportableDetails(map[string]interface{}{
						"credit_grant_anchor":     req.CreditGrantAnchor,
						"subscription_start_date": sub.StartDate,
					}).
					Mark(ierr.ErrValidation)
			}
			if sub.EndDate != nil && req.CreditGrantAnchor.After(lo.FromPtr(sub.EndDate)) {
				return nil, ierr.NewError("credit_grant_anchor must be less than or equal to subscription end_date").
					WithHint("Credit grant anchor cannot be after subscription end date").
					WithReportableDetails(map[string]interface{}{
						"credit_grant_anchor":   req.CreditGrantAnchor,
						"subscription_end_date": sub.EndDate,
					}).
					Mark(ierr.ErrValidation)
			}
		}
	}

	// Create credit grant
	cg := req.ToCreditGrant(ctx)
	cg, err := s.CreditGrantRepo.Create(ctx, cg)
	if err != nil {
		return nil, err
	}

	// Initialize workflow
	if cg.Scope == types.CreditGrantScopeSubscription {
		cg, err = s.InitializeCreditGrantWorkflow(ctx, lo.FromPtr(cg), req.FirstPeriodProration)
		if err != nil {
			return nil, err
		}
	}

	response := &dto.CreditGrantResponse{CreditGrant: cg}
	return response, nil
}

// initializeCreditGrantWorkflow creates the grant's first application. When
// prorationCfg is set, that first application covers only part of a billing period
// and its credits are scaled accordingly; later periods are whole and always grant
// the full amount, which is why the config is never persisted on the grant.
func (s *creditGrantService) InitializeCreditGrantWorkflow(
	ctx context.Context,
	cg creditgrant.CreditGrant,
	prorationCfg *dto.FirstPeriodProration,
) (*creditgrant.CreditGrant, error) {

	// 3. Calculate period for the first application
	periodStart := lo.FromPtr(cg.StartDate)
	var periodEnd *time.Time = nil

	// 4. Fetch subscription to get current status for subscription_status_at_application
	var subscription *subscription.Subscription
	if cg.SubscriptionID != nil && lo.FromPtr(cg.SubscriptionID) != "" {
		sub, err := s.SubRepo.Get(ctx, lo.FromPtr(cg.SubscriptionID))
		if err != nil {
			return nil, err
		}
		subscription = sub
	}

	if cg.Cadence == types.CreditGrantCadenceRecurring {
		if prorationCfg != nil {
			// A prorated grant's first period is deliberately short: it ends where the
			// subscription's billing period does. It is set directly rather than derived
			// from the anchor because NextBillingDate has no short-first-period rule for
			// annual cycles, and overshoots when the period spans multiple weeks.
			periodEnd = lo.ToPtr(prorationCfg.PeriodEnd)
		} else {
			var err error
			var calculatedPeriodEnd time.Time
			_, calculatedPeriodEnd, err = CalculateNextCreditGrantPeriod(cg, periodStart, subscription.Timezone)
			if err != nil {
				return nil, err
			}
			periodEnd = lo.ToPtr(calculatedPeriodEnd)
		}
	}

	// 5. Create the first CGA record in Pending status
	var applicationReason types.CreditGrantApplicationReason
	if cg.Cadence == types.CreditGrantCadenceRecurring {
		applicationReason = types.ApplicationReasonFirstTimeRecurringCreditGrant
	} else {
		applicationReason = types.ApplicationReasonOnetimeCreditGrant
	}

	credits := cg.Credits
	var prorationMetadata types.Metadata
	if prorationCfg != nil && prorationCfg.Prorate {
		serviceablePeriod := types.Period{Start: prorationCfg.ProrationDate, End: prorationCfg.PeriodEnd}
		coefficient, full, err := proration.CalculateProrationCoefficient(
			subscription,
			subscription.BillingPeriod,
			subscription.BillingPeriodCount,
			serviceablePeriod,
			types.StrategySecondBased,
		)
		if err != nil {
			return nil, err
		}
		credits = cg.Credits.Mul(coefficient).Round(types.GetCurrencyPrecision(subscription.Currency))
		prorationMetadata = proration.AuditMetadata(proration.AuditParams{
			Source:        prorationCfg.Source,
			Coefficient:   coefficient,
			OriginalKey:   "proration_original_credits",
			OriginalValue: cg.Credits,
			PeriodStart:   full.Start,
			PeriodEnd:     full.End,
			ProrationDate: prorationCfg.ProrationDate,
			Strategy:      types.StrategySecondBased,
		})

		s.Logger.Info(ctx, "prorating first credit grant application",
			"grant_id", cg.ID,
			"subscription_id", lo.FromPtr(cg.SubscriptionID),
			"coefficient", coefficient.String(),
			"original_credits", cg.Credits.String(),
			"prorated_credits", credits.String())
	}

	cgaReq := dto.CreateCreditGrantApplicationRequest{
		CreditGrantID:                   cg.ID,
		SubscriptionID:                  lo.FromPtr(cg.SubscriptionID),
		ScheduledFor:                    periodStart,
		PeriodStart:                     periodStart,
		PeriodEnd:                       periodEnd,
		ApplicationReason:               applicationReason,
		Credits:                         credits,
		SubscriptionStatusAtApplication: subscription.SubscriptionStatus,
		IdempotencyKey:                  s.generateIdempotencyKey(lo.ToPtr(cg), lo.ToPtr(periodStart), periodEnd),
		Metadata:                        prorationMetadata,
	}

	if err := cgaReq.Validate(); err != nil {
		return nil, err
	}

	cga := cgaReq.ToCreditGrantApplication(ctx)
	if err := s.CreditGrantApplicationRepo.Create(ctx, cga); err != nil {
		s.Logger.Error(ctx, "failed to create initial CGA record", "error", err, "grant_id", cg.ID)
		return nil, err
	}

	// 6. Eager application: if the application is due now or in the past, process it
	// immediately.
	if !cga.ScheduledFor.After(clock.Now()) {
		// Use a background context or a sub-context to avoid blocking the main creation if processing fails
		// Though for initialization, we might want it to be synchronous if it fails due to validation
		if err := s.processCatchUpApplications(ctx, cga); err != nil {
			s.Logger.Error(ctx, "failed to process initial CGA eagerly", "error", err, "cga_id", cga.ID)
		}
	}

	return lo.ToPtr(cg), nil
}

func (s *creditGrantService) GetCreditGrant(ctx context.Context, id string) (*dto.CreditGrantResponse, error) {
	result, err := s.CreditGrantRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	response := &dto.CreditGrantResponse{CreditGrant: result}
	return response, nil
}

func (s *creditGrantService) ListCreditGrants(ctx context.Context, filter *types.CreditGrantFilter) (*dto.ListCreditGrantsResponse, error) {
	if filter == nil {
		filter = types.NewDefaultCreditGrantFilter()
	}

	if filter.QueryFilter == nil {
		filter.QueryFilter = types.NewDefaultQueryFilter()
	}

	creditGrants, err := s.CreditGrantRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	count, err := s.CreditGrantRepo.Count(ctx, filter)
	if err != nil {
		return nil, err
	}

	response := &dto.ListCreditGrantsResponse{
		Items: make([]*dto.CreditGrantResponse, len(creditGrants)),
	}

	for i, cg := range creditGrants {
		response.Items[i] = &dto.CreditGrantResponse{CreditGrant: cg}
	}

	response.Pagination = types.NewPaginationResponse(
		count,
		filter.GetLimit(),
		filter.GetOffset(),
	)

	return response, nil
}

func (s *creditGrantService) UpdateCreditGrant(ctx context.Context, id string, req dto.UpdateCreditGrantRequest) (*dto.CreditGrantResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	existing, err := s.CreditGrantRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	// Update fields if provided
	if req.Name != nil {
		existing.Name = *req.Name
	}
	if req.Metadata != nil {
		existing.Metadata = *req.Metadata
	}

	// Validate updated credit grant
	if err := existing.Validate(); err != nil {
		return nil, err
	}

	updated, err := s.CreditGrantRepo.Update(ctx, existing)
	if err != nil {
		return nil, err
	}

	if req.EndDate != nil {
		err = s.DeleteCreditGrant(ctx, dto.DeleteCreditGrantRequest{CreditGrantID: id, EffectiveDate: req.EndDate})
		if err != nil {
			return nil, err
		}
	}

	response := &dto.CreditGrantResponse{CreditGrant: updated}
	return response, nil
}

func (s *creditGrantService) DeleteCreditGrant(ctx context.Context, req dto.DeleteCreditGrantRequest) error {

	if err := req.Validate(); err != nil {
		return err
	}

	grant, err := s.CreditGrantRepo.Get(ctx, req.CreditGrantID)
	if err != nil {
		return err
	}

	if grant.Status != types.StatusPublished {
		return ierr.NewError("credit grant is not in published status").
			WithHint("Credit grant is already archived").
			WithReportableDetails(map[string]interface{}{
				"credit_grant_id": req.CreditGrantID,
				"status":          grant.Status,
			}).
			Mark(ierr.ErrValidation)
	}

	// Handle based on scope
	if grant.Scope == types.CreditGrantScopePlan {
		// For plan-scoped grants, just archive the grant (no CGA cancellation needed)
		if err := s.DB.WithTx(ctx, func(ctx context.Context) error {
			grant.Status = types.StatusArchived
			_, err := s.CreditGrantRepo.Update(ctx, grant)
			return err
		}); err != nil {
			return err
		}
		return nil
	}

	// For subscription-scoped grants, cancel future CGAs and set end date (do not delete or archive)
	if err := s.DB.WithTx(ctx, func(ctx context.Context) error {
		// Determine the effective date before mutating grant.EndDate, and use it explicitly as
		// the cutoff for cancelling future applications. Previously cancelFutureGrantApplications
		// read grant.EndDate directly, but that field wasn't assigned until after the call, so the
		// cutoff was always nil and every pending/failed application got cancelled regardless of
		// whether it was scheduled before or after the actual effective date.
		endDate := clock.Now()
		if req.EffectiveDate != nil && !req.EffectiveDate.IsZero() {
			endDate = lo.FromPtr(req.EffectiveDate)
		}

		if err := s.cancelFutureGrantApplications(ctx, grant, endDate); err != nil {
			return err
		}

		grant.EndDate = &endDate
		_, err = s.CreditGrantRepo.Update(ctx, grant)
		if err != nil {
			return err
		}

		return nil
	}); err != nil {
		return err
	}

	return nil
}

func (s *creditGrantService) GetCreditGrantsByPlan(ctx context.Context, planID string) (*dto.ListCreditGrantsResponse, error) {
	// Create a filter for the plan's credit grants
	filter := types.NewNoLimitCreditGrantFilter()
	filter.PlanIDs = []string{planID}
	filter.WithStatus(types.StatusPublished)
	filter.Scope = lo.ToPtr(types.CreditGrantScopePlan)

	// Use the standard list function to get the credit grants with expansion
	return s.ListCreditGrants(ctx, filter)
}

func (s *creditGrantService) GetCreditGrantsBySubscription(ctx context.Context, subscriptionID string) (*dto.ListCreditGrantsResponse, error) {
	// Create a filter for the subscription's credit grants
	filter := types.NewNoLimitCreditGrantFilter()
	filter.SubscriptionIDs = []string{subscriptionID}
	filter.WithStatus(types.StatusPublished)
	filter.Scope = lo.ToPtr(types.CreditGrantScopeSubscription)

	// Use the standard list function to get the credit grants with expansion
	resp, err := s.ListCreditGrants(ctx, filter)
	if err != nil {
		return nil, err
	}

	return resp, nil
}

func (s *creditGrantService) GetCreditGrantsByAddon(ctx context.Context, addonID string) (*dto.ListCreditGrantsResponse, error) {
	// Create a filter for the addon's credit grants
	filter := types.NewNoLimitCreditGrantFilter()
	filter.AddonIDs = []string{addonID}
	filter.WithStatus(types.StatusPublished)
	filter.Scope = lo.ToPtr(types.CreditGrantScopeAddon)

	// Use the standard list function to get the credit grants with expansion
	return s.ListCreditGrants(ctx, filter)
}

func (s *creditGrantService) GetCreditGrantsByAddonIDs(ctx context.Context, addonIDs []string) (map[string][]*dto.CreditGrantResponse, error) {
	addonIDs = lo.Uniq(lo.Compact(addonIDs))
	if len(addonIDs) == 0 {
		return map[string][]*dto.CreditGrantResponse{}, nil
	}

	filter := types.NewNoLimitCreditGrantFilter()
	filter.AddonIDs = addonIDs
	filter.WithStatus(types.StatusPublished)
	filter.Scope = lo.ToPtr(types.CreditGrantScopeAddon)

	resp, err := s.ListCreditGrants(ctx, filter)
	if err != nil {
		return nil, err
	}

	byAddon := make(map[string][]*dto.CreditGrantResponse, len(addonIDs))
	for _, cg := range resp.Items {
		addonID := lo.FromPtr(cg.AddonID)
		if addonID == "" {
			continue
		}
		byAddon[addonID] = append(byAddon[addonID], cg)
	}

	return byAddon, nil
}

func (s *creditGrantService) ProcessCreditGrantApplication(ctx context.Context, applicationID string) error {
	cga, err := s.CreditGrantApplicationRepo.Get(ctx, applicationID)
	if err != nil {
		return err
	}
	// Process the requested CGA — propagate error to caller (backward compat).
	nextCGA, err := s.processScheduledApplication(ctx, cga)
	if err != nil {
		return err
	}
	// If the next period is also past-due (backdated subscription), apply it and any
	// further past-due periods silently. Failures are logged; cron will retry.
	if nextCGA != nil && !nextCGA.ScheduledFor.After(clock.Now()) {
		return s.processCatchUpApplications(ctx, nextCGA)
	}
	return nil
}

// acquireCreditGrantApplyLock serializes grant application per customer; nil means proceed unlocked.
func (s *creditGrantService) acquireCreditGrantApplyLock(ctx context.Context, customerID string) cache.Lock {
	lockKey := cache.GenerateKey(ctx, cache.PrefixCreditGrantApplyLock, customerID)
	lock, err := cache.AcquireLockWithRetry(ctx, s.Locker, lockKey,
		creditGrantApplyLockTTL, creditGrantApplyLockAttempts, creditGrantApplyLockRetryInterval)

	switch {
	case err != nil:
		s.Logger.Error(ctx, "failed to acquire credit grant apply lock, proceeding without it",
			"error", err,
			"customer_id", customerID)
		return nil
	case lock == nil:
		return nil
	case !lock.AcquiredSuccessfully():
		s.Logger.Info(ctx, "timed out waiting for credit grant apply lock, proceeding",
			"customer_id", customerID)
		return nil
	}
	return lock
}

// applyCreditGrantToWallet applies credit grant in a complete transaction
// This function performs 3 main tasks atomically:
// 1. Apply credits to wallet
// 2. Update CGA status to applied
// 3. Create next period CGA if recurring
// If any task fails, all changes are rolled back and CGA is marked as failed
func (s *creditGrantService) applyCreditGrantToWallet(ctx context.Context, grant *creditgrant.CreditGrant, subscription *subscription.Subscription, cga *domainCreditGrantApplication.CreditGrantApplication) (*domainCreditGrantApplication.CreditGrantApplication, error) {
	walletService := NewWalletService(s.ServiceParams)

	if lock := s.acquireCreditGrantApplyLock(ctx, subscription.CustomerID); lock != nil {
		defer func() {
			if err := lock.Release(ctx); err != nil {
				s.Logger.Error(ctx, "failed to release credit grant apply lock",
					"error", err,
					"customer_id", subscription.CustomerID)
			}
		}()
	}

	// A concurrent run may have applied it already.
	latest, err := s.CreditGrantApplicationRepo.Get(ctx, cga.ID)
	if err != nil {
		return nil, s.handleCreditGrantFailure(ctx, cga, err, "Failed to reload credit grant application")
	}
	if latest.ApplicationStatus == types.ApplicationStatusApplied {
		return nil, nil
	}

	// Find or create wallet outside of transaction for better error handling
	wallets, err := walletService.GetWalletsByCustomerID(ctx, subscription.CustomerID)
	if err != nil {
		return nil, s.handleCreditGrantFailure(ctx, cga, err, "Failed to get wallet for top up")
	}

	var selectedWallet *dto.WalletResponse
	for _, w := range wallets {
		if !types.IsMatchingCurrency(w.Currency, subscription.Currency) {
			continue
		}

		if w.WalletType != types.WalletTypePrePaid {
			s.Logger.Info(ctx, "skipping wallet for top up because it is not a prepaid wallet",
				"wallet_id", w.ID,
				"wallet_type", w.WalletType,
			)
			continue
		}

		// Check conversion_rate if set in grant
		if grant.ConversionRate != nil {
			if !w.ConversionRate.Equal(lo.FromPtr(grant.ConversionRate)) {
				continue
			}
		}

		// Check topup_conversion_rate if set in grant
		if grant.TopupConversionRate != nil {
			if !w.TopupConversionRate.Equal(lo.FromPtr(grant.TopupConversionRate)) {
				continue
			}
		}

		// Found matching wallet
		selectedWallet = w
		break
	}
	if selectedWallet == nil {
		// Create new wallet with conversion rates from grant (if provided)
		// Wallet will handle defaults: ConversionRate defaults to 1, TopupConversionRate defaults to ConversionRate
		walletReq := &dto.CreateWalletRequest{
			CustomerID: subscription.CustomerID,
			Currency:   subscription.Currency,
			Config: &types.WalletConfig{
				AllowedPriceTypes: []types.WalletConfigPriceType{
					types.WalletConfigPriceTypeUsage,
				},
			},
		}

		// Set conversion rates only if provided in grant
		if grant.ConversionRate != nil {
			walletReq.ConversionRate = lo.FromPtr(grant.ConversionRate)
		}
		if grant.TopupConversionRate != nil {
			walletReq.TopupConversionRate = grant.TopupConversionRate
		}
		s.Logger.Info(ctx, "wallet conversion rates resolved",
			"conversion_rate", walletReq.ConversionRate,
			"topup_conversion_rate", walletReq.TopupConversionRate)

		selectedWallet, err = walletService.CreateWallet(ctx, walletReq)
		if err != nil {
			return nil, s.handleCreditGrantFailure(ctx, cga, err, "Failed to create wallet for top up")
		}

	}

	// Calculate expiry date
	// IMPORTANT: For recurring grants, expiry should be calculated from when the credit is actually granted,
	// not from subscription start date. This ensures each grant has its own expiry timeline.
	var expiryDate *time.Time
	effectiveDate := cga.PeriodStart

	if grant.ExpirationType == types.CreditGrantExpiryTypeNever {
		expiryDate = nil
	}

	if grant.ExpirationType == types.CreditGrantExpiryTypeDuration {
		if grant.ExpirationDurationUnit != nil && grant.ExpirationDuration != nil && lo.FromPtr(grant.ExpirationDuration) > 0 {

			duration := lo.FromPtr(grant.ExpirationDuration)

			// The boundary is computed in the subscription's timezone, matching how the grant's
			// own period end is derived. Without this an IST customer whose period rolls on the
			// 1st local would see a one-month expiry land three days early, because the stored
			// UTC instant falls on the 28th.
			expiry, ok := types.AddExpiryDuration(effectiveDate, duration, lo.FromPtr(grant.ExpirationDurationUnit), subscription.Timezone)
			if !ok {
				return nil, ierr.NewError("invalid expiration duration unit").
					WithHint("Please provide a valid expiration duration unit").
					WithReportableDetails(map[string]interface{}{
						"expiration_duration_unit": grant.ExpirationDurationUnit,
					}).
					Mark(ierr.ErrValidation)
			}
			expiryDate = lo.ToPtr(expiry)
		}
	}

	if grant.ExpirationType == types.CreditGrantExpiryTypeBillingCycle {

		// Check if CGA period start is within current subscription period
		// Start is inclusive, end is exclusive
		if (effectiveDate.Equal(subscription.CurrentPeriodStart) || effectiveDate.After(subscription.CurrentPeriodStart)) &&
			effectiveDate.Before(subscription.CurrentPeriodEnd) {
			expiryDate = lo.ToPtr(subscription.CurrentPeriodEnd)
		} else {

			periods, err := types.CalculateBillingPeriods(&types.CalculateBillingPeriodsParams{
				InitialPeriodStart: subscription.StartDate,
				EndDate:            subscription.EndDate,
				Anchor:             subscription.BillingAnchor,
				PeriodCount:        subscription.BillingPeriodCount,
				BillingPeriod:      subscription.BillingPeriod,
				Timezone:           subscription.Timezone,
			})
			if err != nil {
				return nil, err
			}

			// Find the period where CGA period start falls (start inclusive, end exclusive)
			// Expected behavior: subPeriod.Start <= effectiveDate < subPeriod.End (start inclusive, end exclusive)
			for _, subPeriod := range periods {
				if (effectiveDate.Equal(subPeriod.Start) || effectiveDate.After(subPeriod.Start)) && effectiveDate.Before(subPeriod.End) {

					s.Logger.Info(ctx, "found matching subscription period for CGA period start",
						"cga_period_start", effectiveDate,
						"subscription_period_start", subPeriod.Start,
						"subscription_period_end", subPeriod.End,
						"effective_date", effectiveDate,
						"expiry_date", subPeriod.End,
					)

					expiryDate = lo.ToPtr(subPeriod.End)
					break
				}
			}

		}
	}

	topupMetadata := lo.Assign(map[string]string{
		"grant_id":        grant.ID,
		"subscription_id": subscription.ID,
		"cga_id":          cga.ID,
	}, cga.Metadata)

	topupReq := &dto.TopUpWalletRequest{
		CreditsToAdd:      cga.Credits,
		TransactionReason: types.TransactionReasonSubscriptionCredit,
		ExpiryDateUTC:     expiryDate,
		Priority:          grant.Priority,
		IdempotencyKey:    lo.ToPtr(cga.ID),
		Metadata:          topupMetadata,
	}

	var nextCGA *domainCreditGrantApplication.CreditGrantApplication

	// Execute all tasks in a single transaction
	err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
		// Task 0: Expiry Check
		// If the grant has an expiration duration, check if it has already expired relative to current time
		if expiryDate != nil {
			if expiryDate.Before(clock.Now()) {
				s.Logger.Info(ctx, "Credit grant application period has already expired, skipping application",
					"cga_id", cga.ID,
					"grant_id", grant.ID,
					"expiry_date", expiryDate)

				cga.ApplicationStatus = types.ApplicationStatusSkipped
				cga.FailureReason = lo.ToPtr(fmt.Sprintf("Credit grant expired before application. Expiry date: %s, Current time: %s", expiryDate.Format(time.RFC3339), clock.Now().Format(time.RFC3339)))
				cga.AppliedAt = nil // Ensure applied_at is nil for skipped grants
				if err := s.CreditGrantApplicationRepo.Update(txCtx, cga); err != nil {
					return err
				}

				// Even if skipped due to expiry, we create the next period application for recurring grants
				if grant.Cadence == types.CreditGrantCadenceRecurring {
					created, err := s.createNextPeriodApplication(txCtx, grant, subscription, lo.FromPtr(cga.PeriodEnd))
					if err != nil {
						return err
					}
					nextCGA = created
				}
				return nil
			}
		}

		// Task 1: Apply credit to wallet, unless an earlier run already did
		_, err := s.WalletRepo.GetTransactionByIdempotencyKey(txCtx, cga.ID)
		if ierr.IsNotFound(err) {
			_, err = walletService.TopUpWallet(txCtx, selectedWallet.ID, topupReq)
		}
		if err != nil {
			return err
		}

		// Task 2: Update CGA status to applied
		cga.ApplicationStatus = types.ApplicationStatusApplied
		cga.AppliedAt = lo.ToPtr(clock.Now())
		// Note: We do NOT clear failure reason even on success - preserve it for audit/history purposes

		if err := s.CreditGrantApplicationRepo.Update(txCtx, cga); err != nil {
			return err
		}

		// Task 3: Create next period application if recurring
		if grant.Cadence == types.CreditGrantCadenceRecurring {
			created, err := s.createNextPeriodApplication(txCtx, grant, subscription, lo.FromPtr(cga.PeriodEnd))
			if err != nil {
				return err
			}
			nextCGA = created
		}

		return nil
	})

	// Handle transaction failure - rollback is automatic, but we need to update CGA status
	if err != nil {
		return nil, s.handleCreditGrantFailure(ctx, cga, err, "Transaction failed during credit grant application")
	}

	// Log success
	s.Logger.Info(ctx, "Successfully applied credit grant transaction",
		"grant_id", grant.ID,
		"subscription_id", subscription.ID,
		"wallet_id", selectedWallet.ID,
		"credits_applied", cga.Credits,
		"cga_id", cga.ID,
		"is_recurring", grant.Cadence == types.CreditGrantCadenceRecurring,
	)

	return nextCGA, nil
}

// handleCreditGrantFailure handles failure by updating CGA status and logging
func (s *creditGrantService) handleCreditGrantFailure(
	ctx context.Context,
	cga *domainCreditGrantApplication.CreditGrantApplication,
	err error,
	hint string,
) error {
	// Log the primary error early for visibility
	s.Logger.Error(ctx, "Credit grant application failed",
		"cga_id", cga.ID,
		"grant_id", cga.CreditGrantID,
		"subscription_id", cga.SubscriptionID,
		"hint", hint,
		"error", err)

	// Record the exception (SigNoz Exceptions tab) early. Deduped against the
	// log.Error auto-capture above within the activity's dedup scope.
	s.TracingSvc.CaptureException(ctx, err)

	// Prepare status update with readable error message
	cga.ApplicationStatus = types.ApplicationStatusFailed
	errorMessage := fmt.Sprintf("%s: %s", hint, err.Error())
	cga.FailureReason = lo.ToPtr(errorMessage)

	// Update in DB (log secondary error but return original)
	if updateErr := s.CreditGrantApplicationRepo.Update(ctx, cga); updateErr != nil {
		s.Logger.Error(ctx, "Failed to update CGA after failure",
			"cga_id", cga.ID,
			"original_error", err.Error(),
			"error", updateErr)
		return err // Preserve original context
	}

	// Return original error
	return err
}

// NOTE: this is the main function that will be used to process scheduled credit grant applications
// this function will be called by the scheduler every 15 minutes and should not be used for other purposes
func (s *creditGrantService) ProcessScheduledCreditGrantApplications(ctx context.Context) (*dto.ProcessScheduledCreditGrantApplicationsResponse, error) {
	// Find all scheduled applications
	applications, err := s.CreditGrantApplicationRepo.FindAllScheduledApplications(ctx)
	if err != nil {
		return nil, err
	}

	response := &dto.ProcessScheduledCreditGrantApplicationsResponse{
		SuccessApplicationsCount: 0,
		FailedApplicationsCount:  0,
		TotalApplicationsCount:   len(applications),
	}

	s.Logger.Info(ctx, "found %d scheduled credit grant applications to process", "count", len(applications))

	// Process each application
	for _, cga := range applications {
		// Set tenant and environment context
		ctxWithTenant := context.WithValue(ctx, types.CtxTenantID, cga.TenantID)
		ctxWithEnv := context.WithValue(ctxWithTenant, types.CtxEnvironmentID, cga.EnvironmentID)

		// processCatchUpApplications always returns nil; failures are logged internally
		// and the CGA is marked Failed in the DB for cron retry. FailedApplicationsCount
		// below will therefore never increment — check logs for individual failures.
		err := s.processCatchUpApplications(ctxWithEnv, cga)
		if err != nil {
			s.Logger.Error(ctx, "Failed to process scheduled application",
				"application_id", cga.ID,
				"grant_id", cga.CreditGrantID,
				"subscription_id", cga.SubscriptionID,
				"error", err)
			response.FailedApplicationsCount++
			continue
		}

		response.SuccessApplicationsCount++
		s.Logger.Debug(ctx, "Successfully processed scheduled application",
			"application_id", cga.ID,
			"grant_id", cga.CreditGrantID,
			"subscription_id", cga.SubscriptionID)
	}

	return response, nil
}

// processScheduledApplication processes a single scheduled credit grant application
func (s *creditGrantService) processScheduledApplication(
	ctx context.Context,
	cga *domainCreditGrantApplication.CreditGrantApplication,
) (*domainCreditGrantApplication.CreditGrantApplication, error) {
	subscriptionService := NewSubscriptionService(s.ServiceParams)
	creditGrantService := NewCreditGrantService(s.ServiceParams)

	// Get subscription
	subscription, err := subscriptionService.GetSubscription(ctx, cga.SubscriptionID)
	if err != nil {
		s.Logger.Error(ctx, "Failed to get subscription", "subscription_id", cga.SubscriptionID, "error", err)
		return nil, err
	}

	// Get credit grant
	creditGrant, err := creditGrantService.GetCreditGrant(ctx, cga.CreditGrantID)
	if err != nil {
		s.Logger.Error(ctx, "Failed to get credit grant", "credit_grant_id", cga.CreditGrantID, "error", err)
		return nil, err
	}

	// Check if credit grant is published
	if creditGrant.CreditGrant.Status != types.StatusPublished {
		s.Logger.Debug(ctx, "Credit grant is not published, skipping", "credit_grant_id", cga.CreditGrantID)
		return nil, nil
	}

	// If exists and failed, retry
	if cga.ApplicationStatus == types.ApplicationStatusFailed {
		s.Logger.Info(ctx, "Retrying failed credit grant application",
			"application_id", cga.ID,
			"grant_id", creditGrant.CreditGrant.ID,
			"subscription_id", subscription.ID)

		// Only increment retry count if application is failed
		// Note: We do NOT clear the failure reason here - it will only be cleared when successfully applied
		cga.RetryCount++
		// We are not updating the CGA status here as it will be updated by methods following every step

	}

	// Apply the grant
	// Check subscription state
	stateHandler := NewSubscriptionStateHandler(subscription.Subscription, creditGrant.CreditGrant, cga, s)
	action, err := stateHandler.DetermineCreditGrantAction(ctx)

	if err != nil {
		s.Logger.Error(ctx, "Failed to determine action", "application_id", cga.ID, "error", err)
		return nil, err
	}

	switch action {
	case StateActionApply:
		nextCGA, err := s.applyCreditGrantToWallet(ctx, creditGrant.CreditGrant, subscription.Subscription, cga)
		if err != nil {
			s.Logger.Error(ctx, "Failed to apply credit grant transaction", "application_id", cga.ID, "error", err)
			return nil, err
		}
		return nextCGA, nil

	case StateActionSkip:
		nextCGA, err := s.skipCreditGrantApplication(ctx, cga, creditGrant.CreditGrant, subscription.Subscription)
		if err != nil {
			s.Logger.Error(ctx, "Failed to skip credit grant application", "application_id", cga.ID, "error", err)
			return nil, err
		}
		return nextCGA, nil

	case StateActionDefer:
		err := s.deferCreditGrantApplication(ctx, cga)
		if err != nil {
			s.Logger.Error(ctx, "Failed to defer credit grant application", "application_id", cga.ID, "error", err)
			return nil, err
		}
		return nil, nil

	case StateActionCancel:
		if err := s.cancelCreditGrantApplication(ctx, cga); err != nil {
			return nil, err
		}
		// Cancel every application scheduled after this one — the grant's EndDate isn't
		// necessarily set at this point (this path runs during scheduled processing, not
		// deletion), so use the current application's scheduled date as the cutoff instead.
		// cga.ScheduledFor is a safe cutoff here because at most one Pending/Failed
		// application is ever open per grant at a time — if that invariant changes (e.g. we
		// start pre-generating multiple future scheduled applications instead of one at a
		// time), this cutoff must be revisited.
		err := s.cancelFutureGrantApplications(ctx, creditGrant.CreditGrant, cga.ScheduledFor)
		if err != nil {
			s.Logger.Error(ctx, "Failed to cancel future credit grant applications", "application_id", cga.ID, "error", err)
			return nil, err
		}
		return nil, nil
	}

	return nil, nil
}

const maxCatchUpIterations = 100

// processCatchUpApplications processes a CGA and immediately applies any subsequent
// past-due CGAs for the same grant. Stops when the next period is in the future,
// the action is Defer/Cancel, or maxCatchUpIterations is reached.
// Always returns nil — failures are logged and left for cron retry (backward compat).
func (s *creditGrantService) processCatchUpApplications(
	ctx context.Context,
	initialCGA *domainCreditGrantApplication.CreditGrantApplication,
) error {
	currentCGA := initialCGA
	startTime := currentCGA.ScheduledFor

	for i := 0; i < maxCatchUpIterations; i++ {
		nextCGA, err := s.processScheduledApplication(ctx, currentCGA)
		if err != nil {
			// CGA already marked Failed in DB by handleCreditGrantFailure.
			// Cron will retry on next tick.
			s.Logger.Info(ctx, "catch-up loop stopping due to failure",
				"cga_id", currentCGA.ID,
				"grant_id", currentCGA.CreditGrantID,
				"subscription_id", currentCGA.SubscriptionID,
				"iterations_completed", i,
				"error", err)
			return nil
		}

		// nil nextCGA: one-time grant, Defer, Cancel, or grant end date reached
		if nextCGA == nil {
			break
		}

		// Next period is future-dated — normal cron territory
		if nextCGA.ScheduledFor.After(clock.Now()) {
			break
		}

		currentCGA = nextCGA
	}

	s.Logger.Info(ctx, "credit grant catch-up loop completed",
		"grant_id", initialCGA.CreditGrantID,
		"subscription_id", initialCGA.SubscriptionID,
		"catch_up_from", startTime,
		"catch_up_to", currentCGA.ScheduledFor)

	return nil
}

// createNextPeriodApplication creates a new CGA entry with scheduled status for the next period
func (s *creditGrantService) createNextPeriodApplication(ctx context.Context, grant *creditgrant.CreditGrant, subscription *subscription.Subscription, currentPeriodEnd time.Time) (*domainCreditGrantApplication.CreditGrantApplication, error) {
	// Calculate next period dates
	nextPeriodStart, nextPeriodEnd, err := CalculateNextCreditGrantPeriod(lo.FromPtr(grant), currentPeriodEnd, subscription.Timezone)
	if err != nil {
		s.Logger.Error(ctx, "Failed to calculate next period",
			"grant_id", grant.ID,
			"subscription_id", subscription.ID,
			"current_period_end", currentPeriodEnd,
			"error", err)
		return nil, err
	}

	// check if this cga is valid for the next period
	// for this subscription, is the next period end after the subscription end?
	if grant.EndDate != nil && nextPeriodEnd.After(lo.FromPtr(grant.EndDate)) {
		s.Logger.Info(ctx, "Next period end is after grant end, skipping", "grant_id", grant.ID, "subscription_id", subscription.ID)
		return nil, nil
	}

	nextPeriodCGAAReq := dto.CreateCreditGrantApplicationRequest{
		CreditGrantID:                   grant.ID,
		SubscriptionID:                  subscription.ID,
		ScheduledFor:                    nextPeriodStart,
		PeriodStart:                     nextPeriodStart,
		PeriodEnd:                       lo.ToPtr(nextPeriodEnd),
		Credits:                         grant.Credits,
		ApplicationReason:               types.ApplicationReasonRecurringCreditGrant,
		SubscriptionStatusAtApplication: subscription.SubscriptionStatus,
		IdempotencyKey:                  s.generateIdempotencyKey(grant, lo.ToPtr(nextPeriodStart), lo.ToPtr(nextPeriodEnd)),
	}

	if err := nextPeriodCGAAReq.Validate(); err != nil {
		return nil, err
	}

	// Reuse the next period a retried application already created.
	existing, err := s.CreditGrantApplicationRepo.FindByIdempotencyKey(ctx, nextPeriodCGAAReq.IdempotencyKey)
	if err == nil {
		return existing, nil
	}
	if !ierr.IsNotFound(err) {
		return nil, err
	}

	nextPeriodCGA := nextPeriodCGAAReq.ToCreditGrantApplication(ctx)
	err = s.CreditGrantApplicationRepo.Create(ctx, nextPeriodCGA)
	if err != nil {
		s.Logger.Error(ctx, "Failed to create next period CGA",
			"next_period_start", nextPeriodStart,
			"next_period_end", nextPeriodEnd,
			"error", err)
		return nil, err
	}

	s.Logger.Info(ctx, "Created next period credit grant application",
		"grant_id", grant.ID,
		"subscription_id", subscription.ID,
		"next_period_start", nextPeriodStart,
		"next_period_end", nextPeriodEnd,
		"application_id", nextPeriodCGA.ID)

	return nextPeriodCGA, nil
}

func CalculateNextCreditGrantPeriod(grant creditgrant.CreditGrant, nextPeriodStart time.Time, timezone string) (time.Time, time.Time, error) {
	billingPeriod, err := types.GetBillingPeriodFromCreditGrantPeriod(lo.FromPtr(grant.Period))
	if err != nil {
		return time.Time{}, time.Time{}, err
	}

	// Calculate next period end using the anchor for consistent cycle calculation
	// We pass nil for subscriptionEndDate because we handle that at a higher level during application
	nextPeriodEnd, err := types.NextBillingDate(&types.NextBillingDateParams{
		CurrentPeriodStart: nextPeriodStart,
		BillingAnchor:      lo.FromPtr(grant.CreditGrantAnchor),
		Unit:               lo.FromPtr(grant.PeriodCount),
		Period:             billingPeriod,
		Timezone:           timezone,
	})
	if err != nil {
		return time.Time{}, time.Time{}, err
	}

	return nextPeriodStart, nextPeriodEnd, nil
}

// CalculateCreditGrantPeriods calculates all billing periods for a credit grant from an initial period start until an end date.
// This function decouples credit grant period calculations from subscription cron processing.
// Parameters:
//
//   - grant: The credit grant for which to calculate periods
//
//   - initialPeriodStart: Start of the first period
//
//   - endDate: Calculate periods until this date (typically grant end date or current time)
//
//   - timezone: customer's IANA timezone for local boundary computation (empty/"UTC" = UTC)
//
// Returns an array of Period structs and an error if calculation fails.
func CalculateCreditGrantPeriods(
	grant creditgrant.CreditGrant,
	initialPeriodStart time.Time,
	endDate *time.Time,
	timezone string,
) ([]types.Period, error) {
	// Convert credit grant period to billing period
	billingPeriod, err := types.GetBillingPeriodFromCreditGrantPeriod(lo.FromPtr(grant.Period))
	if err != nil {
		return nil, err
	}

	// Call the reusable period calculation function
	return types.CalculateBillingPeriods(&types.CalculateBillingPeriodsParams{
		InitialPeriodStart: initialPeriodStart,
		EndDate:            endDate,
		Anchor:             lo.FromPtr(grant.CreditGrantAnchor),
		PeriodCount:        lo.FromPtr(grant.PeriodCount),
		BillingPeriod:      billingPeriod,
		Timezone:           timezone,
	})
}

// generateIdempotencyKey creates a unique key for the credit grant application based on grant and period
func (s *creditGrantService) generateIdempotencyKey(grant *creditgrant.CreditGrant, periodStart, periodEnd *time.Time) string {
	generator := idempotency.NewGenerator()

	keyData := map[string]interface{}{
		"grant_id": grant.ID,
	}

	if periodStart != nil {
		keyData["period_start"] = periodStart.UTC()
	}

	if periodEnd != nil {
		keyData["period_end"] = periodEnd.UTC()
	}

	return generator.GenerateKey(idempotency.ScopeCreditGrant, keyData)
}

// skipCreditGrantApplication skips the current period and creates next period application if recurring
func (s *creditGrantService) skipCreditGrantApplication(
	ctx context.Context,
	cga *domainCreditGrantApplication.CreditGrantApplication,
	grant *creditgrant.CreditGrant,
	subscription *subscription.Subscription,
) (*domainCreditGrantApplication.CreditGrantApplication, error) {
	s.Logger.Info(ctx, "Skipping credit grant application",
		"application_id", cga.ID,
		"grant_id", cga.CreditGrantID,
		"subscription_id", cga.SubscriptionID,
		"subscription_status", cga.SubscriptionStatusAtApplication,
		"reason", cga.FailureReason)

	cga.ApplicationStatus = types.ApplicationStatusSkipped
	cga.AppliedAt = nil

	err := s.CreditGrantApplicationRepo.Update(ctx, cga)
	if err != nil {
		s.Logger.Error(ctx, "Failed to update CGA status to skipped", "application_id", cga.ID, "error", err)
		return nil, err
	}

	if grant.Cadence == types.CreditGrantCadenceRecurring {
		nextCGA, err := s.createNextPeriodApplication(ctx, grant, subscription, lo.FromPtr(cga.PeriodEnd))
		if err != nil {
			s.Logger.Error(ctx, "Failed to create next period application", "application_id", cga.ID, "error", err)
			return nil, err
		}
		return nextCGA, nil
	}

	return nil, nil
}

// deferCreditGrantApplication defers the application until subscription state changes
func (s *creditGrantService) deferCreditGrantApplication(
	ctx context.Context,
	cga *domainCreditGrantApplication.CreditGrantApplication,
) error {
	// Log defer reason
	s.Logger.Info(ctx, "Deferring credit grant application",
		"application_id", cga.ID,
		"grant_id", cga.CreditGrantID,
		"subscription_id", cga.SubscriptionID,
		"subscription_status", cga.SubscriptionStatusAtApplication,
		"reason", cga.FailureReason)

	// Calculate next retry time with exponential backoff (defer for 30 minutes initially)
	backoffMinutes := 30 * (1 << min(cga.RetryCount, 4))
	nextRetry := clock.Now().Add(time.Duration(backoffMinutes) * time.Minute)

	// Update CGA with deferred status and next retry time and increment retry count so that next time it will be deferred for longer
	cga.ScheduledFor = nextRetry
	cga.RetryCount++

	err := s.CreditGrantApplicationRepo.Update(ctx, cga)
	if err != nil {
		s.Logger.Error(ctx, "Failed to update CGA for deferral", "application_id", cga.ID, "error", err)
		return err
	}

	s.Logger.Info(ctx, "Credit grant application deferred",
		"application_id", cga.ID,
		"next_retry", nextRetry,
		"backoff_minutes", backoffMinutes)

	return nil
}

// cancelCreditGrantApplication cancels a single credit grant application
func (s *creditGrantService) cancelCreditGrantApplication(ctx context.Context, cga *domainCreditGrantApplication.CreditGrantApplication) error {
	cga.ApplicationStatus = types.ApplicationStatusCancelled
	cga.AppliedAt = nil
	if err := s.CreditGrantApplicationRepo.Update(ctx, cga); err != nil {
		s.Logger.Error(ctx, "Failed to cancel credit grant application", "application_id", cga.ID, "error", err)
		return err
	}
	return nil
}

// cancelFutureGrantApplications cancels all applications scheduled after effectiveDate for a specific grant
func (s *creditGrantService) cancelFutureGrantApplications(ctx context.Context, grant *creditgrant.CreditGrant, effectiveDate time.Time) error {
	if grant.Scope != types.CreditGrantScopeSubscription || grant.SubscriptionID == nil {
		return nil
	}

	// Get all future pending or failed applications
	pendingFilter := &types.CreditGrantApplicationFilter{
		CreditGrantIDs:  []string{grant.ID},
		SubscriptionIDs: []string{lo.FromPtr(grant.SubscriptionID)},
		ApplicationStatuses: []types.ApplicationStatus{
			types.ApplicationStatusPending,
			types.ApplicationStatusFailed,
		},
		ScheduledFrom: &effectiveDate,
		QueryFilter:   types.NewNoLimitQueryFilter(),
	}

	applications, err := s.CreditGrantApplicationRepo.List(ctx, pendingFilter)
	if err != nil {
		return err
	}

	// Cancel each application. Propagate failures so the caller's transaction rolls back —
	// letting one fail silently would let grant.EndDate commit while a post-cutoff application
	// stays pending and later grants credits the cancellation was supposed to prevent.
	for _, app := range applications {
		if err := s.cancelCreditGrantApplication(ctx, app); err != nil {
			return err
		}
	}

	return nil
}

func (s *creditGrantService) CreateSubscriptionCreditGrants(ctx context.Context, req dto.CreateSubscriptionCreditGrantsRequest) error {
	if len(req.Grants) == 0 {
		return nil
	}

	if err := req.Validate(); err != nil {
		return err
	}

	subscription := req.Subscription
	creditGrantRequests := req.Grants
	startDate := req.StartDate
	endDateOverride := req.EndDate
	prorationCfg := req.FirstPeriodProration

	s.Logger.Info(ctx, "processing credit grants for subscription",
		"subscription_id", subscription.ID,
		"credit_grants_count", len(creditGrantRequests))

	// Validate that all credit grants have the same conversion rates
	if len(creditGrantRequests) > 1 {
		conversionRate := creditGrantRequests[0].ConversionRate
		topupConversionRate := creditGrantRequests[0].TopupConversionRate

		validationError := ierr.NewError("all credit grants must have the same conversion_rate and topup_conversion_rate").
			WithHint("All credit grants must have the same conversion rates").
			Mark(ierr.ErrValidation)

		for i := 1; i < len(creditGrantRequests); i++ {
			grantReq := creditGrantRequests[i]

			// If first is nil, all must be nil. If first is not nil, all must match that value.
			if conversionRate == nil {
				if grantReq.ConversionRate != nil {
					return validationError
				}
			} else {
				if grantReq.ConversionRate == nil || !conversionRate.Equal(lo.FromPtr(grantReq.ConversionRate)) {
					return validationError
				}
			}

			if topupConversionRate == nil {
				if grantReq.TopupConversionRate != nil {
					return validationError
				}
			} else {
				if grantReq.TopupConversionRate == nil || !topupConversionRate.Equal(lo.FromPtr(grantReq.TopupConversionRate)) {
					return validationError
				}
			}
		}
	}

	// Cap the grant end at the addon's end date when materializing addon-sourced
	// grants: min(addonEnd, subscriptionEnd). Plan/subscription grants pass a nil
	// override and keep the subscription end. This stops recurring grants from a
	// time-bounded (onetime) addon from continuing to apply after the addon ends.
	effectiveEnd := subscription.EndDate
	if endDateOverride != nil && (effectiveEnd == nil || endDateOverride.Before(lo.FromPtr(effectiveEnd))) {
		effectiveEnd = endDateOverride
	}

	// Create and apply credit grants anchored at startDate
	for _, grantReq := range creditGrantRequests {
		// Ensure subscription ID is set and scope is SUBSCRIPTION
		grantReq.SubscriptionID = lo.ToPtr(subscription.ID)
		grantReq.Scope = types.CreditGrantScopeSubscription
		grantReq.StartDate = lo.ToPtr(startDate)
		grantReq.EndDate = effectiveEnd

		// Use subscription start date as the anchor for the credit grant chain
		grantReq.CreditGrantAnchor = lo.ToPtr(startDate)

		// CreateCreditGrant keeps it only for grants that recur on the subscription's billing
		// period, and then anchors them on the billing boundary.
		grantReq.FirstPeriodProration = prorationCfg

		// Create credit grant: this now triggers initializeCreditGrantWorkflow
		// which handles creation, anchor calculation, and eager application
		_, err := s.CreateCreditGrant(ctx, grantReq)
		if err != nil {
			return err
		}
	}

	return nil
}

func (s *creditGrantService) CancelFutureSubscriptionGrants(ctx context.Context, req dto.CancelFutureSubscriptionGrantsRequest) error {
	// Validate request
	if err := req.Validate(); err != nil {
		return err
	}

	// Get credit grants for this subscription. AddonIDs and PlanID scope the
	// cancellation by provenance: an addon detach must leave plan-sourced grants
	// alone, and a plan swap must leave addon-sourced grants alone. With neither
	// set, every grant on the subscription is cancelled.
	filter := types.NewNoLimitCreditGrantFilter()
	filter.SubscriptionIDs = []string{req.SubscriptionID}
	filter.WithStatus(types.StatusPublished)
	if addonIDs := lo.Compact(req.AddonIDs); len(addonIDs) > 0 {
		filter.AddonIDs = addonIDs
	}
	if req.PlanID != nil && lo.FromPtr(req.PlanID) != "" {
		filter.PlanIDs = []string{lo.FromPtr(req.PlanID)}
	}

	creditGrants, err := s.CreditGrantRepo.List(ctx, filter)
	if err != nil {
		s.Logger.Error(ctx, "Failed to fetch credit grants for subscription", "subscription_id", req.SubscriptionID, "error", err)
		return err
	}

	if err := s.DB.WithTx(ctx, func(ctx context.Context) error {
		for _, grant := range creditGrants {
			if req.EffectiveDate != nil && grant.EndDate != nil && !grant.EndDate.After(lo.FromPtr(req.EffectiveDate)) {
				continue
			}

			if err := s.DeleteCreditGrant(ctx, dto.DeleteCreditGrantRequest{CreditGrantID: grant.ID, EffectiveDate: req.EffectiveDate}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}

	return nil
}

func (s *creditGrantService) ListCreditGrantApplications(ctx context.Context, filter *types.CreditGrantApplicationFilter) (*dto.ListCreditGrantApplicationsResponse, error) {
	if filter == nil {
		filter = types.NewCreditGrantApplicationFilter()
	}

	if filter.QueryFilter == nil {
		filter.QueryFilter = types.NewDefaultQueryFilter()
	}

	applications, err := s.CreditGrantApplicationRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	count, err := s.CreditGrantApplicationRepo.Count(ctx, filter)
	if err != nil {
		return nil, err
	}

	response := &dto.ListCreditGrantApplicationsResponse{
		Items: make([]*dto.CreditGrantApplicationResponse, len(applications)),
	}

	for i, app := range applications {
		response.Items[i] = &dto.CreditGrantApplicationResponse{CreditGrantApplication: app}
	}

	response.Pagination = types.NewPaginationResponse(
		count,
		filter.GetLimit(),
		filter.GetOffset(),
	)

	return response, nil
}

func (s *creditGrantService) ShouldGateApplicationOnPayment(
	ctx context.Context,
	sub *subscription.Subscription,
	cga *domainCreditGrantApplication.CreditGrantApplication,
) (bool, error) {
	if !types.PaymentBehavior(sub.PaymentBehavior).IsIncompleteType() ||
		cga.ApplicationReason != types.ApplicationReasonRecurringCreditGrant {
		return false, nil
	}

	// means period didn't rollover for the subs but grant is trying to apply
	if !cga.PeriodStart.Before(sub.CurrentPeriodEnd) {
		return true, nil
	}

	// A renewal invoice raised ahead of the period confirms it in place of the cycle invoice.
	renewalFilter := renewalInvoiceFilter(sub.ID)
	renewalFilter.PeriodStartLTE = &cga.PeriodStart
	renewalFilter.PeriodEndGT = &cga.PeriodStart
	renewalFilter.Sort = []*types.SortCondition{{Field: "period_start", Direction: types.SortDirectionDesc}}
	renewals, err := s.InvoiceRepo.List(ctx, renewalFilter)
	if err != nil {
		return false, err
	}
	for _, inv := range renewals {
		if inv.InvoiceStatus == types.InvoiceStatusVoided || renewalInvoiceNeedsCompute(inv) {
			continue
		}
		paid := inv.InvoiceStatus == types.InvoiceStatusSkipped ||
			inv.PaymentStatus == types.PaymentStatusSucceeded ||
			inv.PaymentStatus == types.PaymentStatusOverpaid ||
			((inv.PaymentStatus == types.PaymentStatusPartiallyRefunded || inv.PaymentStatus == types.PaymentStatusRefunded) &&
				inv.AmountRemaining.IsZero())
		return !paid, nil
	}

	// Only the latest renewal invoice decides, so fetch just that one rather than the whole history.
	filter := types.NewInvoiceFilter()
	filter.Limit = lo.ToPtr(1)
	filter.Sort = []*types.SortCondition{{Field: "period_end", Direction: types.SortDirectionDesc}}
	filter.SubscriptionID = sub.ID
	filter.BillingReason = types.InvoiceBillingReasonSubscriptionCycle
	filter.PeriodEndLTE = lo.ToPtr(cga.PeriodStart)
	filter.InvoiceStatus = []types.InvoiceStatus{
		types.InvoiceStatusDraft,
		types.InvoiceStatusFinalized,
		types.InvoiceStatusSkipped,
	}
	filter.SkipLineItems = true

	invoices, err := s.InvoiceRepo.List(ctx, filter)
	if err != nil {
		return false, err
	}
	// the renewal invoice is created in the same transaction as the rollover, so the gate never sees a finished period without its invoice.
	if len(invoices) == 0 {
		return false, nil
	}

	latest := invoices[0]
	paid := latest.InvoiceStatus == types.InvoiceStatusSkipped ||
		latest.PaymentStatus == types.PaymentStatusSucceeded ||
		latest.PaymentStatus == types.PaymentStatusOverpaid
	return !paid, nil
}
