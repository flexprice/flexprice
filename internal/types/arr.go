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
