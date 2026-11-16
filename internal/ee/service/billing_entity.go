package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/billingentity"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/payment"
	"github.com/flexprice/flexprice/internal/domain/settings"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	"github.com/samber/lo"
)

// BillingEntityService owns billing entities and each environment's billing entity mode.
type BillingEntityService interface {
	BillingEntityEnabler
	interfaces.BillingEntityScope

	// WithMode runs fn in a transaction with the mode read from the database; before enabled it holds the shared enable lock.
	WithMode(ctx context.Context, fn func(txCtx context.Context, mode types.BillingEntityMode) error) error
	// ResolveBillingEntityID is the entity a new customer or connection gets; nil when off.
	ResolveBillingEntityID(ctx context.Context, mode types.BillingEntityMode, billingEntityID *string) (*string, error)
	// ResolveConnectionOwner returns the billing entity a new connection belongs to.
	ResolveConnectionOwner(ctx context.Context, mode types.BillingEntityMode, provider types.SecretProvider, billingEntityID *string, hasClientConnectionID bool) (*string, error)
	// EffectiveEntity is the customer's entity; a customer the enable backfill has not reached belongs to the default.
	EffectiveEntity(ctx context.Context, cust *customer.Customer) (*billingentity.BillingEntity, error)
	ValidateFilter(ctx context.Context, billingEntityID string) error
	// RequireEnabled fails unless billing entities are enabled in the environment.
	RequireEnabled(ctx context.Context) error
	// EntityInEnvironment returns the billing entity, as a validation error when it is not in the environment.
	EntityInEnvironment(ctx context.Context, id string) (*billingentity.BillingEntity, error)

	Create(ctx context.Context, req dto.CreateBillingEntityRequest) (*dto.BillingEntityResponse, error)
	Get(ctx context.Context, id string) (*dto.BillingEntityResponse, error)
	List(ctx context.Context, filter *types.BillingEntityFilter) (*dto.ListBillingEntitiesResponse, error)
	Update(ctx context.Context, id string, req dto.UpdateBillingEntityRequest) (*dto.BillingEntityResponse, error)
	// GetBranding returns the entity's own logo and icon URLs.
	GetBranding(ctx context.Context, id string) (*dto.BrandingResponse, error)
	// UploadBrandingAsset stores the entity's logo or icon.
	UploadBrandingAsset(ctx context.Context, id string, req dto.UploadBrandingAssetRequest) (*dto.BrandingResponse, error)
	// RemoveBrandingAsset clears the entity's logo or icon; the stored image stays.
	RemoveBrandingAsset(ctx context.Context, id string, asset types.BrandingAsset) (*dto.BrandingResponse, error)
}

type billingEntityService struct {
	ServiceParams
}

func NewBillingEntityService(params ServiceParams) BillingEntityService {
	return &billingEntityService{ServiceParams: params}
}

// billingEntityEnableLockKey is taken shared by writes that depend on the mode and exclusively by enablement.
func billingEntityEnableLockKey(ctx context.Context) string {
	return "billing_entity_enable:" + types.GetTenantID(ctx) + ":" + types.GetEnvironmentID(ctx)
}

func errBillingEntitiesNotEnabled() error {
	return ierr.WithError(billingentity.ErrNotEnabled).
		WithHint("Billing entities are not enabled in this environment").
		Mark(ierr.ErrValidation)
}

// mode reads the context environment's mode from the database; an environment without the setting is off.
func (s *billingEntityService) mode(ctx context.Context) (types.BillingEntityMode, error) {
	stored, err := s.SettingsRepo.GetByKeyUncached(ctx, types.GetEnvironmentID(ctx), types.SettingKeyBillingEntityConfig)
	if ierr.IsNotFound(err) {
		return types.BillingEntityModeOff, nil
	}
	if err != nil {
		return "", err
	}
	cfg, err := utils.ToStruct[types.BillingEntityConfig](stored.Value)
	if err != nil {
		return "", err
	}
	return cfg.Mode.Normalize(), nil
}

// setMode stores the request environment's mode; only enablement calls it.
func (s *billingEntityService) setMode(ctx context.Context, mode types.BillingEntityMode) error {
	value, err := utils.ToMap(types.BillingEntityConfig{Mode: mode})
	if err != nil {
		return err
	}
	environmentID := types.GetEnvironmentID(ctx)
	stored, err := s.SettingsRepo.GetByKeyUncached(ctx, environmentID, types.SettingKeyBillingEntityConfig)
	if ierr.IsNotFound(err) {
		return s.SettingsRepo.Create(ctx, &settings.Setting{
			ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SETTING),
			EnvironmentID: environmentID,
			Key:           types.SettingKeyBillingEntityConfig,
			Value:         value,
			BaseModel:     types.GetDefaultBaseModel(ctx),
		})
	}
	if err != nil {
		return err
	}
	stored.Value = value
	return s.SettingsRepo.Update(ctx, stored)
}

func (s *billingEntityService) RequireEnabled(ctx context.Context) error {
	mode, err := s.mode(ctx)
	if err != nil {
		return err
	}
	if mode != types.BillingEntityModeEnabled {
		return errBillingEntitiesNotEnabled()
	}
	return nil
}

func (s *billingEntityService) WithMode(ctx context.Context, fn func(txCtx context.Context, mode types.BillingEntityMode) error) error {
	// Enabled is final, so the lock only guards writes against an enablement still to come.
	mode, err := s.mode(ctx)
	if err != nil {
		return err
	}
	if mode == types.BillingEntityModeEnabled {
		return s.DB.WithTx(ctx, func(txCtx context.Context) error {
			return fn(txCtx, mode)
		})
	}
	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := s.DB.LockSharedWithWait(txCtx, postgres.LockRequest{Key: billingEntityEnableLockKey(txCtx)}); err != nil {
			return err
		}
		mode, err := s.mode(txCtx)
		if err != nil {
			return err
		}
		return fn(txCtx, mode)
	})
}

// createDefault makes the environment's default entity from the tenant and copies the tenant-level tax links to it.
func (s *billingEntityService) createDefault(ctx context.Context) (*billingentity.BillingEntity, error) {
	tenantID := types.GetTenantID(ctx)
	t, err := s.TenantRepo.GetByID(ctx, tenantID)
	if err != nil {
		return nil, err
	}

	settingsSvc := NewSettingsService(s.ServiceParams).(*settingsService)
	invoiceConfig, err := GetSetting[types.InvoiceConfig](settingsSvc, ctx, types.SettingKeyInvoiceConfig)
	if err != nil {
		return nil, err
	}

	entity := &billingentity.BillingEntity{
		ID:                  types.GenerateUUIDWithPrefix(types.UUID_PREFIX_BILLING_ENTITY),
		Name:                t.Name,
		IsDefault:           true,
		InvoiceNumberPrefix: invoiceConfig.InvoiceNumberPrefix,
		BillingDetails:      billingentity.BillingDetailsFromTenant(t.BillingDetails),
		EnvironmentID:       types.GetEnvironmentID(ctx),
		BaseModel:           types.GetDefaultBaseModel(ctx),
	}
	if err := s.BillingEntityRepo.Create(ctx, entity); err != nil {
		return nil, err
	}

	taxService := NewTaxService(s.ServiceParams)
	filter := types.NewNoLimitTaxAssociationFilter()
	filter.EntityType = types.TaxRateEntityTypeTenant
	filter.EntityID = tenantID
	tenantLinks, err := taxService.ListTaxAssociations(ctx, filter)
	if err != nil {
		return nil, err
	}
	if len(tenantLinks.Items) > 0 {
		if err := taxService.LinkTaxRatesToEntity(ctx, dto.LinkTaxRateToEntityRequest{
			EntityType:              types.TaxRateEntityTypeBillingEntity,
			EntityID:                entity.ID,
			ExistingTaxAssociations: tenantLinks.Items,
		}); err != nil {
			return nil, err
		}
	}

	s.Logger.Info(ctx, "created default billing entity",
		"billing_entity_id", entity.ID,
		"tax_links_copied", len(tenantLinks.Items))
	return entity, nil
}

func (s *billingEntityService) ResolveBillingEntityID(ctx context.Context, mode types.BillingEntityMode, billingEntityID *string) (*string, error) {
	requestedID := lo.FromPtr(billingEntityID)
	if requestedID != "" && mode != types.BillingEntityModeEnabled {
		return nil, errBillingEntitiesNotEnabled()
	}
	if mode == types.BillingEntityModeOff {
		return nil, nil
	}
	if requestedID != "" {
		entity, err := s.EntityInEnvironment(ctx, requestedID)
		if err != nil {
			return nil, err
		}
		return lo.ToPtr(entity.ID), nil
	}

	def, err := s.BillingEntityRepo.GetDefault(ctx)
	if err != nil {
		return nil, err
	}
	return lo.ToPtr(def.ID), nil
}

// EntityInEnvironment returns the entity, or a validation error when it is not in this environment.
func (s *billingEntityService) EntityInEnvironment(ctx context.Context, id string) (*billingentity.BillingEntity, error) {
	entity, err := s.BillingEntityRepo.Get(ctx, id)
	if ierr.IsNotFound(err) {
		return nil, ierr.NewErrorf("billing entity %s not found", id).
			WithHintf("Billing entity %s was not found in this environment", id).
			WithReportableDetails(map[string]any{"billing_entity_id": id}).
			Mark(ierr.ErrValidation)
	}
	if err != nil {
		return nil, err
	}
	return entity, nil
}

func (s *billingEntityService) ResolveConnectionOwner(ctx context.Context, mode types.BillingEntityMode, provider types.SecretProvider, billingEntityID *string, hasClientConnectionID bool) (*string, error) {
	if connection.IsStorageProvider(provider) {
		if lo.FromPtr(billingEntityID) != "" {
			return nil, errStorageHasNoEntity(provider)
		}
		return nil, nil
	}
	owner, err := s.ResolveBillingEntityID(ctx, mode, billingEntityID)
	if err != nil || hasClientConnectionID || lo.FromPtr(billingEntityID) == "" {
		return owner, err
	}
	def, err := s.ResolveBillingEntityID(ctx, mode, nil)
	if err != nil {
		return nil, err
	}
	if *owner != *def {
		return nil, ierr.NewError("id is required for a non-default billing entity").
			WithHint("Send the connection id (conn_ followed by a ULID) used in its webhook URL; a connection without one belongs to the default billing entity").
			WithReportableDetails(map[string]any{"billing_entity_id": *owner}).
			Mark(ierr.ErrValidation)
	}
	return owner, nil
}

func (s *billingEntityService) EffectiveEntity(ctx context.Context, cust *customer.Customer) (*billingentity.BillingEntity, error) {
	if cust == nil {
		return nil, nil
	}
	if cust.BillingEntityID != nil {
		return s.BillingEntityRepo.Get(ctx, *cust.BillingEntityID)
	}

	mode, err := s.mode(ctx)
	if err != nil {
		return nil, err
	}
	if mode == types.BillingEntityModeOff {
		return nil, nil
	}

	def, err := s.BillingEntityRepo.GetDefault(ctx)
	if err != nil {
		if ierr.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return def, nil
}

func (s *billingEntityService) ScopeToCustomer(ctx context.Context, customerID string) (context.Context, error) {
	if mode, err := s.mode(ctx); err != nil || mode == types.BillingEntityModeOff {
		return ctx, err
	}
	cust, err := s.CustomerRepo.Get(ctx, customerID)
	if err != nil {
		return ctx, err
	}
	entity, err := s.EffectiveEntity(ctx, cust)
	if err != nil || entity == nil {
		return ctx, err
	}
	return types.SetBillingEntityID(ctx, entity.ID), nil
}

func (s *billingEntityService) ScopeToInvoice(ctx context.Context, invoiceID string) (context.Context, error) {
	if mode, err := s.mode(ctx); err != nil || mode == types.BillingEntityModeOff {
		return ctx, err
	}
	inv, err := s.InvoiceRepo.Get(ctx, invoiceID)
	if err != nil {
		return ctx, err
	}
	if id := lo.FromPtr(inv.BillingEntityID); id != "" {
		return types.SetBillingEntityID(ctx, id), nil
	}
	return s.ScopeToCustomer(ctx, inv.CustomerID)
}

func (s *billingEntityService) ScopeToSubscription(ctx context.Context, subscriptionID string) (context.Context, error) {
	if mode, err := s.mode(ctx); err != nil || mode == types.BillingEntityModeOff {
		return ctx, err
	}
	sub, err := s.SubRepo.Get(ctx, subscriptionID)
	if err != nil {
		return ctx, err
	}
	return s.ScopeToCustomer(ctx, sub.CustomerID)
}

func (s *billingEntityService) ScopeToDefault(ctx context.Context) (context.Context, error) {
	if mode, err := s.mode(ctx); err != nil || mode == types.BillingEntityModeOff {
		return ctx, err
	}
	def, err := s.BillingEntityRepo.GetDefault(ctx)
	if err != nil {
		if ierr.IsNotFound(err) {
			return ctx, nil
		}
		return ctx, err
	}
	return types.SetBillingEntityID(ctx, def.ID), nil
}

func (s *billingEntityService) ScopeToConnection(ctx context.Context, connectionID string, provider types.SecretProvider) (context.Context, error) {
	conn, err := s.ConnectionRepo.Get(ctx, connectionID)
	if err != nil {
		return ctx, err
	}
	if conn.ProviderType != provider {
		return ctx, ierr.NewError("connection not found").
			WithHintf("Connection %s is not a %s connection", connectionID, provider).
			WithReportableDetails(map[string]any{"connection_id": connectionID}).
			Mark(ierr.ErrNotFound)
	}
	return connection.WithOwner(ctx, conn), nil
}

func (s *billingEntityService) ScopeToPayment(ctx context.Context, p *payment.Payment) (context.Context, error) {
	connectionID := lo.FromPtr(p.ConnectionID)
	if connectionID == "" {
		if mode, err := s.mode(ctx); err != nil || mode == types.BillingEntityModeOff {
			return ctx, err
		}
		customerID, err := s.PaymentRepo.GetLinkedCustomerID(ctx, p.ID)
		if err != nil || customerID == "" {
			return ctx, err
		}
		return s.ScopeToCustomer(ctx, customerID)
	}

	conn, err := s.ConnectionRepo.Get(ctx, connectionID)
	if err != nil {
		if ierr.IsNotFound(err) {
			return ctx, ierr.NewError("payment connection was removed").
				WithHintf("The connection %s that took this payment was removed", connectionID).
				WithReportableDetails(map[string]any{"payment_id": p.ID, "connection_id": connectionID}).
				Mark(ierr.ErrValidation)
		}
		return ctx, err
	}
	return connection.WithOwner(ctx, conn), nil
}

func (s *billingEntityService) RequireProviderConnected(ctx context.Context, provider types.SecretProvider) error {
	return requireProviderConnected(ctx, s.ServiceParams, provider)
}

func (s *billingEntityService) ValidateFilter(ctx context.Context, billingEntityID string) error {
	if billingEntityID == "" {
		return nil
	}
	if err := s.RequireEnabled(ctx); err != nil {
		return err
	}
	_, err := s.EntityInEnvironment(ctx, billingEntityID)
	return err
}

func (s *billingEntityService) Create(ctx context.Context, req dto.CreateBillingEntityRequest) (*dto.BillingEntityResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if err := s.RequireEnabled(ctx); err != nil {
		return nil, err
	}

	entity := req.ToBillingEntity(ctx)
	if err := s.BillingEntityRepo.Create(ctx, entity); err != nil {
		return nil, err
	}
	return &dto.BillingEntityResponse{BillingEntity: entity}, nil
}

func (s *billingEntityService) Get(ctx context.Context, id string) (*dto.BillingEntityResponse, error) {
	if err := s.RequireEnabled(ctx); err != nil {
		return nil, err
	}
	entity, err := s.BillingEntityRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return &dto.BillingEntityResponse{BillingEntity: entity}, nil
}

func (s *billingEntityService) List(ctx context.Context, filter *types.BillingEntityFilter) (*dto.ListBillingEntitiesResponse, error) {
	if filter == nil {
		filter = types.NewBillingEntityFilter()
	}
	if err := filter.Validate(); err != nil {
		return nil, err
	}
	if err := s.RequireEnabled(ctx); err != nil {
		return nil, err
	}

	entities, err := s.BillingEntityRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	total, err := s.BillingEntityRepo.Count(ctx, filter)
	if err != nil {
		return nil, err
	}

	items := lo.Map(entities, func(e *billingentity.BillingEntity, _ int) *dto.BillingEntityResponse {
		return &dto.BillingEntityResponse{BillingEntity: e}
	})
	resp := types.NewListResponse(items, total, filter.GetLimit(), filter.GetOffset())
	return &resp, nil
}

func (s *billingEntityService) Update(ctx context.Context, id string, req dto.UpdateBillingEntityRequest) (*dto.BillingEntityResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if err := s.RequireEnabled(ctx); err != nil {
		return nil, err
	}

	existing, err := s.BillingEntityRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	builder := billingentity.NewBillingEntityBuilder(existing)
	if req.Name != nil {
		builder.WithName(*req.Name)
	}
	if req.InvoiceNumberPrefix != nil {
		builder.WithInvoiceNumberPrefix(*req.InvoiceNumberPrefix)
	}
	if req.BillingDetails != nil {
		builder.WithBillingDetails(*req.BillingDetails)
	}
	if req.Metadata != nil {
		builder.WithMetadata(req.Metadata)
	}

	updated := builder.Build()
	if err := s.BillingEntityRepo.Update(ctx, updated); err != nil {
		return nil, err
	}
	return &dto.BillingEntityResponse{BillingEntity: updated}, nil
}

func (s *billingEntityService) GetBranding(ctx context.Context, id string) (*dto.BrandingResponse, error) {
	if err := s.requireEnabled(ctx); err != nil {
		return nil, err
	}
	entity, err := s.BillingEntityRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.brandingResponse(entity), nil
}

func (s *billingEntityService) UploadBrandingAsset(ctx context.Context, id string, req dto.UploadBrandingAssetRequest) (*dto.BrandingResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if err := s.requireEnabled(ctx); err != nil {
		return nil, err
	}
	existing, err := s.BillingEntityRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	img, err := processBrandingImage(req.Data, req.Asset)
	if err != nil {
		return nil, err
	}
	key, err := NewPublicAssetService(s.ServiceParams).StoreImage(ctx, existing.EnvironmentID, img)
	if err != nil {
		return nil, err
	}
	return s.saveBrandingKey(ctx, existing, req.Asset, &key)
}

func (s *billingEntityService) RemoveBrandingAsset(ctx context.Context, id string, asset types.BrandingAsset) (*dto.BrandingResponse, error) {
	if err := asset.Validate(); err != nil {
		return nil, err
	}
	if err := s.requireEnabled(ctx); err != nil {
		return nil, err
	}
	existing, err := s.BillingEntityRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.saveBrandingKey(ctx, existing, asset, nil)
}

// saveBrandingKey sets one image key in the entity's branding override. The lock and the read inside
// the transaction keep a concurrent write of the other asset from being lost.
func (s *billingEntityService) saveBrandingKey(ctx context.Context, existing *billingentity.BillingEntity, asset types.BrandingAsset, key *string) (*dto.BrandingResponse, error) {
	var updated *billingentity.BillingEntity
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := s.DB.LockWithWait(txCtx, postgres.LockRequest{Key: "billing_entity_settings:" + existing.TenantID + ":" + existing.ID}); err != nil {
			return err
		}
		current, err := s.BillingEntityRepo.Get(txCtx, existing.ID)
		if err != nil {
			return err
		}

		branding := entityBranding(current)
		if asset == types.BrandingAssetLogo {
			branding.LogoKey = key
		} else {
			branding.IconKey = key
		}
		settings := types.SettingsOverride{}
		if current.Settings != nil {
			settings = *current.Settings
		}
		settings.BrandingConfig = nil
		if branding.LogoKey != nil || branding.IconKey != nil {
			settings.BrandingConfig = &branding
		}
		var stored *types.SettingsOverride
		if settings.BrandingConfig != nil || settings.SubscriptionConfig != nil {
			stored = &settings
		}

		if err := s.BillingEntityRepo.UpdateSettings(txCtx, current.ID, stored); err != nil {
			return err
		}
		current.Settings = stored
		updated = current
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.brandingResponse(updated), nil
}

func (s *billingEntityService) brandingResponse(e *billingentity.BillingEntity) *dto.BrandingResponse {
	own := entityBranding(e)
	return &dto.BrandingResponse{
		LogoURL: publicAssetURL(s.Config, own.LogoKey),
		IconURL: publicAssetURL(s.Config, own.IconKey),
	}
}

// providerConnected reports whether the billing entity in ctx has a connection for the provider; without one in ctx it is true.
func providerConnected(ctx context.Context, params ServiceParams, provider types.SecretProvider) (bool, error) {
	if types.GetBillingEntityID(ctx) == "" {
		return true, nil
	}
	if _, err := params.ConnectionRepo.GetByProvider(ctx, provider); err != nil {
		if ierr.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// requireProviderConnected rejects a request for a provider the billing entity in ctx has no connection for.
func requireProviderConnected(ctx context.Context, params ServiceParams, provider types.SecretProvider) error {
	connected, err := providerConnected(ctx, params, provider)
	if err != nil {
		return err
	}
	if !connected {
		return ierr.NewError("provider not connected").
			WithHintf("%s is not connected for this customer's billing entity", provider).
			WithReportableDetails(map[string]any{
				"provider":          provider,
				"billing_entity_id": types.GetBillingEntityID(ctx),
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// requireSameBillingEntity rejects combining customers of different billing entities on one invoice.
func requireSameBillingEntity(ctx context.Context, params ServiceParams, customerID, otherCustomerID string) error {
	if customerID == otherCustomerID {
		return nil
	}
	beService := NewBillingEntityService(params)
	mode, err := beService.Status(ctx)
	if err != nil {
		return err
	}
	if mode == types.BillingEntityModeOff {
		return nil
	}
	entityIDOf := func(id string) (string, error) {
		cust, err := params.CustomerRepo.Get(ctx, id)
		if err != nil {
			return "", err
		}
		entity, err := beService.EffectiveEntity(ctx, cust)
		if err != nil || entity == nil {
			return "", err
		}
		return entity.ID, nil
	}
	entityID, err := entityIDOf(customerID)
	if err != nil {
		return err
	}
	otherEntityID, err := entityIDOf(otherCustomerID)
	if err != nil {
		return err
	}
	if entityID != otherEntityID {
		return ierr.NewError("customers belong to different billing entities").
			WithHint("Customers of different billing entities cannot be invoiced together").
			WithReportableDetails(map[string]any{"customer_id": customerID, "other_customer_id": otherCustomerID}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// selectBrandingKeys uses the entity's own pair when it has any asset, else the environment's.
func selectBrandingKeys(entity *billingentity.BillingEntity, env *types.BrandingConfig) (logoKey, iconKey *string) {
	if own := entityBranding(entity); own.LogoKey != nil || own.IconKey != nil {
		return own.LogoKey, own.IconKey
	}
	if env == nil {
		return nil, nil
	}
	return env.LogoKey, env.IconKey
}

// entityBranding is the entity's own branding override, empty when it has none.
func entityBranding(entity *billingentity.BillingEntity) types.BrandingConfig {
	if entity == nil || entity.Settings == nil || entity.Settings.BrandingConfig == nil {
		return types.BrandingConfig{}
	}
	return *entity.Settings.BrandingConfig
}
