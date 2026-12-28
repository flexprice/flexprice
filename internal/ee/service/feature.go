package service

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/feature"
	"github.com/flexprice/flexprice/internal/domain/meter"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
)

type FeatureService interface {
	CreateFeature(ctx context.Context, req dto.CreateFeatureRequest) (*dto.FeatureResponse, error)
	GetFeature(ctx context.Context, id string) (*dto.FeatureResponse, error)
	GetFeatures(ctx context.Context, filter *types.FeatureFilter) (*dto.ListFeaturesResponse, error)
	UpdateFeature(ctx context.Context, id string, req dto.UpdateFeatureRequest) (*dto.FeatureResponse, error)
	DeleteFeature(ctx context.Context, id string) error
	CloneFeature(ctx context.Context, id string, req dto.CloneFeatureRequest) (*dto.FeatureResponse, error)
}

type featureService struct {
	ServiceParams
}

func NewFeatureService(params ServiceParams) FeatureService {
	return &featureService{
		ServiceParams: params,
	}
}

func (s *featureService) CreateFeature(ctx context.Context, req dto.CreateFeatureRequest) (*dto.FeatureResponse, error) {
	meterService := NewMeterService(s.MeterRepo)
	err := req.Validate()
	if err != nil {
		return nil, err // Validation errors are already properly formatted in the DTO
	}

	// Use client's WithTx for atomic operations
	var featureModel *feature.Feature
	err = s.DB.WithTx(ctx, func(ctx context.Context) error {

		// Validate meter existence and status for metered features
		if req.Type == types.FeatureTypeMetered {
			var meter *meter.Meter
			if req.MeterID != "" {
				meter, err = meterService.GetMeter(ctx, req.MeterID)
				if err != nil {
					return err
				}
				// Ensure req.MeterID is set (in case it wasn't already)
				req.MeterID = meter.ID
			} else if req.Meter != nil {
				meter, err = meterService.CreateMeter(ctx, req.Meter)
				if err != nil {
					return err
				}
				req.MeterID = meter.ID
			} else {
				return ierr.NewError("either meter_id or meter must be provided").
					WithHint("Please provide meter details to setup a metered feature").
					Mark(ierr.ErrValidation)
			}

			// Validate meter status
			if meter.Status != types.StatusPublished {
				return ierr.NewError("invalid meter status").
					WithHint("The metered feature must be associated with an active meter").
					Mark(ierr.ErrValidation)
			}
		}

		// Create feature model AFTER meter is resolved/created so MeterID is set
		featureModel, err = req.ToFeature(ctx)
		if err != nil {
			return err
		}

		if featureModel.GroupID != "" {
			groupService := NewGroupService(s.ServiceParams)
			if err := groupService.ValidateGroup(ctx, featureModel.GroupID, types.GroupEntityTypeFeature); err != nil {
				return err
			}
		}

		if featureModel.ProductID != "" {
			if err := NewProductService(s.ServiceParams).ValidateProduct(ctx, featureModel.ProductID); err != nil {
				return err
			}
		}

		if err := s.FeatureRepo.Create(ctx, featureModel); err != nil {
			return err
		}

		return nil
	})

	if err != nil {
		return nil, err
	}

	// Publish webhook event
	s.publishSystemEvent(ctx, types.WebhookEventFeatureCreated, featureModel.ID)

	response := &dto.FeatureResponse{Feature: featureModel}
	if featureModel.GroupID != "" {
		groupService := NewGroupService(s.ServiceParams)
		if groupResp, err := groupService.GetGroup(ctx, featureModel.GroupID); err != nil {
			s.Logger.Info(ctx, "failed to fetch group for feature create response", "group_id", featureModel.GroupID, "error", err)
		} else {
			response.Group = groupResp
		}
	}
	return response, nil
}

func (s *featureService) GetFeature(ctx context.Context, id string) (*dto.FeatureResponse, error) {
	feature, err := s.FeatureRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	response := &dto.FeatureResponse{Feature: feature}

	// Expand meter if it exists and feature is metered
	if feature.Type == types.FeatureTypeMetered && feature.MeterID != "" {
		meter, err := s.MeterRepo.GetMeter(ctx, feature.MeterID)
		if err != nil {
			return nil, err
		}
		response.Meter = dto.ToMeterResponse(meter)
	}

	// Always populate group object when feature has a group_id
	if feature.GroupID != "" {
		groupService := NewGroupService(s.ServiceParams)
		groupResp, err := groupService.GetGroup(ctx, feature.GroupID)
		if err != nil {
			s.Logger.Info(ctx, "failed to fetch group for feature", "group_id", feature.GroupID, "error", err)
		} else {
			response.Group = groupResp
		}
	}

	return response, nil
}

func (s *featureService) GetFeatures(ctx context.Context, filter *types.FeatureFilter) (*dto.ListFeaturesResponse, error) {
	if filter == nil {
		filter = types.NewDefaultFeatureFilter()
	}

	if filter.QueryFilter == nil {
		filter.QueryFilter = types.NewDefaultQueryFilter()
	}

	// Set default sort order if not specified
	if filter.QueryFilter.Sort == nil {
		filter.QueryFilter.Sort = lo.ToPtr("created_at")
		filter.QueryFilter.Order = lo.ToPtr("desc")
	}

	// validate filters
	if err := filter.Validate(); err != nil {
		return nil, err
	}

	features, err := s.FeatureRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	featureCount, err := s.FeatureRepo.Count(ctx, filter)
	if err != nil {
		return nil, err
	}

	response := &dto.ListFeaturesResponse{
		Items: make([]*dto.FeatureResponse, len(features)),
	}

	// Create a map to store meters by ID for expansion
	var metersByID map[string]*meter.Meter
	if !filter.GetExpand().IsEmpty() && filter.GetExpand().Has(types.ExpandMeters) {
		// Collect meter IDs from metered features
		meterIDs := make([]string, 0)
		for _, f := range features {
			if f.Type == types.FeatureTypeMetered && f.MeterID != "" {
				meterIDs = append(meterIDs, f.MeterID)
			}
		}

		if len(meterIDs) > 0 {
			// Route through per-id cache instead of a raw List filter.
			meters, err := s.MeterRepo.ListByIDs(ctx, meterIDs)
			if err != nil {
				return nil, err
			}

			// Create a map for quick meter lookup
			metersByID = make(map[string]*meter.Meter, len(meters))
			for _, m := range meters {
				metersByID[m.ID] = m
			}

			s.Logger.Debug(ctx, "fetched meters for features", "count", len(meters))
		}
	}

	// Collect group IDs and fetch groups in bulk so every feature response includes group object when applicable
	groupIDs := make([]string, 0)
	for _, f := range features {
		if f.GroupID != "" {
			groupIDs = append(groupIDs, f.GroupID)
		}
	}
	groupsByID := make(map[string]*dto.GroupResponse)
	if len(groupIDs) > 0 {
		groupIDs = lo.Uniq(groupIDs)
		groupService := NewGroupService(s.ServiceParams)
		groupFilter := &types.GroupFilter{
			QueryFilter: types.NewNoLimitQueryFilter(),
			GroupIDs:    groupIDs,
		}
		groupsResp, err := groupService.ListGroups(ctx, groupFilter)
		if err != nil {
			s.Logger.Info(ctx, "failed to fetch groups for features", "error", err)
		} else {
			for _, g := range groupsResp.Items {
				groupsByID[g.ID] = g
			}
		}
	}

	var pricesByMeter map[string]int
	if filter.GetExpand().Has(types.ExpandPriceCount) {
		meterIDs := lo.Compact(lo.Map(features, func(f *feature.Feature, _ int) string { return f.MeterID }))
		if len(meterIDs) > 0 {
			prices := types.NewNoLimitPriceFilter()
			prices.MeterIDs = meterIDs
			prices.ExcludeOverrides = true
			prices.ExcludeCostsheets = true
			pricesByMeter, err = s.PriceRepo.CountBy(ctx, prices, "meter_id")
			if err != nil {
				return nil, err
			}
		}
	}

	for i, f := range features {
		response.Items[i] = &dto.FeatureResponse{Feature: f}
		if filter.GetExpand().Has(types.ExpandPriceCount) {
			response.Items[i].PriceCount = lo.ToPtr(pricesByMeter[f.MeterID])
		}

		// Add meter if requested and available
		if !filter.GetExpand().IsEmpty() && filter.GetExpand().Has(types.ExpandMeters) && f.Type == types.FeatureTypeMetered && f.MeterID != "" {
			if m, ok := metersByID[f.MeterID]; ok {
				response.Items[i].Meter = dto.ToMeterResponse(m)
			}
		}

		// Always add group object when feature has group_id
		if f.GroupID != "" {
			if g, ok := groupsByID[f.GroupID]; ok {
				response.Items[i].Group = g
			}
		}
	}

	response.Pagination = types.NewPaginationResponse(
		featureCount,
		filter.GetLimit(),
		filter.GetOffset(),
	)

	return response, nil
}

func (s *featureService) UpdateFeature(ctx context.Context, id string, req dto.UpdateFeatureRequest) (*dto.FeatureResponse, error) {
	if id == "" {
		return nil, ierr.NewError("feature ID is required").
			WithHint("Feature ID is required").
			Mark(ierr.ErrValidation)
	}

	stored, err := s.FeatureRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	// stored may be the shared cached feature, which a refused edit must not change.
	updated := *stored
	feature := &updated

	if req.Description != nil {
		feature.Description = *req.Description
	}
	if req.Metadata != nil {
		feature.Metadata = *req.Metadata
	}
	if req.Name != nil {
		feature.Name = *req.Name
	}

	if req.UnitSingular != nil {
		feature.UnitSingular = *req.UnitSingular
	}
	if req.UnitPlural != nil {
		feature.UnitPlural = *req.UnitPlural
	}

	if req.ReportingUnit != nil {
		if err := req.ReportingUnit.Validate(); err != nil {
			return nil, err
		}
		feature.ReportingUnit = req.ReportingUnit
	}

	if req.GroupID != nil {
		feature.GroupID = *req.GroupID
		if feature.GroupID != "" {
			groupService := NewGroupService(s.ServiceParams)
			if err := groupService.ValidateGroup(ctx, feature.GroupID, types.GroupEntityTypeFeature); err != nil {
				return nil, err
			}
		}
	}

	// Update alert settings if provided
	if req.AlertSettings != nil {
		// Start with existing settings (preserve what's not being updated)
		newAlertSettings := &types.AlertSettings{}
		if feature.AlertSettings != nil {
			// Preserve existing critical, warning, info, and alert_enabled if not being updated
			newAlertSettings.Critical = feature.AlertSettings.Critical
			newAlertSettings.Warning = feature.AlertSettings.Warning
			newAlertSettings.Info = feature.AlertSettings.Info
			newAlertSettings.AlertEnabled = feature.AlertSettings.AlertEnabled
		}

		// Overwrite with request values (partial update support)
		if req.AlertSettings.Critical != nil {
			newAlertSettings.Critical = req.AlertSettings.Critical
		}
		if req.AlertSettings.Warning != nil {
			newAlertSettings.Warning = req.AlertSettings.Warning
		}
		if req.AlertSettings.Info != nil {
			newAlertSettings.Info = req.AlertSettings.Info
		}
		if req.AlertSettings.AlertEnabled != nil {
			newAlertSettings.AlertEnabled = req.AlertSettings.AlertEnabled
		} else if feature.AlertSettings == nil {
			// If no previous alert settings exist and alert_enabled not provided, default to false
			newAlertSettings.AlertEnabled = lo.ToPtr(false)
		}

		// Validate the FINAL merged state (not the partial request)
		if err := newAlertSettings.Validate(); err != nil {
			return nil, err
		}

		// Validation passed - now assign to feature
		feature.AlertSettings = newAlertSettings
	}

	// Validate units are set together
	if (feature.UnitSingular == "" && feature.UnitPlural != "") || (feature.UnitPlural == "" && feature.UnitSingular != "") {
		return nil, ierr.NewError("unit_singular and unit_plural must be set together").
			WithHint("Unit singular and unit plural must be set together").
			Mark(ierr.ErrValidation)
	}

	hasMeter := feature.Type == types.FeatureTypeMetered && feature.MeterID != ""
	if !hasMeter && req.FilterExpression != nil {
		return nil, ierr.NewError("filter_expression needs a metered feature").
			WithHint("Only a metered feature can have a filter expression").
			Mark(ierr.ErrValidation)
	}

	err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if hasMeter && (req.Filters != nil || req.FilterExpression != nil) {
			meterReq := dto.UpdateMeterRequest{Filters: lo.FromPtr(req.Filters), FilterExpression: req.FilterExpression}
			if _, err := NewMeterService(s.MeterRepo).UpdateMeter(txCtx, feature.MeterID, meterReq); err != nil {
				return err
			}
		}
		return s.FeatureRepo.Update(txCtx, feature)
	})
	if err != nil {
		return nil, err
	}

	// Publish webhook event
	s.publishSystemEvent(ctx, types.WebhookEventFeatureUpdated, feature.ID)

	response := &dto.FeatureResponse{Feature: feature}
	if feature.GroupID != "" {
		groupService := NewGroupService(s.ServiceParams)
		if groupResp, err := groupService.GetGroup(ctx, feature.GroupID); err != nil {
			s.Logger.Info(ctx, "failed to fetch group for feature update response", "group_id", feature.GroupID, "error", err)
		} else {
			response.Group = groupResp
		}
	}
	return response, nil
}

func (s *featureService) DeleteFeature(ctx context.Context, id string) error {
	if id == "" {
		return ierr.NewError("feature ID is required").
			WithHint("Feature ID is required").
			Mark(ierr.ErrValidation)
	}

	feature, err := s.FeatureRepo.Get(ctx, id)
	if err != nil {
		return ierr.NewError(fmt.Sprintf("Feature with ID %s was not found", id)).
			WithHint("The specified feature does not exist").
			Mark(ierr.ErrNotFound)
	}

	entitlementFilter := types.NewDefaultEntitlementFilter()
	entitlementFilter.QueryFilter.Limit = lo.ToPtr(1)
	entitlementFilter.QueryFilter.Status = lo.ToPtr(types.StatusPublished)
	entitlementFilter.FeatureIDs = []string{id}
	entitlements, err := s.EntitlementRepo.List(ctx, entitlementFilter)

	if err != nil {
		return err
	}
	if len(entitlements) > 0 {
		return ierr.NewError("feature is linked to some plans").
			WithHint("Feature is linked to some plans, please remove the feature from the plans first").
			Mark(ierr.ErrInvalidOperation)
	}

	if feature.Type == types.FeatureTypeMetered {
		if err := s.MeterRepo.DisableMeter(ctx, feature.MeterID); err != nil {
			return err
		}
	}

	if err := s.FeatureRepo.Delete(ctx, id); err != nil {
		return err
	}

	// Publish webhook event
	s.publishSystemEvent(ctx, types.WebhookEventFeatureDeleted, id)

	return nil
}

func (s *featureService) publishSystemEvent(ctx context.Context, eventName types.WebhookEventName, featureID string) {
	webhookPayload, err := json.Marshal(webhookDto.InternalFeatureEvent{
		FeatureID: featureID,
		TenantID:  types.GetTenantID(ctx),
	})
	if err != nil {
		s.Logger.Error(ctx, "failed to marshal webhook payload", "error", err)
		return
	}

	webhookEvent := &types.WebhookEvent{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SYSTEM_EVENT),
		EventName:     eventName,
		TenantID:      types.GetTenantID(ctx),
		EnvironmentID: types.GetEnvironmentID(ctx),
		UserID:        types.GetUserID(ctx),
		Timestamp:     clock.Now(),
		Payload:       json.RawMessage(webhookPayload),
		EntityType:    types.SystemEntityTypeFeature,
		EntityID:      featureID,
	}
	if err := s.WebhookPublisher.PublishWebhook(ctx, webhookEvent); err != nil {
		s.Logger.Error(ctx, "failed to publish webhook event", "event_name", webhookEvent.EventName, "error", err)
	}
}

// CloneFeature clones a feature within the same environment with a new name and lookup_key.
// Cross-env feature cloning is handled exclusively by the environment clone Temporal workflow.
func (s *featureService) CloneFeature(ctx context.Context, id string, req dto.CloneFeatureRequest) (*dto.FeatureResponse, error) {
	if id == "" {
		return nil, ierr.NewError("feature ID is required").
			WithHint("Please provide a valid feature ID").
			Mark(ierr.ErrValidation)
	}

	if err := req.Validate(); err != nil {
		return nil, err
	}

	sourceFeature, err := s.FeatureRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	// Check lookup_key uniqueness among published features in the same environment
	lookupFilter := types.NewNoLimitFeatureFilter()
	lookupFilter.LookupKey = req.LookupKey
	lookupFilter.QueryFilter.Status = lo.ToPtr(types.StatusPublished)
	existing, err := s.FeatureRepo.List(ctx, lookupFilter)
	if err != nil {
		return nil, err
	}
	if len(existing) > 0 {
		return nil, ierr.NewError("a published feature with this lookup_key already exists").
			WithHint("Please choose a different lookup_key for the cloned feature").
			WithReportableDetails(map[string]interface{}{
				"lookup_key": req.LookupKey,
			}).
			Mark(ierr.ErrAlreadyExists)
	}

	// Resolve description: request override takes precedence
	description := sourceFeature.Description
	if req.Description != nil {
		description = *req.Description
	}

	// Merge metadata: source first, then req overlay, then source_feature_id
	merged := make(types.Metadata, len(sourceFeature.Metadata)+len(req.Metadata)+1)
	for k, v := range sourceFeature.Metadata {
		merged[k] = v
	}
	for k, v := range req.Metadata {
		merged[k] = v
	}
	merged["source_feature_id"] = id

	newFeature := &feature.Feature{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_FEATURE),
		Name:          req.Name,
		LookupKey:     req.LookupKey,
		Description:   description,
		Type:          sourceFeature.Type,
		Metadata:      merged,
		UnitSingular:  sourceFeature.UnitSingular,
		UnitPlural:    sourceFeature.UnitPlural,
		ReportingUnit: sourceFeature.ReportingUnit,
		AlertSettings: sourceFeature.AlertSettings,
		GroupID:       sourceFeature.GroupID,
		ProductID:     sourceFeature.ProductID,
		EnvironmentID: sourceFeature.EnvironmentID,
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}

	// For metered features, deep-copy the meter so the clone is fully independent.
	// Sharing the meter would cause UpdateFeature (mutates filters) or DeleteFeature
	// (disables the meter) on the clone to silently break the source feature.
	if err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if sourceFeature.Type == types.FeatureTypeMetered && sourceFeature.MeterID != "" {
			sourceMeter, err := s.MeterRepo.GetMeter(txCtx, sourceFeature.MeterID)
			if err != nil {
				return fmt.Errorf("failed to fetch source meter: %w", err)
			}
			filtersCopy := make([]meter.Filter, len(sourceMeter.Filters))
			copy(filtersCopy, sourceMeter.Filters)
			newMeter := &meter.Meter{
				ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_METER),
				Name:             sourceMeter.Name,
				EventName:        sourceMeter.EventName,
				Aggregation:      sourceMeter.Aggregation,
				Filters:          filtersCopy,
				FilterExpression: sourceMeter.FilterExpression,
				ResetUsage:       sourceMeter.ResetUsage,
				EnvironmentID:    sourceFeature.EnvironmentID,
				BaseModel:        types.GetDefaultBaseModel(txCtx),
			}
			newMeter.Status = types.StatusPublished
			if err := s.MeterRepo.CreateMeter(txCtx, newMeter); err != nil {
				return fmt.Errorf("failed to create meter copy: %w", err)
			}
			newFeature.MeterID = newMeter.ID
		}
		return s.FeatureRepo.Create(txCtx, newFeature)
	}); err != nil {
		return nil, err
	}

	s.Logger.Info(ctx, "feature cloned successfully",
		"source_feature_id", id,
		"new_feature_id", newFeature.ID,
	)

	// Publish webhook event
	s.publishSystemEvent(ctx, types.WebhookEventFeatureCreated, newFeature.ID)

	response := &dto.FeatureResponse{Feature: newFeature}
	if newFeature.Type == types.FeatureTypeMetered && newFeature.MeterID != "" {
		clonedMeter, err := s.MeterRepo.GetMeter(ctx, newFeature.MeterID)
		if err != nil {
			s.Logger.Info(ctx, "failed to fetch meter for cloned feature response", "meter_id", newFeature.MeterID, "error", err)
		} else {
			response.Meter = dto.ToMeterResponse(clonedMeter)
		}
	}
	if newFeature.GroupID != "" {
		groupService := NewGroupService(s.ServiceParams)
		if groupResp, err := groupService.GetGroup(ctx, newFeature.GroupID); err != nil {
			s.Logger.Info(ctx, "failed to fetch group for cloned feature response", "group_id", newFeature.GroupID, "error", err)
		} else {
			response.Group = groupResp
		}
	}
	return response, nil
}
