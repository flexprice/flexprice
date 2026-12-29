package selfbilling

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/tenant"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/types"
)

// provisionTimeout bounds the detached provisioning of a new tenant on Flexprice Cloud.
const provisionTimeout = 2 * time.Minute

var errDisabled = ierr.NewError("self-billing is not enabled").
	WithHint("Self-billing is not enabled for this deployment").
	Mark(ierr.ErrNotFound)

var errMisconfigured = ierr.NewError("self-billing is enabled but not fully configured").
	WithHint("Set billing region, api_host, api_key, default_plan_id and dashboard_url on this service, or turn billing.enabled off").
	Mark(ierr.ErrInvalidOperation)

// Service bills this region's tenants through Flexprice Cloud.
type Service interface {
	interfaces.SelfBillingHook
	Status(ctx context.Context, tenantID string) (*dto.SelfBillingStatusResponse, error)

	// StartCheckout saves the billing details and opens the trial-end checkout of the tenant's subscription.
	StartCheckout(ctx context.Context, tenantID string, req dto.SelfBillingCheckoutRequest) (*dto.SelfBillingCheckoutResponse, error)

	// PollCheckout reports the tenant's checkout and activates the tenant once its subscription is active.
	PollCheckout(ctx context.Context, tenantID, checkoutID string) (*dto.SelfBillingCheckoutResponse, error)

	// CancelCheckout cancels the tenant's own open checkout.
	CancelCheckout(ctx context.Context, tenantID, checkoutID string) error

	// Summary returns the tenant's subscription, recent finalized invoices and usage on Flexprice Cloud.
	Summary(ctx context.Context, tenantID string) (*dto.SelfBillingSummaryResponse, error)

	// PortalSession opens the customer portal for the tenant's own Flexprice Cloud customer.
	PortalSession(ctx context.Context, tenantID string) (*dto.SelfBillingPortalResponse, error)

	// RunHourly pushes the closed hours' usage to Flexprice Cloud, then syncs every tenant's status from it.
	RunHourly(ctx context.Context) error

	// SetTenantStatus updates a tenant's internal status and syncs its Flexprice Cloud subscription in a transaction.
	SetTenantStatus(ctx context.Context, tenantID string, change TenantStatusChange) (*tenant.Tenant, error)

	// OnActiveTenantCreated provisions an admin-created active tenant on Flexprice Cloud in the background
	// and activates its default-plan trial immediately.
	OnActiveTenantCreated(ctx context.Context, tenantID, name, email string)
}

type selfBillingService struct {
	service.ServiceParams

	client   billingClient // nil when disabled
	settings service.SettingsService
	envs     service.EnvironmentService
}

// New builds the self-billing service; every method is a no-op unless billing config enables self-billing.
func New(params service.ServiceParams) Service {
	settings := service.NewSettingsService(params)
	s := &selfBillingService{
		ServiceParams: params,
		settings:      settings,
		envs:          service.NewEnvironmentService(params.EnvironmentRepo, service.NewEnvAccessService(params.Config), settings, params),
	}
	if params.Config != nil && params.Config.Billing.IsSelfBillingEnabled() {
		s.client = newRemoteClient(params.Config.Billing)
	}
	return s
}

func (s *selfBillingService) enabled() bool {
	return s.client != nil
}

func (s *selfBillingService) billsTenant(t *tenant.Tenant) bool {
	return s.enabled() && t != nil && s.Config.Billing.BillsTenant(t.ID, t.BillingScope)
}

func (s *selfBillingService) extID(tenantID string) string {
	return externalID(s.Config.Billing.Region, tenantID)
}

func (s *selfBillingService) Status(ctx context.Context, tenantID string) (*dto.SelfBillingStatusResponse, error) {
	if !s.enabled() {
		return &dto.SelfBillingStatusResponse{Enabled: false}, nil
	}

	t, err := s.TenantRepo.GetByID(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	if !s.billsTenant(t) {
		return &dto.SelfBillingStatusResponse{Enabled: false}, nil
	}
	return &dto.SelfBillingStatusResponse{Enabled: true, Status: t.InternalStatus}, nil
}

// OnTenantCreated provisions the tenant in the background so signup never waits on Flexprice Cloud.
func (s *selfBillingService) OnTenantCreated(ctx context.Context, tenantID, name, email string) {
	if !s.enabled() || s.Config.Billing.IsBillingTenant(tenantID) {
		return
	}

	s.runDetached(ctx, "provisioning", tenantID, func(ctx context.Context) error {
		return s.provision(ctx, tenantID, name, email)
	})
}

// OnActiveTenantCreated provisions an admin-created active tenant in the background and activates its
// default-plan trial immediately so Flexprice Cloud stays in sync with the tenant's active status.
func (s *selfBillingService) OnActiveTenantCreated(ctx context.Context, tenantID, name, email string) {
	if !s.enabled() || s.Config.Billing.IsBillingTenant(tenantID) {
		return
	}

	s.runDetached(ctx, "active provisioning", tenantID, func(ctx context.Context) error {
		return s.provisionActive(ctx, tenantID, name, email)
	})
}

// OnTenantBillingDetailsUpdated copies the tenant's name and address to its Flexprice Cloud customer in the
// background; checkout saves the address too, so a failure here is only logged.
func (s *selfBillingService) OnTenantBillingDetailsUpdated(ctx context.Context, tenantID string) {
	if !s.enabled() || s.Config.Billing.IsBillingTenant(tenantID) {
		return
	}

	s.runDetached(ctx, "billing details sync", tenantID, func(ctx context.Context) error {
		return s.syncBillingDetails(ctx, tenantID)
	})
}

// syncBillingDetails sends the latest stored details, so overlapping updates converge, and provisions first
// in case the update raced signup.
func (s *selfBillingService) syncBillingDetails(ctx context.Context, tenantID string) error {
	t, err := s.TenantRepo.GetByID(ctx, tenantID)
	if err != nil {
		return err
	}
	if !s.billsTenant(t) {
		return nil
	}

	if err := s.provision(ctx, t.ID, t.Name, t.BillingDetails.Email); err != nil {
		return err
	}

	address := t.BillingDetails.Address
	return s.client.UpdateBillingDetails(ctx, s.extID(t.ID), billingDetails{
		name:       t.Name,
		line1:      address.Line1,
		line2:      address.Line2,
		city:       address.City,
		state:      address.State,
		country:    address.Country,
		postalCode: address.PostalCode,
	})
}

// runDetached runs fn after the request returns, bounded by provisionTimeout; failures and panics are logged.
func (s *selfBillingService) runDetached(ctx context.Context, op, tenantID string, fn func(context.Context) error) {
	detached := context.WithoutCancel(ctx)
	go func() {
		ctx, cancel := context.WithTimeout(detached, provisionTimeout)
		defer cancel()

		defer func() {
			if r := recover(); r != nil {
				s.Logger.Error(ctx, "self-billing background task panicked", "error", fmt.Errorf("panic: %v", r), "operation", op, "tenant_id", tenantID)
			}
		}()

		if err := fn(ctx); err != nil {
			s.Logger.Error(ctx, "self-billing background task failed", "error", err, "operation", op, "tenant_id", tenantID)
		}
	}()
}

// provision ensures the Flexprice Cloud customer and starts a self-serve trial when it has no subscription on any plan yet.
func (s *selfBillingService) provision(ctx context.Context, tenantID, name, email string) error {
	created, err := s.ensureCustomerAndTrial(ctx, tenantID, name, email)
	if err != nil {
		return err
	}

	if created {
		s.notify(ctx, alert{
			Event:      alertTrialStarted,
			TenantID:   tenantID,
			TenantName: name,
			Email:      email,
		})
	}
	return nil
}

// provisionActive ensures the Flexprice Cloud customer and trial, then activates the trial immediately.
func (s *selfBillingService) provisionActive(ctx context.Context, tenantID, name, email string) error {
	if _, err := s.ensureCustomerAndTrial(ctx, tenantID, name, email); err != nil {
		return err
	}

	sub, err := s.client.LatestSubscription(ctx, s.extID(tenantID))
	if err != nil || sub == nil {
		return err
	}
	if sub.status == types.SubscriptionStatusTrialing {
		if err := s.client.ActivateTrial(ctx, sub.id); err != nil {
			return err
		}
		s.notify(ctx, alert{
			Event:      alertTenantActivated,
			TenantID:   tenantID,
			TenantName: name,
			Email:      email,
			FromStatus: types.TenantInternalStatusTrialing,
			ToStatus:   types.TenantInternalStatusActive,
		})
	}
	return nil
}

func (s *selfBillingService) ensureCustomerAndTrial(ctx context.Context, tenantID, name, email string) (bool, error) {
	in := customerInput{
		extID:    s.extID(tenantID),
		name:     name,
		email:    email,
		tenantID: tenantID,
	}

	// Customers made by the removed in-process path are keyed by the bare tenant ID.
	if s.Config.Billing.TenantID != "" {
		in.legacyExtID = tenantID
	}

	if err := s.client.EnsureCustomer(ctx, in); err != nil {
		return false, err
	}

	return s.client.StartTrial(ctx, in.extID)
}

// RunHourly syncs statuses even when the usage push fails, and returns both errors joined.
func (s *selfBillingService) RunHourly(ctx context.Context) error {
	if !s.enabled() {
		return nil
	}

	pushErr := s.pushUsage(ctx, clock.Now())
	syncErr := s.syncStatuses(ctx)
	return errors.Join(pushErr, syncErr)
}

// logRemoteFailure logs a Flexprice Cloud failure once, at the handler-facing method that returns it.
func (s *selfBillingService) logRemoteFailure(ctx context.Context, op, tenantID string, err error) {
	if !isRemoteFailure(err) {
		return
	}
	s.Logger.Error(ctx, "self-billing call to flexprice cloud failed", "error", err, "operation", op, "tenant_id", tenantID)
}
