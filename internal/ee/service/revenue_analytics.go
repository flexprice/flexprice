package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/events"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

type RevenueAnalyticsService = interfaces.RevenueAnalyticsService

type revenueAnalyticsService struct {
	ServiceParams
	costsheetUsageTrackingService CostSheetUsageTrackingService
}

func NewRevenueAnalyticsService(params ServiceParams, costsheetUsageTrackingService CostSheetUsageTrackingService) RevenueAnalyticsService {
	return &revenueAnalyticsService{
		ServiceParams:                 params,
		costsheetUsageTrackingService: costsheetUsageTrackingService,
	}
}

// GetDetailedCostAnalytics retrieves detailed cost analytics with derived metrics
func (s *revenueAnalyticsService) GetDetailedCostAnalytics(
	ctx context.Context,
	req *dto.GetCostAnalyticsRequest,
) (*dto.GetDetailedCostAnalyticsResponse, error) {
	// Validate request
	if err := req.Validate(); err != nil {
		return nil, ierr.WithError(err).
			WithHint("Invalid cost analytics request").
			Mark(ierr.ErrValidation)
	}

	// 1. Fetch revenue analytics from meter usage.
	meterUsageService := NewMeterUsageService(s.ServiceParams)
	revenueAnalytics, err := meterUsageService.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: req.ExternalCustomerID,
		FeatureIDs:         req.FeatureIDs,
		StartTime:          req.StartTime,
		EndTime:            req.EndTime,
		Expand:             req.Expand,
		PropertyFilters:    req.PropertyFilters,
		IncludeChildren:    req.IncludeChildren,
		BilledCostsOnly:    true,
	})
	if err != nil {
		return nil, err
	}

	// 2. Fetch cost analytics in the revenue currency from the meter_usage-backed costsheet path.
	var costUnavailableReason string
	costAnalytics, err := s.costsheetUsageTrackingService.GetCostAnalyticsFromMeterUsage(ctx, req, revenueAnalytics.Currency)
	switch {
	case err == nil:
		if costAnalytics.CostUnavailableReason != "" {
			costUnavailableReason = costAnalytics.CostUnavailableReason
			costAnalytics = nil
		}
	case ierr.IsNotFound(err):
		s.Logger.Info(ctx, "failed to fetch cost analytics", "error", err)
		costAnalytics = nil
	default:
		s.Logger.Error(ctx, "failed to calculate cost analytics", "error", err)
		costUnavailableReason = "Cost could not be calculated."
		costAnalytics = nil
	}

	// 3. Build response with derived metrics
	response := &dto.GetDetailedCostAnalyticsResponse{
		CostAnalytics: []dto.CostAnalyticItem{},
		TotalCost:     decimal.Zero,
		TotalRevenue:  decimal.Zero,
		Margin:        decimal.Zero,
		MarginPercent: decimal.Zero,
		ROI:           decimal.Zero,
		ROIPercent:    decimal.Zero,
		StartTime:     req.StartTime,
		EndTime:       req.EndTime,
	}
	response.CostUnavailableReason = costUnavailableReason

	// Populate cost analytics if available
	if costAnalytics != nil {
		response.CostAnalytics = costAnalytics.CostAnalytics
		response.TotalCost = costAnalytics.TotalCost
		response.StartTime = costAnalytics.StartTime
		response.EndTime = costAnalytics.EndTime
	}

	// Calculate total revenue from revenue analytics
	for _, item := range revenueAnalytics.Items {
		response.TotalRevenue = response.TotalRevenue.Add(item.TotalCost) // TotalCost in usage analytics represents revenue
	}

	// Currency follows events analytics: first subscription currency from meter usage.
	// Fall back to costsheet price currency when revenue analytics has none.
	if revenueAnalytics.Currency != "" {
		response.Currency = revenueAnalytics.Currency
	} else if costAnalytics != nil && costAnalytics.Currency != "" {
		response.Currency = costAnalytics.Currency
	}

	// Calculate derived metrics if cost is available
	if costAnalytics != nil {
		response.Margin = response.TotalRevenue.Sub(response.TotalCost)

		if !response.TotalRevenue.IsZero() {
			response.MarginPercent = response.Margin.Div(response.TotalRevenue).Mul(decimal.NewFromInt(100))
		}

		if !response.TotalCost.IsZero() {
			response.ROI = response.Margin.Div(response.TotalCost)
			response.ROIPercent = response.ROI.Mul(decimal.NewFromInt(100))
		}
	}

	// Return response even if cost analytics failed
	return response, nil
}
