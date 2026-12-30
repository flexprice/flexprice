package service

import (
	"context"

	"github.com/samber/lo"

	"github.com/flexprice/flexprice/internal/activity"
	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/planversion"
	domainPrice "github.com/flexprice/flexprice/internal/domain/price"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

// PublishPlanVersion publishes the plan's unpublished price changes as its next version to the request's
// audience, or with none returns the latest version so the caller starts its run again (ErrInvalidOperation
// when there is no version yet). It holds the plan pricing lock that every plan price write and subscription
// creation also take, so the version's price_sequence covers exactly the price writes before it.
func (s *planService) PublishPlanVersion(ctx context.Context, planID string, req dto.PublishPlanVersionRequest) (*dto.PublishPlanVersionResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	if _, err := s.PlanRepo.Get(ctx, planID); err != nil {
		return nil, err
	}

	var version *planversion.PlanVersion
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := s.DB.LockWithWait(txCtx, planPricingLock(txCtx, planID)); err != nil {
			return err
		}

		latestFilter := types.NewPlanVersionFilter()
		latestFilter.PlanIDs = []string{planID}
		latestFilter.Sort = lo.ToPtr("version")
		latestFilter.Order = lo.ToPtr("desc")
		latestFilter.Limit = lo.ToPtr(1)
		latestVersions, err := s.PlanVersionRepo.List(txCtx, latestFilter)
		if err != nil {
			return err
		}

		latestVersion := 0
		var publishedSequence int64
		if len(latestVersions) > 0 {
			latestVersion = latestVersions[0].Version
			publishedSequence = latestVersions[0].PriceSequence
		}

		priceSequence, err := s.PlanPriceSyncRepo.CurrentPlanSequence(txCtx, planID)
		if err != nil {
			return err
		}
		// Nothing new: the latest version's run is started again, as the deprecated sync endpoint does,
		// so a failed or rejected run can be retried.
		if priceSequence <= publishedSequence && len(latestVersions) > 0 {
			version = latestVersions[0]
			return nil
		}
		if priceSequence <= publishedSequence {
			return ierr.NewError("plan has no unpublished price changes").
				WithHint("Change a price on the plan before publishing it").
				WithReportableDetails(map[string]any{
					"plan_id":        planID,
					"latest_version": latestVersion,
				}).
				Mark(ierr.ErrInvalidOperation)
		}

		version = &planversion.PlanVersion{
			ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PLAN_VERSION),
			PlanID:        planID,
			Version:       latestVersion + 1,
			Audience:      req.Audience,
			PriceSequence: priceSequence,
			PublishedAt:   clock.Now(),
			PublishedBy:   types.GetUserID(txCtx),
			EnvironmentID: types.GetEnvironmentID(txCtx),
			BaseModel:     types.GetDefaultBaseModel(txCtx),
		}
		versionCtx := activity.WithAction(txCtx, version.ID, activity.PlanVersionPublished)
		if err := s.PlanVersionRepo.Create(versionCtx, version); err != nil {
			return err
		}

		// A plan changed before it was first moved to a version is moved here.
		return s.PlanRepo.SetVersion(txCtx, planID, version.Version)
	})
	if err != nil {
		return nil, err
	}

	s.Logger.Info(ctx, "publishing plan version",
		"plan_id", planID,
		"version", version.Version,
		"audience", version.Audience,
		"price_sequence", version.PriceSequence)

	return &dto.PublishPlanVersionResponse{PlanVersion: version}, nil
}

// movePlanToNextVersion puts the plan on the version after its latest published one, the version
// its unpublished price changes will be published as, so subscriptions created from now on are on
// it. Every plan price write that moves a price sequence calls it under the plan pricing lock.
func movePlanToNextVersion(ctx context.Context, params ServiceParams, planID string) error {
	latestFilter := types.NewPlanVersionFilter()
	latestFilter.PlanIDs = []string{planID}
	latestFilter.Sort = lo.ToPtr("version")
	latestFilter.Order = lo.ToPtr("desc")
	latestFilter.Limit = lo.ToPtr(1)
	latestVersions, err := params.PlanVersionRepo.List(ctx, latestFilter)
	if err != nil {
		return err
	}

	nextVersion := 1
	if len(latestVersions) > 0 {
		nextVersion = latestVersions[0].Version + 1
	}

	return params.PlanRepo.SetVersion(ctx, planID, nextVersion)
}

// ListPlanVersions returns the plan's versions matching the filter, each with the usage prices it
// added and ended and the number of subscriptions on it.
func (s *planService) ListPlanVersions(ctx context.Context, planID string, filter *types.PlanVersionFilter) (*dto.ListPlanVersionsResponse, error) {
	if filter == nil {
		filter = types.NewPlanVersionFilter()
	}
	filter.PlanIDs = []string{planID}
	if err := filter.Validate(); err != nil {
		return nil, err
	}

	if _, err := s.PlanRepo.Get(ctx, planID); err != nil {
		return nil, err
	}

	versions, err := s.PlanVersionRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	total := len(versions)
	if !filter.IsUnlimited() {
		total, err = s.PlanVersionRepo.Count(ctx, filter)
		if err != nil {
			return nil, err
		}
	}

	// A version's added and ended prices are measured against the version before it, which the
	// filter or the page may have left out.
	previousNumbers := make([]int, 0, len(versions))
	for _, version := range versions {
		if version.Version > 1 {
			previousNumbers = append(previousNumbers, version.Version-1)
		}
	}
	previousByNumber := make(map[int]*planversion.PlanVersion, len(previousNumbers))
	if len(previousNumbers) > 0 {
		previousFilter := types.NewNoLimitPlanVersionFilter()
		previousFilter.PlanIDs = []string{planID}
		previousFilter.Versions = previousNumbers
		previousVersions, err := s.PlanVersionRepo.List(ctx, previousFilter)
		if err != nil {
			return nil, err
		}
		previousByNumber = lo.KeyBy(previousVersions, func(v *planversion.PlanVersion) int { return v.Version })
	}

	countByVersion, err := s.PlanPriceSyncRepo.CountSubscriptionsByVersion(ctx, planID)
	if err != nil {
		return nil, err
	}

	priceFilter := types.NewNoLimitPriceFilter().
		WithEntityIDs([]string{planID}).
		WithEntityType(types.PRICE_ENTITY_TYPE_PLAN).
		WithAllowExpiredPrices(true)
	prices, err := s.PriceRepo.List(ctx, priceFilter)
	if err != nil {
		return nil, err
	}
	usagePrices := lo.Filter(prices, func(p *domainPrice.Price, _ int) bool { return p.Type == types.PRICE_TYPE_USAGE })

	items := make([]*dto.PlanVersionResponse, 0, len(versions))
	for _, version := range versions {
		changes := planversion.NewPriceChanges(version, previousByNumber[version.Version-1])

		item := &dto.PlanVersionResponse{
			PlanVersion:       version,
			AddedPrices:       []*dto.PriceResponse{},
			EndedPrices:       []*dto.PriceResponse{},
			SubscriptionCount: countByVersion[version.Version],
		}
		for _, p := range usagePrices {
			if changes.Added(p) {
				item.AddedPrices = append(item.AddedPrices, &dto.PriceResponse{Price: p})
			} else if changes.Ended(p) {
				item.EndedPrices = append(item.EndedPrices, &dto.PriceResponse{Price: p})
			}
		}
		items = append(items, item)
	}

	response := types.NewListResponse(items, total, filter.GetLimit(), filter.GetOffset())
	return &response, nil
}

// planVersionStatus reports the plan's version, its latest published version, whether it has price
// changes that are not published yet, and how many subscriptions the latest version's publish has
// not reached. Latest version 0 means the plan has no version yet.
func (s *planService) planVersionStatus(ctx context.Context, planID string) (*dto.PlanVersionStatusResponse, error) {
	planVersion, err := s.PlanRepo.GetVersion(ctx, planID)
	if err != nil {
		return nil, err
	}

	latestFilter := types.NewPlanVersionFilter()
	latestFilter.PlanIDs = []string{planID}
	latestFilter.Sort = lo.ToPtr("version")
	latestFilter.Order = lo.ToPtr("desc")
	latestFilter.Limit = lo.ToPtr(1)
	latestVersions, err := s.PlanVersionRepo.List(ctx, latestFilter)
	if err != nil {
		return nil, err
	}

	priceSequence, err := s.PlanPriceSyncRepo.CurrentPlanSequence(ctx, planID)
	if err != nil {
		return nil, err
	}

	status := &dto.PlanVersionStatusResponse{Version: planVersion}
	var publishedSequence int64
	if len(latestVersions) > 0 {
		latest := latestVersions[0]
		behind, err := s.PlanPriceSyncRepo.CountSubscriptionsBehindVersion(ctx, latest)
		if err != nil {
			return nil, err
		}
		status.LatestVersion = latest.Version
		status.SubscriptionsBehindCount = behind
		publishedSequence = latest.PriceSequence
	}
	status.HasUnpublishedChanges = priceSequence > publishedSequence

	return status, nil
}
