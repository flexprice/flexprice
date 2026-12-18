package selfbilling

import (
	"context"
	"errors"

	"github.com/flexprice/flexprice/internal/types"
)

// syncStatuses aligns every tenant's status with its Flexprice Cloud subscription; one tenant's failure never stops the rest.
func (s *selfBillingService) syncStatuses(ctx context.Context) error {
	billing := s.Config.Billing
	tenantIDs, err := s.SelfBillingPostgresRepo.ListBillingTenantIDs(ctx, billing.NormalizedTenantScope(), billing.TenantID, types.StatusPublished)
	if err != nil {
		return err
	}

	var errs []error
	for _, tenantID := range tenantIDs {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}

		tenantCtx := types.SetEnvironmentID(types.SetTenantID(ctx, tenantID), "")
		if err := s.syncTenant(tenantCtx, tenantID); err != nil {
			s.Logger.Error(tenantCtx, "self-billing status sync failed", "error", err, "tenant_id", tenantID)
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// syncTenant reads Flexprice Cloud before the tenant row, so a checkout that lands meanwhile is not overwritten with stale state.
func (s *selfBillingService) syncTenant(ctx context.Context, tenantID string) error {
	remote, err := s.client.LatestSubscription(ctx, s.extID(tenantID))
	if err != nil {
		return err
	}

	t, err := s.TenantRepo.GetByID(ctx, tenantID)
	if err != nil {
		return err
	}

	// A trialing tenant without a subscription missed provisioning at signup, so retry it.
	if remote == nil && t.InternalStatus == types.TenantInternalStatusTrialing {
		return s.provision(ctx, tenantID, t.Name, t.BillingDetails.Email)
	}

	_, err = s.updateTenantStatus(ctx, t, remote)
	return err
}
