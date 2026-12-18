package types

import (
	"fmt"
	"strings"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/samber/lo"
)

// ARRComputeScope identifies the set of subscriptions an ARRCompute workflow run targets.
type ARRComputeScope string

const (
	ARRComputeScopeCustomer    ARRComputeScope = "customer"
	ARRComputeScopePlan        ARRComputeScope = "plan"
	ARRComputeScopeAddon       ARRComputeScope = "addon"
	ARRComputeScopeEnvironment ARRComputeScope = "environment"
	ARRComputeScopeReplay      ARRComputeScope = "replay"
)

var allowedARRComputeScopes = []ARRComputeScope{
	ARRComputeScopeCustomer,
	ARRComputeScopePlan,
	ARRComputeScopeAddon,
	ARRComputeScopeEnvironment,
	ARRComputeScopeReplay,
}

func (s ARRComputeScope) String() string {
	return string(s)
}

func (s ARRComputeScope) Validate() error {
	if lo.Contains(allowedARRComputeScopes, s) {
		return nil
	}
	return ierr.NewError("invalid ARR compute scope").
		WithHint(fmt.Sprintf("ARR compute scope must be one of: %s", strings.Join(lo.Map(allowedARRComputeScopes, func(v ARRComputeScope, _ int) string { return string(v) }), ", "))).
		Mark(ierr.ErrValidation)
}

// RequiresScopeID reports whether the scope targets a specific entity ID (customer, plan, or addon).
func (s ARRComputeScope) RequiresScopeID() bool {
	return s == ARRComputeScopeCustomer || s == ARRComputeScopePlan || s == ARRComputeScopeAddon
}

// ARRWaterfallStatus is the readiness state returned by the ARR waterfall report.
type ARRWaterfallStatus string

const (
	ARRWaterfallStatusDisabled  ARRWaterfallStatus = "disabled"
	ARRWaterfallStatusPreparing ARRWaterfallStatus = "preparing"
	ARRWaterfallStatusReady     ARRWaterfallStatus = "ready"
)

var allowedARRWaterfallStatuses = []ARRWaterfallStatus{
	ARRWaterfallStatusDisabled,
	ARRWaterfallStatusPreparing,
	ARRWaterfallStatusReady,
}

func (s ARRWaterfallStatus) String() string { return string(s) }

func (s ARRWaterfallStatus) Validate() error {
	return validateARREnum(s, allowedARRWaterfallStatuses, "ARR waterfall status")
}

// ARRWaterfallGranularity is the reporting period bucket size for the ARR waterfall.
type ARRWaterfallGranularity string

const (
	ARRWaterfallGranularityMonth ARRWaterfallGranularity = "month"
	ARRWaterfallGranularityWeek  ARRWaterfallGranularity = "week"
	ARRWaterfallGranularityDay   ARRWaterfallGranularity = "day"
)

var allowedARRWaterfallGranularities = []ARRWaterfallGranularity{
	ARRWaterfallGranularityMonth,
	ARRWaterfallGranularityWeek,
	ARRWaterfallGranularityDay,
}

func (g ARRWaterfallGranularity) String() string { return string(g) }

func (g ARRWaterfallGranularity) Validate() error {
	return validateARREnum(g, allowedARRWaterfallGranularities, "ARR waterfall granularity")
}

// ARRWaterfallMetric selects annualized (arr) or monthly (mrr) run rate.
type ARRWaterfallMetric string

const (
	ARRWaterfallMetricARR ARRWaterfallMetric = "arr"
	ARRWaterfallMetricMRR ARRWaterfallMetric = "mrr"
)

var allowedARRWaterfallMetrics = []ARRWaterfallMetric{
	ARRWaterfallMetricARR,
	ARRWaterfallMetricMRR,
}

func (m ARRWaterfallMetric) String() string { return string(m) }

func (m ARRWaterfallMetric) Validate() error {
	return validateARREnum(m, allowedARRWaterfallMetrics, "ARR waterfall metric")
}

// ARRWaterfallDiscounts controls whether recurring discounts are deducted from gross ARR.
type ARRWaterfallDiscounts string

const (
	ARRWaterfallDiscountsIncluded ARRWaterfallDiscounts = "included"
	ARRWaterfallDiscountsExcluded ARRWaterfallDiscounts = "excluded"
)

var allowedARRWaterfallDiscounts = []ARRWaterfallDiscounts{
	ARRWaterfallDiscountsIncluded,
	ARRWaterfallDiscountsExcluded,
}

func (d ARRWaterfallDiscounts) String() string { return string(d) }

func (d ARRWaterfallDiscounts) Validate() error {
	return validateARREnum(d, allowedARRWaterfallDiscounts, "ARR waterfall discounts")
}

// ARRWaterfallClassifyBy selects the unit at which movements are classified.
type ARRWaterfallClassifyBy string

const (
	ARRWaterfallClassifyByCustomer ARRWaterfallClassifyBy = "customer"
	ARRWaterfallClassifyByProduct  ARRWaterfallClassifyBy = "product"
)

var allowedARRWaterfallClassifyBy = []ARRWaterfallClassifyBy{
	ARRWaterfallClassifyByCustomer,
	ARRWaterfallClassifyByProduct,
}

func (c ARRWaterfallClassifyBy) String() string { return string(c) }

func (c ARRWaterfallClassifyBy) Validate() error {
	return validateARREnum(c, allowedARRWaterfallClassifyBy, "ARR waterfall classify_by")
}

// ARRWaterfallMovement classifies a unit's period-over-period ARR change.
type ARRWaterfallMovement string

const (
	ARRWaterfallMovementNew         ARRWaterfallMovement = "new"
	ARRWaterfallMovementExpansion   ARRWaterfallMovement = "expansion"
	ARRWaterfallMovementContraction ARRWaterfallMovement = "contraction"
	ARRWaterfallMovementChurn       ARRWaterfallMovement = "churn"
)

var allowedARRWaterfallMovements = []ARRWaterfallMovement{
	ARRWaterfallMovementNew,
	ARRWaterfallMovementExpansion,
	ARRWaterfallMovementContraction,
	ARRWaterfallMovementChurn,
}

func (m ARRWaterfallMovement) String() string { return string(m) }

func (m ARRWaterfallMovement) Validate() error {
	return validateARREnum(m, allowedARRWaterfallMovements, "ARR waterfall movement")
}

func validateARREnum[T ~string](val T, allowed []T, label string) error {
	if lo.Contains(allowed, val) {
		return nil
	}
	names := lo.Map(allowed, func(v T, _ int) string { return string(v) })
	return ierr.NewErrorf("invalid %s", label).
		WithHint(fmt.Sprintf("%s must be one of: %s", label, strings.Join(names, ", "))).
		Mark(ierr.ErrValidation)
}
