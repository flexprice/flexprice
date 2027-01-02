package service

import (
	"context"
	"strings"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/flexprice/flexprice/internal/domain/coupon"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// CouponValidationError represents validation errors with structured details
type CouponValidationError struct {
	Code    types.CouponValidationErrorCode `json:"code"`
	Message string                          `json:"message"`
	Details map[string]interface{}          `json:"details,omitempty"`
}

func (e *CouponValidationError) Error() string {
	return e.Message
}

// CouponValidationService defines the interface for coupon validation operations
type CouponValidationService interface {
	// Core validation method - stateless, accepts coupon and subscription objects directly
	ValidateCoupon(ctx context.Context, coupon coupon.Coupon, subscription *subscription.Subscription) error
	// Basic coupon validation (status, validity, etc.)
	ValidateCouponBasic(coupon coupon.Coupon) error
}

// couponValidationService implements CouponValidationService
type couponValidationService struct {
	ServiceParams
}

// NewCouponValidationService creates a new coupon validation service
func NewCouponValidationService(params ServiceParams) CouponValidationService {
	return &couponValidationService{
		ServiceParams: params,
	}
}

// ValidateCoupon validates a coupon with optional subscription context
// This is a stateless method that accepts coupon and subscription objects directly. It decides whether a
// coupon may be attached; an attached coupon keeps applying after it expires, fills up or is archived.
func (s *couponValidationService) ValidateCoupon(ctx context.Context, coupon coupon.Coupon, subscription *subscription.Subscription) error {
	var subscriptionID *string
	if subscription != nil {
		subscriptionID = &subscription.ID
	}

	s.Logger.Info(ctx, "validating coupon for subscription association",
		"coupon_id", coupon.ID,
		"subscription_id", subscriptionID)

	// Priority 1: Basic coupon validation
	if err := s.ValidateCouponBasic(coupon); err != nil {
		return err
	}

	// Priority 2: Business rule validation
	if err := s.validateCouponBusinessRules(coupon, subscription); err != nil {
		return err
	}

	// Priority 3: Redemption validation
	if err := s.validateCouponRedemption(coupon); err != nil {
		return err
	}

	// Priority 4: Subscription-specific validation
	if subscription != nil {
		if err := s.validateCouponCadence(coupon); err != nil {
			return err
		}
	}

	s.Logger.Info(ctx, "coupon validation for subscription successful",
		"coupon_id", coupon.ID,
		"subscription_id", subscriptionID)

	return nil
}

// ValidateCouponBasic performs basic coupon validation (public method)
func (s *couponValidationService) ValidateCouponBasic(coupon coupon.Coupon) error {

	// Check if coupon is published
	if coupon.Status != types.StatusPublished {
		return &CouponValidationError{
			Code:    types.CouponValidationErrorCodeNotPublished,
			Message: "Coupon is not published",
			Details: map[string]interface{}{
				"coupon_id": coupon.ID,
				"status":    coupon.Status,
			},
		}
	}

	return nil
}

// Priority 2: Business rule validation for subscription
func (s *couponValidationService) validateCouponBusinessRules(coupon coupon.Coupon, subscription *subscription.Subscription) error {
	// Date range validation
	if err := s.validateCouponDateRange(coupon); err != nil {
		return err
	}

	// Currency validation (if subscription exists and has currency)
	if subscription != nil && subscription.Currency != "" {
		if err := s.validateCouponCurrency(coupon, subscription.Currency); err != nil {
			return err
		}
	}

	return nil
}

// Date range validation
func (s *couponValidationService) validateCouponDateRange(coupon coupon.Coupon) error {
	now := clock.Now()

	// Check redeem_after date
	if coupon.RedeemAfter != nil {
		if now.Before(*coupon.RedeemAfter) {
			return &CouponValidationError{
				Code:    types.CouponValidationErrorCodeNotActive,
				Message: "Coupon is not yet active",
				Details: map[string]interface{}{
					"coupon_id":    coupon.ID,
					"redeem_after": coupon.RedeemAfter,
					"current_time": now,
				},
			}
		}
	}

	// Check redeem_before date
	if coupon.RedeemBefore != nil {
		if now.After(*coupon.RedeemBefore) {
			return &CouponValidationError{
				Code:    types.CouponValidationErrorCodeExpired,
				Message: "Coupon has expired",
				Details: map[string]interface{}{
					"coupon_id":     coupon.ID,
					"redeem_before": coupon.RedeemBefore,
					"current_time":  now,
				},
			}
		}
	}

	return nil
}

// Currency validation
func (s *couponValidationService) validateCouponCurrency(coupon coupon.Coupon, targetCurrency string) error {
	// Percentage coupons are currency-agnostic; skip currency check
	if coupon.Type == types.CouponTypePercentage {
		return nil
	}
	// If coupon has specific currency, it must match target currency
	if coupon.Currency != "" {
		if !strings.EqualFold(coupon.Currency, targetCurrency) {
			return &CouponValidationError{
				Code:    types.CouponValidationErrorCodeCurrencyMismatch,
				Message: "Coupon currency does not match target currency",
				Details: map[string]interface{}{
					"coupon_id":       coupon.ID,
					"coupon_currency": coupon.Currency,
					"target_currency": targetCurrency,
				},
			}
		}
	}

	return nil
}

// Priority 5: Redemption validation
func (s *couponValidationService) validateCouponRedemption(coupon coupon.Coupon) error {
	// Check if coupon has reached max redemptions
	if coupon.MaxRedemptions != nil {
		if coupon.TotalRedemptions >= *coupon.MaxRedemptions {
			return &CouponValidationError{
				Code:    types.CouponValidationErrorCodeRedemptionLimitReached,
				Message: "Coupon has reached maximum redemptions",
				Details: map[string]interface{}{
					"coupon_id":         coupon.ID,
					"max_redemptions":   *coupon.MaxRedemptions,
					"total_redemptions": coupon.TotalRedemptions,
				},
			}
		}
	}

	return nil
}

// validateCouponCadence rejects a coupon whose cadence can't be billed. How often an attached coupon
// has been used is checked when it is applied, never here.
func (s *couponValidationService) validateCouponCadence(coupon coupon.Coupon) error {
	switch coupon.Cadence {
	case types.CouponCadenceOnce, types.CouponCadenceForever:
		return nil
	case types.CouponCadenceRepeated:
		if lo.FromPtr(coupon.DurationInPeriods) > 0 {
			return nil
		}
		return &CouponValidationError{
			Code:    types.CouponValidationErrorCodeInvalidRepeatedCadence,
			Message: "Repeated cadence requires valid duration_in_periods",
			Details: map[string]interface{}{
				"coupon_id":           coupon.ID,
				"duration_in_periods": coupon.DurationInPeriods,
			},
		}
	default:
		return &CouponValidationError{
			Code:    types.CouponValidationErrorCodeInvalidCadence,
			Message: "Invalid coupon cadence",
			Details: map[string]interface{}{
				"coupon_id": coupon.ID,
				"cadence":   coupon.Cadence,
			},
		}
	}
}
