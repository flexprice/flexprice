package chargebee

import (
	"context"
	"testing"

	"github.com/chargebee/chargebee-go/v3"
	"github.com/chargebee/chargebee-go/v3/models/itemprice"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/entityintegrationmapping"
	"github.com/flexprice/flexprice/internal/domain/plan"
	"github.com/flexprice/flexprice/internal/domain/price"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// connClient resolves the Chargebee connection; every other client call is unset.
type connClient struct{ ChargebeeClient }

func (connClient) GetConnection(_ context.Context) (*connection.Connection, error) {
	return &connection.Connection{ID: "conn_test", ProviderType: types.SecretProviderChargebee}, nil
}

type fakeItemFamilyService struct{}

func (f *fakeItemFamilyService) CreateItemFamily(_ context.Context, _ *ItemFamilyCreateRequest) (*ItemFamilyResponse, error) {
	return nil, nil
}

func (f *fakeItemFamilyService) ListItemFamilies(_ context.Context) ([]*ItemFamilyResponse, error) {
	return []*ItemFamilyResponse{{ID: "family_latest", Name: "Latest Family"}}, nil
}

func (f *fakeItemFamilyService) GetLatestItemFamily(_ context.Context) (*ItemFamilyResponse, error) {
	return &ItemFamilyResponse{ID: "family_latest", Name: "Latest Family"}, nil
}

type fakeItemService struct {
	created []*ItemCreateRequest
}

func (f *fakeItemService) CreateItem(_ context.Context, req *ItemCreateRequest) (*ItemResponse, error) {
	f.created = append(f.created, req)
	return &ItemResponse{ID: req.ID, Name: req.Name, ItemFamilyID: req.ItemFamilyID}, nil
}

func (f *fakeItemService) RetrieveItem(_ context.Context, itemID string) (*ItemResponse, error) {
	return &ItemResponse{ID: itemID}, nil
}

type fakeItemPriceService struct {
	created  []*ItemPriceCreateRequest
	existing map[string]*ItemPriceResponse
}

func (f *fakeItemPriceService) CreateItemPrice(_ context.Context, req *ItemPriceCreateRequest) (*ItemPriceResponse, error) {
	f.created = append(f.created, req)
	return &ItemPriceResponse{
		ID:           req.ID,
		ItemID:       req.ItemID,
		PricingModel: req.PricingModel,
		Price:        req.Price,
		CurrencyCode: req.CurrencyCode,
	}, nil
}

func (f *fakeItemPriceService) RetrieveItemPrice(_ context.Context, itemPriceID string) (*ItemPriceResponse, error) {
	if itemPrice, ok := f.existing[itemPriceID]; ok {
		return itemPrice, nil
	}
	return nil, ierr.NewError("item price not found").Mark(ierr.ErrNotFound)
}

func TestSyncPlanToChargebee_SyncsThreePricesAndCreatesMappings(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	ctx = context.WithValue(ctx, types.CtxTenantID, "tenant_test")
	ctx = context.WithValue(ctx, types.CtxEnvironmentID, "env_test")
	ctx = context.WithValue(ctx, types.CtxUserID, "user_test")

	log := mustTestLogger(t)
	mappingRepo := newMemMappingRepo()
	itemSvc := &fakeItemService{}
	itemPriceSvc := &fakeItemPriceService{}

	svc := &PlanSyncService{
		PlanSyncServiceParams: PlanSyncServiceParams{
			Client:                       connClient{},
			EntityIntegrationMappingRepo: mappingRepo,
			MeterRepo:                    nil,
			FeatureRepo:                  nil,
			Logger:                       log,
		},
		itemFamilyService: &fakeItemFamilyService{},
		itemService:       itemSvc,
		itemPriceService:  itemPriceSvc,
	}

	p := &plan.Plan{
		ID:          "plan_pro",
		Name:        "Pro",
		Description: "Pro plan",
	}

	upTo100 := uint64(100)
	prices := []*price.Price{
		{
			ID:            "price_flat",
			Currency:      "USD",
			BillingModel:  types.BILLING_MODEL_FLAT_FEE,
			Amount:        decimal.NewFromInt(10),
			EnvironmentID: "env_test",
			BaseModel:     types.GetDefaultBaseModel(ctx),
		},
		{
			ID:           "price_package",
			Currency:     "USD",
			BillingModel: types.BILLING_MODEL_PACKAGE,
			Amount:       decimal.NewFromInt(20),
			TransformQuantity: price.JSONBTransformQuantity{
				DivideBy: 5,
				Round:    types.ROUND_UP,
			},
			EnvironmentID: "env_test",
			BaseModel:     types.GetDefaultBaseModel(ctx),
		},
		{
			ID:           "price_tiered",
			Currency:     "USD",
			BillingModel: types.BILLING_MODEL_TIERED,
			TierMode:     types.BILLING_TIER_SLAB,
			Tiers: price.JSONBTiers{
				{UpTo: &upTo100, UnitAmount: decimal.NewFromFloat(0.10)},
				{UpTo: nil, UnitAmount: decimal.NewFromFloat(0.05)},
			},
			EnvironmentID: "env_test",
			BaseModel:     types.GetDefaultBaseModel(ctx),
		},
	}

	err := svc.SyncPlanToChargebee(ctx, p, prices)
	require.NoError(t, err)

	require.Len(t, itemSvc.created, 3)
	require.Len(t, itemPriceSvc.created, 3)

	byID := map[string]*ItemPriceCreateRequest{}
	for _, req := range itemPriceSvc.created {
		byID[req.ID] = req
	}

	require.Contains(t, byID, "price_flat")
	require.Equal(t, "flat_fee", byID["price_flat"].PricingModel)
	require.Equal(t, "USD", byID["price_flat"].CurrencyCode)
	require.Equal(t, int64(1000), byID["price_flat"].Price)

	require.Contains(t, byID, "price_package")
	require.Equal(t, "package", byID["price_package"].PricingModel)
	require.NotNil(t, byID["price_package"].Period)
	require.Equal(t, 5, *byID["price_package"].Period)

	require.Contains(t, byID, "price_tiered")
	require.Equal(t, "tiered", byID["price_tiered"].PricingModel)
	require.Len(t, byID["price_tiered"].Tiers, 2)
	require.Equal(t, int64(1), byID["price_tiered"].Tiers[0].StartingUnit)
	require.Equal(t, int64(100), *byID["price_tiered"].Tiers[0].EndingUnit)
	require.Equal(t, int64(101), byID["price_tiered"].Tiers[1].StartingUnit)
	require.Nil(t, byID["price_tiered"].Tiers[1].EndingUnit)

	mappings := mappingRepo.listByProvider(string(types.SecretProviderChargebee))
	require.Len(t, mappings, 3)

	for _, m := range mappings {
		require.Equal(t, types.IntegrationEntityTypeItemPrice, m.EntityType)
		require.NotEmpty(t, m.ProviderEntityID)
		require.Equal(t, "tenant_test", m.TenantID)
		require.Equal(t, "env_test", m.EnvironmentID)
		require.Equal(t, string(types.SecretProviderChargebee), m.ProviderType)
		require.NotEmpty(t, m.Metadata["chargebee_charge_item_id"])
	}
}

func TestSyncPlanToChargebee_ContinuesWhenOneItemPriceFails(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	ctx = context.WithValue(ctx, types.CtxTenantID, "tenant_test")
	ctx = context.WithValue(ctx, types.CtxEnvironmentID, "env_test")
	ctx = context.WithValue(ctx, types.CtxUserID, "user_test")

	log := mustTestLogger(t)
	mappingRepo := newMemMappingRepo()
	itemSvc := &fakeItemService{}
	itemPriceSvc := &fakeItemPriceServiceWithFailure{failPriceID: "price_fail"}

	svc := &PlanSyncService{
		PlanSyncServiceParams: PlanSyncServiceParams{
			Client:                       connClient{},
			EntityIntegrationMappingRepo: mappingRepo,
			MeterRepo:                    nil,
			FeatureRepo:                  nil,
			Logger:                       log,
		},
		itemFamilyService: &fakeItemFamilyService{},
		itemService:       itemSvc,
		itemPriceService:  itemPriceSvc,
	}

	p := &plan.Plan{ID: "plan_pro", Name: "Pro"}
	prices := []*price.Price{
		{ID: "price_ok_1", Currency: "USD", BillingModel: types.BILLING_MODEL_FLAT_FEE, Amount: decimal.NewFromInt(10), EnvironmentID: "env_test", BaseModel: types.GetDefaultBaseModel(ctx)},
		{ID: "price_fail", Currency: "USD", BillingModel: types.BILLING_MODEL_FLAT_FEE, Amount: decimal.NewFromInt(20), EnvironmentID: "env_test", BaseModel: types.GetDefaultBaseModel(ctx)},
		{ID: "price_ok_2", Currency: "USD", BillingModel: types.BILLING_MODEL_FLAT_FEE, Amount: decimal.NewFromInt(30), EnvironmentID: "env_test", BaseModel: types.GetDefaultBaseModel(ctx)},
	}

	err := svc.SyncPlanToChargebee(ctx, p, prices)
	require.NoError(t, err)
	require.Len(t, itemSvc.created, 3)
	require.Len(t, itemPriceSvc.created, 3)

	mappings := mappingRepo.listByProvider(string(types.SecretProviderChargebee))
	require.Len(t, mappings, 2)

	seen := map[string]bool{}
	for _, m := range mappings {
		seen[m.EntityID] = true
	}
	require.True(t, seen["price_ok_1"])
	require.True(t, seen["price_ok_2"])
	require.False(t, seen["price_fail"])
}

func TestSyncPlanToChargebee_ReusesExistingItemPrice(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	ctx = context.WithValue(ctx, types.CtxTenantID, "tenant_test")
	ctx = context.WithValue(ctx, types.CtxEnvironmentID, "env_test")
	ctx = context.WithValue(ctx, types.CtxUserID, "user_test")

	mappingRepo := newMemMappingRepo()
	itemSvc := &fakeItemService{}
	itemPriceSvc := &fakeItemPriceService{existing: map[string]*ItemPriceResponse{
		"price_existing": {ID: "price_existing", ItemID: "charge_existing", CurrencyCode: "USD"},
	}}

	svc := &PlanSyncService{
		PlanSyncServiceParams: PlanSyncServiceParams{
			Client:                       connClient{},
			EntityIntegrationMappingRepo: mappingRepo,
			Logger:                       mustTestLogger(t),
		},
		itemFamilyService: &fakeItemFamilyService{},
		itemService:       itemSvc,
		itemPriceService:  itemPriceSvc,
	}

	p := &plan.Plan{ID: "plan_pro", Name: "Pro"}
	prices := []*price.Price{
		{ID: "price_existing", Currency: "USD", BillingModel: types.BILLING_MODEL_FLAT_FEE, Amount: decimal.NewFromInt(10), EnvironmentID: "env_test", BaseModel: types.GetDefaultBaseModel(ctx)},
		{ID: "price_new", Currency: "USD", BillingModel: types.BILLING_MODEL_FLAT_FEE, Amount: decimal.NewFromInt(20), EnvironmentID: "env_test", BaseModel: types.GetDefaultBaseModel(ctx)},
	}

	require.NoError(t, svc.SyncPlanToChargebee(ctx, p, prices))

	// Only the new price gets an item and an item price; the existing one is mapped as it is.
	require.Len(t, itemSvc.created, 1)
	require.Len(t, itemPriceSvc.created, 1)
	require.Equal(t, "price_new", itemPriceSvc.created[0].ID)

	byPrice := map[string]*entityintegrationmapping.EntityIntegrationMapping{}
	for _, m := range mappingRepo.listByProvider(string(types.SecretProviderChargebee)) {
		byPrice[m.EntityID] = m
	}
	require.Len(t, byPrice, 2)
	require.Equal(t, "price_existing", byPrice["price_existing"].ProviderEntityID)
	require.Equal(t, "charge_existing", byPrice["price_existing"].Metadata["chargebee_charge_item_id"])
	require.Equal(t, itemSvc.created[0].ID, byPrice["price_new"].Metadata["chargebee_charge_item_id"])
}

type fakeItemPriceServiceWithFailure struct {
	created     []*ItemPriceCreateRequest
	failPriceID string
}

func (f *fakeItemPriceServiceWithFailure) CreateItemPrice(_ context.Context, req *ItemPriceCreateRequest) (*ItemPriceResponse, error) {
	f.created = append(f.created, req)
	if req.ID == f.failPriceID {
		return nil, context.DeadlineExceeded
	}
	return &ItemPriceResponse{ID: req.ID, ItemID: req.ItemID, CurrencyCode: req.CurrencyCode}, nil
}

func (f *fakeItemPriceServiceWithFailure) RetrieveItemPrice(_ context.Context, _ string) (*ItemPriceResponse, error) {
	return nil, ierr.NewError("item price not found").Mark(ierr.ErrNotFound)
}

var _ ChargebeeItemFamilyService = (*fakeItemFamilyService)(nil)
var _ ChargebeeItemService = (*fakeItemService)(nil)
var _ ChargebeeItemPriceService = (*fakeItemPriceService)(nil)
var _ ChargebeeItemPriceService = (*fakeItemPriceServiceWithFailure)(nil)
var _ entityintegrationmapping.Repository = (*memMappingRepo)(nil)

type memMappingRepo struct {
	byID map[string]*entityintegrationmapping.EntityIntegrationMapping
}

func newMemMappingRepo() *memMappingRepo {
	return &memMappingRepo{byID: map[string]*entityintegrationmapping.EntityIntegrationMapping{}}
}

func (m *memMappingRepo) Create(_ context.Context, mapping *entityintegrationmapping.EntityIntegrationMapping) error {
	m.byID[mapping.ID] = mapping
	return nil
}

func (m *memMappingRepo) Get(_ context.Context, id string) (*entityintegrationmapping.EntityIntegrationMapping, error) {
	return m.byID[id], nil
}

func (m *memMappingRepo) List(_ context.Context, _ *types.EntityIntegrationMappingFilter) ([]*entityintegrationmapping.EntityIntegrationMapping, error) {
	out := make([]*entityintegrationmapping.EntityIntegrationMapping, 0, len(m.byID))
	for _, v := range m.byID {
		out = append(out, v)
	}
	return out, nil
}

func (m *memMappingRepo) Count(_ context.Context, _ *types.EntityIntegrationMappingFilter) (int, error) {
	return len(m.byID), nil
}

func (m *memMappingRepo) Update(_ context.Context, mapping *entityintegrationmapping.EntityIntegrationMapping) error {
	m.byID[mapping.ID] = mapping
	return nil
}

func (m *memMappingRepo) Delete(_ context.Context, mapping *entityintegrationmapping.EntityIntegrationMapping) error {
	delete(m.byID, mapping.ID)
	return nil
}

func (m *memMappingRepo) listByProvider(provider string) []*entityintegrationmapping.EntityIntegrationMapping {
	out := make([]*entityintegrationmapping.EntityIntegrationMapping, 0)
	for _, v := range m.byID {
		if v.ProviderType == provider {
			out = append(out, v)
		}
	}
	return out
}

func mustTestLogger(t *testing.T) *logger.Logger {
	t.Helper()
	cfg := &config.Configuration{
		Logging: config.LoggingConfig{Level: types.LogLevelInfo},
	}
	log, err := logger.NewLogger(cfg)
	require.NoError(t, err)
	return log
}

// duplicateItemPriceClient refuses every create as a duplicate and serves the existing item price on retrieve.
type duplicateItemPriceClient struct {
	ChargebeeClient
	retrieved []string
}

func (c *duplicateItemPriceClient) CreateItemPrice(_ context.Context, params *itemprice.CreateRequestParams) (*chargebee.Result, error) {
	return nil, requestError(&chargebee.Error{
		HTTPStatusCode: 400,
		APIErrorCode:   "duplicate_entry",
		Msg:            "name resource with identifier " + params.Id + " already exists.",
	}, "failed to create item price in Chargebee", "Failed to create item price in Chargebee")
}

func (c *duplicateItemPriceClient) RetrieveItemPrice(_ context.Context, itemPriceID string) (*chargebee.Result, error) {
	c.retrieved = append(c.retrieved, itemPriceID)
	return &chargebee.Result{ItemPrice: &itemprice.ItemPrice{
		Id:           itemPriceID,
		ItemId:       "item_existing",
		PricingModel: "flat_fee",
		Price:        1999,
		CurrencyCode: "USD",
	}}, nil
}

func TestCreateItemPrice_AdoptsExistingItemPrice(t *testing.T) {
	t.Parallel()

	client := &duplicateItemPriceClient{}
	svc := &ItemPriceService{ItemPriceServiceParams: ItemPriceServiceParams{Client: client, Logger: mustTestLogger(t)}}

	got, err := svc.CreateItemPrice(context.Background(), &ItemPriceCreateRequest{
		ID:           "price_existing",
		ItemID:       "item_existing",
		PricingModel: "flat_fee",
		Price:        1999,
		CurrencyCode: "USD",
	})
	require.NoError(t, err)
	require.Equal(t, "price_existing", got.ID)
	require.Equal(t, "item_existing", got.ItemID)
	require.Equal(t, []string{"price_existing"}, client.retrieved)
}
