package service

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/suite"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/commitment"
	"github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/domain/creditnote"
	"github.com/flexprice/flexprice/internal/domain/feature"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	"github.com/flexprice/flexprice/internal/domain/plan"
	"github.com/flexprice/flexprice/internal/domain/pob"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	journalsvc "github.com/flexprice/flexprice/internal/ee/service/journal"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	productRepo "github.com/flexprice/flexprice/internal/repository/product"
	"github.com/flexprice/flexprice/internal/temporal/models"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
)

type ProductServiceSuite struct {
	suite.Suite
	ctx            context.Context
	productService ProductService
	journals       *testutil.InMemoryJournalStore
	priceService   *priceService
	priceRepo      *testutil.InMemoryPriceStore
	featureRepo    *testutil.InMemoryFeatureStore
	commitmentRepo *testutil.InMemoryCommitmentStore
	contractRepo   *testutil.InMemoryContractStore
	pobRepo        *testutil.InMemoryPOBStore
	params         ServiceParams
	lineItems      *testutil.InMemorySubscriptionLineItemStore
	temporal       *productMoveTemporal
}

type productMoveTemporal struct {
	temporalservice.TemporalService
	started []models.ProductMoveWorkflowInput
	err     error
}

type productMoveRun struct {
	models.WorkflowRun
	id string
}

func (r productMoveRun) GetID() string { return r.id }

func (t *productMoveTemporal) ExecuteWorkflow(_ context.Context, _ types.TemporalWorkflowType, params interface{}) (models.WorkflowRun, error) {
	if t.err != nil {
		return nil, t.err
	}
	move := params.(models.ProductMoveWorkflowInput)
	t.started = append(t.started, move)
	return productMoveRun{id: "wf_1"}, nil
}

// staleFeatureRepo answers ListByIDs from a server's cache and List from a read replica, both behind the last change.
type staleFeatureRepo struct {
	feature.Repository
	stale *feature.Feature
}

func (r staleFeatureRepo) ListByIDs(context.Context, []string) ([]*feature.Feature, error) {
	return []*feature.Feature{r.stale}, nil
}

func (r staleFeatureRepo) List(ctx context.Context, filter *types.FeatureFilter) ([]*feature.Feature, error) {
	if types.ShouldForceWriter(ctx) {
		return r.Repository.List(ctx, filter)
	}
	return []*feature.Feature{r.stale}, nil
}

func TestProductService(t *testing.T) {
	suite.Run(t, new(ProductServiceSuite))
}

func (s *ProductServiceSuite) SetupTest() {
	s.ctx = testutil.SetupContext()
	s.contractRepo = testutil.NewInMemoryContractStore()
	s.pobRepo = testutil.NewInMemoryPOBStore(s.contractRepo)
	s.priceRepo = testutil.NewInMemoryPriceStore()
	s.priceRepo.Contracts = s.contractRepo
	s.commitmentRepo = testutil.NewInMemoryCommitmentStore()
	s.commitmentRepo.Contracts = s.contractRepo
	s.featureRepo = testutil.NewInMemoryFeatureStore()
	s.lineItems = testutil.NewInMemorySubscriptionLineItemStore()
	s.contractRepo.LineItems = s.lineItems
	invoiceLines := testutil.NewInMemoryInvoiceLineItemStore()
	invoices := testutil.NewInMemoryInvoiceStore()
	invoices.SetLineItemStore(invoiceLines)
	subscriptions := testutil.NewInMemorySubscriptionStore()
	subscriptions.SetLineItemStore(s.lineItems)
	s.lineItems.SetPlanPricing(s.priceRepo, subscriptions)
	s.temporal = &productMoveTemporal{}
	productTemporalService = func() temporalservice.TemporalService { return s.temporal }
	log := logger.NewNoopLogger()
	s.journals = testutil.NewInMemoryJournalStore(testutil.NewInMemoryAccountingPeriodStore())
	s.params = ServiceParams{
		InvoiceRepo:              invoices,
		InvoiceLineItemRepo:      invoiceLines,
		CreditNoteRepo:           testutil.NewInMemoryCreditNoteStore(),
		JournalService:           journalsvc.NewJournalService(s.journals, nil),
		ProductRepo:              testutil.NewInMemoryProductStore(),
		PriceRepo:                s.priceRepo,
		FeatureRepo:              s.featureRepo,
		CommitmentRepo:           s.commitmentRepo,
		ContractRepo:             s.contractRepo,
		PlanRepo:                 testutil.NewInMemoryPlanStore(),
		AddonRepo:                testutil.NewInMemoryAddonStore(),
		MeterRepo:                testutil.NewInMemoryMeterStore(),
		SubRepo:                  subscriptions,
		CustomerRepo:             testutil.NewInMemoryCustomerStore(),
		SubscriptionLineItemRepo: s.lineItems,
		SettingsRepo:             testutil.NewInMemorySettingsStore(),
		Logger:                   log,
		DB:                       testutil.NewMockPostgresClient(log),
	}
	s.productService = NewProductService(s.params)
	s.priceService = NewPriceService(s.params).(*priceService)
}

func (s *ProductServiceSuite) TearDownTest() {
	productTemporalService = temporalservice.GetGlobalTemporalService
}

func (s *ProductServiceSuite) createProduct(lookupKey string) *dto.ProductResponse {
	p, err := s.productService.CreateProduct(s.ctx, dto.CreateProductRequest{Name: "API calls", LookupKey: lookupKey})
	s.Require().NoError(err)
	return p
}

func (s *ProductServiceSuite) createPrice(productID string) *price.Price {
	p := &price.Price{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
		Amount:        decimal.NewFromInt(10),
		Currency:      "usd",
		Type:          types.PRICE_TYPE_FIXED,
		BillingModel:  types.BILLING_MODEL_FLAT_FEE,
		PriceUnitType: types.PRICE_UNIT_TYPE_FIAT,
		ProductID:     productID,
		BaseModel:     types.GetDefaultBaseModel(s.ctx),
	}
	s.Require().NoError(s.priceRepo.Create(s.ctx, p))
	return p
}

// seedPrice stores a price of the product; opts change what kind of price it is.
func (s *ProductServiceSuite) seedPrice(productID string, opts ...func(*price.Price)) *price.Price {
	p := &price.Price{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
		Amount:        decimal.NewFromInt(10),
		Currency:      "usd",
		Type:          types.PRICE_TYPE_FIXED,
		BillingModel:  types.BILLING_MODEL_FLAT_FEE,
		PriceUnitType: types.PRICE_UNIT_TYPE_FIAT,
		EntityType:    types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:      "plan_1",
		ProductID:     productID,
		BaseModel:     types.GetDefaultBaseModel(s.ctx),
	}
	for _, opt := range opts {
		opt(p)
	}
	s.Require().NoError(s.priceRepo.Create(s.ctx, p))
	return p
}

func onSubscription(subscriptionID, parentPriceID string) func(*price.Price) {
	return func(p *price.Price) {
		p.EntityType = types.PRICE_ENTITY_TYPE_SUBSCRIPTION
		p.EntityID = subscriptionID
		p.ParentPriceID = parentPriceID
	}
}

func (s *ProductServiceSuite) seedFeature(productID string, status types.Status) *feature.Feature {
	f := &feature.Feature{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_FEATURE),
		Name:          "feature",
		Type:          types.FeatureTypeBoolean,
		ProductID:     productID,
		EnvironmentID: types.GetEnvironmentID(s.ctx),
		BaseModel:     types.GetDefaultBaseModel(s.ctx),
	}
	f.Status = status
	s.Require().NoError(s.featureRepo.Create(s.ctx, f))
	return f
}

// seedCommitment stores an open-ended amount commitment, and its subscription when it is new.
func (s *ProductServiceSuite) seedCommitment(productID, subscriptionID string) *commitment.Commitment {
	if _, err := s.params.SubRepo.Get(s.ctx, subscriptionID); err != nil {
		s.Require().NoError(s.params.SubRepo.Create(s.ctx, &subscription.Subscription{
			ID:                 subscriptionID,
			CustomerID:         "cust_1",
			Currency:           "usd",
			SubscriptionStatus: types.SubscriptionStatusActive,
			EnvironmentID:      types.GetEnvironmentID(s.ctx),
			BaseModel:          types.GetDefaultBaseModel(s.ctx),
		}))
	}

	c := &commitment.Commitment{
		ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_COMMITMENT),
		SubscriptionID:   subscriptionID,
		CustomerID:       "cust_1",
		ProductID:        lo.EmptyableToPtr(productID),
		Type:             types.COMMITMENT_TYPE_AMOUNT,
		CommitmentStatus: types.CommitmentStatusActive,
		EnvironmentID:    types.GetEnvironmentID(s.ctx),
		BaseModel:        types.GetDefaultBaseModel(s.ctx),
	}
	_, err := s.commitmentRepo.Create(s.ctx, c)
	s.Require().NoError(err)
	return c
}

// seedContract stores a contract with one 100 performance obligation per product id given.
func (s *ProductServiceSuite) seedContract(status types.ContractStatus, productIDs ...string) *contract.Contract {
	c := contract.NewBuilder(nil).
		WithID(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CONTRACT)).
		WithContractStatus(status).
		WithContractValue(lo.ToPtr(decimal.NewFromInt(int64(100 * len(productIDs))))).
		WithStatus(types.StatusPublished).
		Build()
	s.Require().NoError(s.contractRepo.Create(s.ctx, c))
	for _, productID := range productIDs {
		s.Require().NoError(s.pobRepo.Create(s.ctx, pob.NewBuilder(nil).
			WithID(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PERFORMANCE_OBLIGATION)).
			WithContractID(c.ID()).
			WithProductID(productID).
			WithAllocatedAmount(decimal.NewFromInt(100)).
			WithStatus(types.StatusPublished).
			Build()))
	}
	return c
}

func (s *ProductServiceSuite) linkSubscription(c *contract.Contract, subscriptionID string) {
	s.Require().NoError(s.contractRepo.CreateAssociation(s.ctx, contract.NewAssociationBuilder(nil).
		WithID("assoc_"+subscriptionID).
		WithContractID(c.ID()).
		WithEntityType(types.RevRecEntityTypeSubscription).
		WithEntityID(subscriptionID).
		WithStatus(types.StatusPublished).
		Build()))
}

type groupedCountCalls struct {
	testutil.InMemoryPriceStore
	calls int
}

func (g *groupedCountCalls) CountBy(ctx context.Context, filter *types.PriceFilter, column string) (map[string]int, error) {
	g.calls++
	return g.InMemoryPriceStore.CountBy(ctx, filter, column)
}

func (g *groupedCountCalls) Count(ctx context.Context, filter *types.PriceFilter) (int, error) {
	g.calls++
	return g.InMemoryPriceStore.Count(ctx, filter)
}

func (s *ProductServiceSuite) TestReferenceCounts() {
	used, other, unused := s.createProduct("used"), s.createProduct("other"), s.createProduct("unused")

	s.seedFeature(used.ID, types.StatusPublished)
	s.seedFeature(used.ID, types.StatusArchived)
	s.seedFeature(other.ID, types.StatusPublished)

	planPrice := s.seedPrice(used.ID)
	s.seedPrice(used.ID, func(p *price.Price) { p.ParentPriceID = planPrice.ID })
	s.seedPrice(used.ID, onSubscription("subs_1", planPrice.ID))
	subscriptionOnly := s.seedPrice(used.ID, onSubscription("subs_1", ""))
	s.seedPrice(used.ID, onSubscription("subs_1", subscriptionOnly.ID))
	s.seedPrice(used.ID, func(p *price.Price) { p.EndDate = lo.ToPtr(time.Now().Add(-time.Hour)) })
	s.seedPrice("")
	s.seedPrice(used.ID, onCostsheet)

	s.seedCommitment(used.ID, "subs_1")
	s.seedCommitment("", "subs_1")

	s.linkSubscription(s.seedContract(types.ContractStatusActive, used.ID, used.ID), "subs_contract")
	s.seedPrice(used.ID, onSubscription("subs_contract", ""))
	s.seedContract(types.ContractStatusEnded, used.ID, other.ID)

	search := func(expand string) map[string]*dto.ProductReferenceCounts {
		filter := productRepo.NewFilter()
		if expand != "" {
			filter.Expand = lo.ToPtr(expand)
		}
		list, err := s.productService.GetProducts(s.ctx, filter)
		s.Require().NoError(err)
		s.Require().Len(list.Items, 3)
		return lo.SliceToMap(list.Items, func(p *dto.ProductResponse) (string, *dto.ProductReferenceCounts) {
			return p.ID, p.ReferenceCounts
		})
	}

	s.Run("absent without the expand", func() {
		for _, counts := range search("") {
			s.Nil(counts)
		}
	})

	s.Run("every product gets its counts, zeros included", func() {
		counts := search("reference_counts")
		// An archived feature, an override, an ended price and a second obligation of one contract
		// are not counted, nor is a price of the contract's subscription or of a cost sheet.
		s.Equal(&dto.ProductReferenceCounts{Contracts: 2, Features: 1, Prices: 4, Commitments: 1}, counts[used.ID])
		s.Equal(&dto.ProductReferenceCounts{Contracts: 1, Features: 1}, counts[other.ID])
		s.Equal(&dto.ProductReferenceCounts{}, counts[unused.ID])
	})

	s.Run("each count is the total of its search", func() {
		counts := search("reference_counts")
		for _, productID := range []string{used.ID, other.ID, unused.ID} {
			features, prices, commitments, contracts := productUsageFilters([]string{productID})

			featureTotal, err := s.featureRepo.Count(s.ctx, features)
			s.Require().NoError(err)
			priceTotal, err := s.priceRepo.Count(s.ctx, prices)
			s.Require().NoError(err)
			commitmentTotal, err := s.commitmentRepo.Count(s.ctx, commitments)
			s.Require().NoError(err)
			contractTotal, err := s.contractRepo.Count(s.ctx, contracts)
			s.Require().NoError(err)

			s.Equal(&dto.ProductReferenceCounts{
				Contracts: contractTotal, Features: featureTotal, Prices: priceTotal, Commitments: commitmentTotal,
			}, counts[productID])
		}
	})

	s.Run("an unknown expand is refused", func() {
		filter := productRepo.NewFilter()
		filter.Expand = lo.ToPtr("prices")
		_, err := s.productService.GetProducts(s.ctx, filter)
		s.True(ierr.IsValidation(err))
	})

	s.Run("one price query for any number of products", func() {
		params := s.params
		prices := &groupedCountCalls{InMemoryPriceStore: *s.priceRepo}
		params.PriceRepo = prices
		service := NewProductService(params)
		for i := 0; i < 50; i++ {
			_, err := service.CreateProduct(s.ctx, dto.CreateProductRequest{Name: "p", LookupKey: fmt.Sprintf("bulk_%d", i)})
			s.Require().NoError(err)
		}

		for _, limit := range []int{1, 50} {
			prices.calls = 0
			filter := productRepo.NewFilter()
			filter.Expand = lo.ToPtr("reference_counts")
			filter.Limit = lo.ToPtr(limit)

			list, err := service.GetProducts(s.ctx, filter)
			s.Require().NoError(err)
			s.Len(list.Items, limit)
			s.Equal(1, prices.calls)
		}
	})
}

func (s *ProductServiceSuite) TestReferences() {
	used := s.createProduct("used")
	growth := &plan.Plan{ID: "plan_growth", Name: "Growth", EnvironmentID: types.GetEnvironmentID(s.ctx), BaseModel: types.GetDefaultBaseModel(s.ctx)}
	s.Require().NoError(s.params.PlanRepo.Create(s.ctx, growth))

	for i := 0; i < 21; i++ {
		s.seedFeature(used.ID, types.StatusPublished)
	}
	s.seedFeature(used.ID, types.StatusArchived)

	overridden := s.seedPrice(used.ID, func(p *price.Price) { p.EntityID = growth.ID })
	for i := 0; i < 3; i++ {
		s.seedPrice(used.ID, onSubscription("subs_1", overridden.ID))
	}
	plain := s.seedPrice(used.ID, func(p *price.Price) { p.EntityID = growth.ID })
	firstVersion := s.seedPrice(used.ID, func(p *price.Price) {
		p.EntityID = growth.ID
		p.EndDate = lo.ToPtr(time.Now().UTC().Add(-time.Hour))
	})
	currentVersion := s.seedPrice(used.ID, func(p *price.Price) {
		p.EntityID = growth.ID
		p.ParentPriceID = firstVersion.ID
	})
	s.seedPrice(used.ID, onSubscription("subs_1", firstVersion.ID))
	s.seedPrice(used.ID, onSubscription("subs_2", firstVersion.ID))
	subscriptionOnly := s.seedPrice(used.ID, onSubscription("subs_1", ""))
	edited := s.seedPrice(used.ID, onSubscription("subs_1", subscriptionOnly.ID))

	held := s.seedCommitment(used.ID, "subs_1")
	s.seedCommitment("", "subs_1")
	signed := s.seedContract(types.ContractStatusActive, used.ID, used.ID, "prod_other")
	s.linkSubscription(signed, "subs_contract")
	s.seedPrice(used.ID, onSubscription("subs_contract", ""))
	s.seedContract(types.ContractStatusActive)

	s.Run("absent without the expand", func() {
		got, err := s.productService.GetProduct(s.ctx, used.ID, types.Expand{})
		s.Require().NoError(err)
		s.Nil(got.References)
	})

	s.Run("an unknown expand is refused", func() {
		_, err := s.productService.GetProduct(s.ctx, used.ID, types.NewExpand("reference_counts"))
		s.True(ierr.IsValidation(err))
	})

	s.Run("first page and total of each kind", func() {
		got, err := s.productService.GetProduct(s.ctx, used.ID, types.NewExpand("references"))
		s.Require().NoError(err)
		refs := got.References
		s.Require().NotNil(refs)

		s.Len(refs.Features.Items, 20)
		s.Equal(21, refs.Features.Pagination.Total)
		s.Equal(20, refs.Features.Pagination.Limit)

		pricesByID := lo.KeyBy(refs.PlanPrices.Items, func(p *dto.PriceResponse) string { return p.ID })
		s.ElementsMatch([]string{overridden.ID, plain.ID, currentVersion.ID}, lo.Keys(pricesByID))
		s.Equal(3, refs.PlanPrices.Pagination.Total)
		s.Zero(refs.AddonPrices.Pagination.Total)
		s.Equal(lo.ToPtr(3), pricesByID[overridden.ID].OverrideCount)
		s.Equal(lo.ToPtr(2), pricesByID[currentVersion.ID].OverrideCount)
		s.Nil(pricesByID[plain.ID].OverrideCount)
		s.Require().NotNil(pricesByID[overridden.ID].Plan)
		s.Equal("Growth", pricesByID[overridden.ID].Plan.Name)

		s.Equal(2, refs.SubscriptionPrices.Pagination.Total)
		for _, p := range refs.SubscriptionPrices.Items {
			s.Contains([]string{subscriptionOnly.ID, edited.ID}, p.ID)
			// The edited version of a subscription-only price is its child, not an override of it.
			s.Nil(p.OverrideCount)
		}

		s.Require().Len(refs.Commitments.Items, 1)
		s.Equal(held.ID, refs.Commitments.Items[0].ID)
		s.Equal(1, refs.Commitments.Pagination.Total)

		s.Require().Len(refs.Contracts.Items, 1)
		s.Equal(signed.ID(), refs.Contracts.Items[0].ID)
		s.Equal(1, refs.Contracts.Pagination.Total)
		s.Equal("300", refs.Contracts.Items[0].ContractValue.String())
		values := refs.Contracts.Items[0].ProductValues
		s.Len(values, 2)
		s.Equal("200", values[used.ID].String())
		s.Equal("100", values["prod_other"].String())
	})
}

func (s *ProductServiceSuite) TestReferencesOfArchivedProduct() {
	other := s.createProduct("other")
	s.seedFeature(other.ID, types.StatusPublished)
	s.seedPrice(other.ID, onSubscription("subs_1", ""))
	s.seedCommitment(other.ID, "subs_1")

	archived := s.createProduct("archived")
	s.Require().NoError(s.productService.DeleteProduct(s.ctx, archived.ID))
	ended := s.seedContract(types.ContractStatusEnded, archived.ID)

	got, err := s.productService.GetProduct(s.ctx, archived.ID, types.NewExpand("references"))
	s.Require().NoError(err)
	s.Equal(types.StatusArchived, got.Status)
	s.Require().Len(got.References.Contracts.Items, 1)
	s.Equal(ended.ID(), got.References.Contracts.Items[0].ID)
	s.Zero(got.References.PlanPrices.Pagination.Total)
	s.Zero(got.References.AddonPrices.Pagination.Total)
	s.Zero(got.References.SubscriptionPrices.Pagination.Total)
	s.Zero(got.References.Features.Pagination.Total)
	s.Zero(got.References.Commitments.Pagination.Total)
}

func (s *ProductServiceSuite) TestCreateAndGet() {
	created := s.createProduct("api_calls")

	got, err := s.productService.GetProduct(s.ctx, created.ID, types.Expand{})
	s.Require().NoError(err)
	s.Equal("api_calls", got.LookupKey)
	s.Equal("API calls", got.Name)
	s.Equal(types.StatusPublished, got.Status)
}

func (s *ProductServiceSuite) TestCreateRequiresNameAndLookupKey() {
	_, err := s.productService.CreateProduct(s.ctx, dto.CreateProductRequest{Name: "API calls"})
	s.True(ierr.IsValidation(err))
}

func (s *ProductServiceSuite) TestUpdateKeepsLookupKey() {
	created := s.createProduct("api_calls")

	updated, err := s.productService.UpdateProduct(s.ctx, dto.UpdateProductRequest{
		ProductID:   created.ID,
		Name:        lo.ToPtr("Requests"),
		Description: lo.ToPtr("Metered requests"),
	})
	s.Require().NoError(err)
	s.Equal("Requests", updated.Name)
	s.Equal("Metered requests", updated.Description)
	s.Equal("api_calls", updated.LookupKey)
}

func (s *ProductServiceSuite) TestDelete() {
	// onContract puts the subscription under an ended contract that has no obligation on the product.
	onContract := func(subscriptionID string) {
		s.linkSubscription(s.seedContract(types.ContractStatusEnded), subscriptionID)
	}
	contractIn := func(status types.ContractStatus) func(string) string {
		return func(productID string) string { return s.seedContract(status, productID).ID() }
	}
	featureIn := func(status types.Status) func(string) string {
		return func(productID string) string { return s.seedFeature(productID, status).ID }
	}

	// seed makes one thing that points at the product and returns its id; blockedBy is the kind expected in
	// the error's references, empty when the product must archive.
	tests := []struct {
		name      string
		seed      func(productID string) string
		blockedBy string
	}{
		{name: "an unused product archives"},
		{name: "a published feature blocks", seed: featureIn(types.StatusPublished), blockedBy: "features"},
		{name: "an archived feature does not block", seed: featureIn(types.StatusArchived)},
		{name: "a deleted feature does not block", seed: featureIn(types.StatusDeleted)},
		{name: "a feature in another environment does not block", seed: func(productID string) string {
			f := &feature.Feature{
				ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_FEATURE),
				Name:          "elsewhere",
				Type:          types.FeatureTypeBoolean,
				ProductID:     productID,
				EnvironmentID: "env_other",
				BaseModel:     types.GetDefaultBaseModel(s.ctx),
			}
			s.Require().NoError(s.featureRepo.Create(s.ctx, f))
			return f.ID
		}},
		{name: "a plan price blocks", seed: func(productID string) string { return s.seedPrice(productID).ID }, blockedBy: "plan_prices"},
		{name: "an add-on price blocks", seed: func(productID string) string {
			return s.seedPrice(productID, func(p *price.Price) { p.EntityType, p.EntityID = types.PRICE_ENTITY_TYPE_ADDON, "addon_1" }).ID
		}, blockedBy: "addon_prices"},
		{name: "a subscription-only price blocks", seed: func(productID string) string {
			return s.seedPrice(productID, onSubscription("subs_plain", "")).ID
		}, blockedBy: "subscription_prices"},
		{name: "a cost sheet price does not block", seed: func(productID string) string {
			return s.seedPrice(productID, onCostsheet).ID
		}},
		{name: "an ended price does not block", seed: func(productID string) string {
			return s.seedPrice(productID, func(p *price.Price) { p.EndDate = lo.ToPtr(time.Now().Add(-time.Hour)) }).ID
		}},
		{name: "an override does not block", seed: func(productID string) string {
			return s.seedPrice(productID, onSubscription("subs_plain", s.seedPrice("").ID)).ID
		}},
		{name: "a price on a contract's subscription does not block", seed: func(productID string) string {
			onContract("subs_price_contract")
			return s.seedPrice(productID, onSubscription("subs_price_contract", "")).ID
		}},
		{name: "a commitment blocks", seed: func(productID string) string {
			return s.seedCommitment(productID, "subs_plain").ID
		}, blockedBy: "commitments"},
		{name: "a commitment on a contract's subscription does not block", seed: func(productID string) string {
			onContract("subs_commitment_contract")
			return s.seedCommitment(productID, "subs_commitment_contract").ID
		}},
		{name: "a draft contract blocks", seed: contractIn(types.ContractStatusDraft), blockedBy: "contracts"},
		{name: "an active contract blocks", seed: contractIn(types.ContractStatusActive), blockedBy: "contracts"},
		{name: "an ended contract does not block", seed: contractIn(types.ContractStatusEnded)},
		{name: "a cancelled contract does not block", seed: contractIn(types.ContractStatusCancelled)},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			created := s.createProduct(tt.name)
			seededID := ""
			if tt.seed != nil {
				seededID = tt.seed(created.ID)
			}

			err := s.productService.DeleteProduct(s.ctx, created.ID)
			if tt.blockedBy != "" {
				s.Require().True(ierr.IsValidation(err), "got %v", err)
				s.Equal("This product is still in use", ierr.Hint(err))

				// Only the blocking kind has a row, and it is the item that was seeded.
				references := ierr.ReportableDetails(err)["references"].(map[string]any)
				for _, kind := range []string{"contracts", "features", "plan_prices", "addon_prices", "subscription_prices", "commitments"} {
					items := references[kind].(map[string]any)["items"].([]any)
					if kind != tt.blockedBy {
						s.Empty(items, kind)
						continue
					}
					s.Require().Len(items, 1, kind)
					s.Equal(seededID, items[0].(map[string]any)["id"])
				}

				got, err := s.productService.GetProduct(s.ctx, created.ID, types.Expand{})
				s.Require().NoError(err)
				s.Equal(types.StatusPublished, got.Status)
				return
			}
			s.Require().NoError(err)

			got, err := s.productService.GetProduct(s.ctx, created.ID, types.Expand{})
			s.Require().NoError(err)
			s.Equal(types.StatusArchived, got.Status)

			list, err := s.productService.GetProducts(s.ctx, nil)
			s.Require().NoError(err)
			s.Empty(lo.Filter(list.Items, func(p *dto.ProductResponse, _ int) bool { return p.ID == created.ID }))
		})
	}
}

func (s *ProductServiceSuite) TestValidateProduct() {
	published := s.createProduct("published")
	archived := s.createProduct("archived")
	s.Require().NoError(s.productService.DeleteProduct(s.ctx, archived.ID))
	otherEnvCtx := context.WithValue(s.ctx, types.CtxEnvironmentID, "env_other")
	otherEnv, err := s.productService.CreateProduct(otherEnvCtx, dto.CreateProductRequest{Name: "Other", LookupKey: "other_env"})
	s.Require().NoError(err)

	tests := []struct {
		name      string
		productID string
		wantErr   bool
	}{
		{name: "published product", productID: published.ID},
		{name: "unknown product", productID: "product_missing", wantErr: true},
		{name: "archived product", productID: archived.ID, wantErr: true},
		{name: "product of another environment", productID: otherEnv.ID, wantErr: true},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			err := s.productService.ValidateProduct(s.ctx, tt.productID)
			if !tt.wantErr {
				s.NoError(err)
				return
			}
			s.True(ierr.IsValidation(err), "every failure is a 400, never the repository's 404")
			s.Contains(err.Error(), "product not found")
		})
	}
}

func (s *ProductServiceSuite) TestPriceProductIsSetOnce() {
	first := s.createProduct("first")
	second := s.createProduct("second")
	p := s.createPrice("")

	resp, err := s.priceService.UpdatePrice(s.ctx, p.ID, dto.UpdatePriceRequest{ProductID: first.ID})
	s.Require().NoError(err)
	s.Equal(first.ID, resp.ProductID)

	_, err = s.priceService.UpdatePrice(s.ctx, p.ID, dto.UpdatePriceRequest{ProductID: first.ID})
	s.Require().NoError(err, "re-sending the same product is a no-op")

	_, err = s.priceService.UpdatePrice(s.ctx, p.ID, dto.UpdatePriceRequest{ProductID: second.ID})
	s.True(ierr.IsValidation(err))

	stored, err := s.priceRepo.Get(s.ctx, p.ID)
	s.Require().NoError(err)
	s.Equal(first.ID, stored.ProductID)
}

func onMeter(meterID string) func(*price.Price) {
	return func(p *price.Price) { p.MeterID = meterID }
}

func onCostsheet(p *price.Price) {
	p.EntityType, p.EntityID = types.PRICE_ENTITY_TYPE_COSTSHEET, "cost_1"
}

// seedContractSubscription puts the subscription in a contract, with a line item on each price.
func (s *ProductServiceSuite) seedContractSubscription(subscriptionID string, priceIDs ...string) {
	s.linkSubscription(s.seedContract(types.ContractStatusActive), subscriptionID)
	for _, priceID := range priceIDs {
		s.Require().NoError(s.lineItems.Create(s.ctx, &subscription.SubscriptionLineItem{
			ID:             "sli_" + priceID,
			SubscriptionID: subscriptionID,
			PriceID:        priceID,
			EnvironmentID:  types.GetEnvironmentID(s.ctx),
			BaseModel:      types.GetDefaultBaseModel(s.ctx),
		}))
	}
}

func (s *ProductServiceSuite) TestAssignAndChangeProduct() {
	oldID := s.createProduct("old").ID
	newID := s.createProduct("new").ID

	s.Run("assign saves the product on every item and starts one run", func() {
		f := s.seedFeature("", types.StatusPublished)
		p := s.seedPrice("")
		c := s.seedCommitment("", "subs_assign")
		req := dto.ProductItemsRequest{ProductID: newID, FeatureIDs: []string{f.ID}, PriceIDs: []string{p.ID}, CommitmentIDs: []string{c.ID}}

		got, err := s.productService.AssignProduct(s.ctx, req)
		s.Require().NoError(err)
		s.Equal("wf_1", got.WorkflowID)
		s.Equal([]models.ProductMoveWorkflowInput{{
			ProductID: newID, FeatureIDs: req.FeatureIDs, PriceIDs: req.PriceIDs, CommitmentIDs: req.CommitmentIDs,
		}}, s.temporal.started)

		savedFeature, err := s.featureRepo.Get(s.ctx, f.ID)
		s.Require().NoError(err)
		s.Equal(newID, savedFeature.ProductID)
		savedPrice, err := s.priceRepo.Get(s.ctx, p.ID)
		s.Require().NoError(err)
		s.Equal(newID, savedPrice.ProductID)
		savedCommitment, err := s.commitmentRepo.Get(s.ctx, c.ID)
		s.Require().NoError(err)
		s.Equal(newID, lo.FromPtr(savedCommitment.ProductID))
	})

	s.Run("change passes the old product to the run", func() {
		s.temporal.started = nil
		p := s.seedPrice(oldID)
		_, err := s.productService.ChangeProduct(s.ctx, dto.ProductItemsRequest{ProductID: newID, PriceIDs: []string{p.ID}})
		s.Require().NoError(err)
		s.Equal([]models.ProductMoveWorkflowInput{{ProductID: newID, FromProductID: oldID, ChangedItemID: p.ID, PriceIDs: []string{p.ID}}}, s.temporal.started)
	})

	s.Run("a change already running is refused", func() {
		s.temporal.err = ierr.NewError("running").Mark(ierr.ErrAlreadyExists)
		defer func() { s.temporal.err = nil }()
		_, err := s.productService.ChangeProduct(s.ctx, dto.ProductItemsRequest{ProductID: newID, PriceIDs: []string{s.seedPrice(oldID).ID}})
		s.True(ierr.IsAlreadyExists(err))
	})

	s.temporal.started = nil
	inContract := s.seedPrice(oldID)
	laterVersion := s.seedPrice(oldID, func(p *price.Price) { p.ParentPriceID = inContract.ID })
	overrideInContract := s.seedPrice(oldID, onSubscription("subs_contract", s.seedPrice(oldID).ID))
	s.seedContractSubscription("subs_contract", inContract.ID, overrideInContract.ID)

	refused := []struct {
		name string
		call func(context.Context, dto.ProductItemsRequest) (*dto.ProductItemsResponse, error)
		req  dto.ProductItemsRequest
	}{
		{"assign an item that has a product", s.productService.AssignProduct, dto.ProductItemsRequest{ProductID: newID, PriceIDs: []string{s.seedPrice(oldID).ID}}},
		{"change an item that has none", s.productService.ChangeProduct, dto.ProductItemsRequest{ProductID: newID, PriceIDs: []string{s.seedPrice("").ID}}},
		{"change two items at once", s.productService.ChangeProduct,
			dto.ProductItemsRequest{ProductID: newID, PriceIDs: []string{s.seedPrice(oldID).ID, s.seedPrice(oldID).ID}}},
		{"price in a contract", s.productService.ChangeProduct, dto.ProductItemsRequest{ProductID: newID, PriceIDs: []string{inContract.ID}}},
		{"price whose earlier version is in a contract", s.productService.ChangeProduct, dto.ProductItemsRequest{ProductID: newID, PriceIDs: []string{laterVersion.ID}}},
		{"override in a contract", s.productService.ChangeProduct, dto.ProductItemsRequest{ProductID: newID, PriceIDs: []string{overrideInContract.ID}}},
		{"commitment on a contract subscription", s.productService.ChangeProduct,
			dto.ProductItemsRequest{ProductID: newID, CommitmentIDs: []string{s.seedCommitment(oldID, "subs_contract").ID}}},
	}
	for _, tt := range refused {
		s.Run(tt.name, func() {
			_, err := tt.call(s.ctx, tt.req)
			s.True(ierr.IsValidation(err), "got %v", err)
			s.Empty(s.temporal.started)
		})
	}
}

func (s *ProductServiceSuite) TestPreviewProductMove() {
	oldID := s.createProduct("old").ID
	newID := s.createProduct("new").ID

	base := s.seedPrice(oldID, func(p *price.Price) { p.EndDate = lo.ToPtr(time.Now().UTC().Add(-time.Hour)) })
	current := s.seedPrice(oldID, func(p *price.Price) { p.ParentPriceID = base.ID })
	override := s.seedPrice(oldID, onSubscription("subs_active", base.ID))
	cancelledOverride := s.seedPrice(oldID, onSubscription("subs_cancelled", base.ID))
	held := s.seedCommitment(oldID, "subs_active")
	for _, id := range []string{"subs_cancelled", "subs_ended_line", "subs_on_ended_price"} {
		s.seedCommitment("", id)
	}
	cancelled, err := s.params.SubRepo.Get(s.ctx, "subs_cancelled")
	s.Require().NoError(err)
	cancelled.SubscriptionStatus = types.SubscriptionStatusCancelled
	s.Require().NoError(s.params.SubRepo.Update(s.ctx, cancelled))
	for subscriptionID, item := range map[string]subscription.SubscriptionLineItem{
		"subs_active":         {PriceID: override.ID},
		"subs_cancelled":      {PriceID: cancelledOverride.ID},
		"subs_ended_line":     {PriceID: current.ID, EndDate: time.Now().UTC().Add(-time.Hour)},
		"subs_on_ended_price": {PriceID: base.ID},
	} {
		item.ID = "sli_" + subscriptionID
		item.SubscriptionID = subscriptionID
		item.EnvironmentID = types.GetEnvironmentID(s.ctx)
		item.BaseModel = types.GetDefaultBaseModel(s.ctx)
		s.Require().NoError(s.lineItems.Create(s.ctx, &item))
	}

	invoiced := func(id string, status types.InvoiceStatus, amount int64, priceID, commitmentID string) {
		s.Require().NoError(s.params.InvoiceRepo.Create(s.ctx, &invoice.Invoice{
			ID: id, CustomerID: "cust_1", Currency: "usd", InvoiceStatus: status,
			EnvironmentID: types.GetEnvironmentID(s.ctx), BaseModel: types.GetDefaultBaseModel(s.ctx),
		}))
		s.Require().NoError(s.params.InvoiceLineItemRepo.Create(s.ctx, &invoice.InvoiceLineItem{
			ID: id + "_line", InvoiceID: id, CustomerID: "cust_1", Currency: "usd", Amount: decimal.NewFromInt(amount),
			PriceID: lo.EmptyableToPtr(priceID), CommitmentID: lo.EmptyableToPtr(commitmentID), ProductID: lo.ToPtr(oldID),
			EnvironmentID: types.GetEnvironmentID(s.ctx), BaseModel: types.GetDefaultBaseModel(s.ctx),
		}))
	}
	invoiced("inv_draft", types.InvoiceStatusDraft, 10, current.ID, "")
	invoiced("inv_ended_version", types.InvoiceStatusFinalized, 10, base.ID, "")
	invoiced("inv_override", types.InvoiceStatusFinalized, 10, override.ID, "")
	invoiced("inv_zero", types.InvoiceStatusFinalized, 0, current.ID, "")
	invoiced("inv_void", types.InvoiceStatusVoided, 10, current.ID, "")
	invoiced("inv_commitment", types.InvoiceStatusFinalized, 10, "", held.ID)

	items := func(ids ...string) dto.ProductMovementItems {
		slices.Sort(ids)
		return dto.ProductMovementItems{Total: len(ids), IDs: append([]string{}, ids...)}
	}
	tests := []struct {
		name string
		req  dto.ProductItemsRequest
		want dto.ProductMovements
	}{
		{"a plan price brings its overrides and the invoices of its earlier versions", dto.ProductItemsRequest{ProductID: newID, PriceIDs: []string{current.ID}}, dto.ProductMovements{
			Prices: items(current.ID), Overrides: items(override.ID, cancelledOverride.ID),
			DraftInvoices: items("inv_draft"), FinalizedInvoices: items("inv_ended_version", "inv_override"),
			ActiveSubscriptions: items("subs_active", "subs_on_ended_price"), KeptContractPrices: items(),
		}},
		{"a commitment brings its true-up invoices and its subscription", dto.ProductItemsRequest{ProductID: newID, CommitmentIDs: []string{held.ID}}, dto.ProductMovements{
			Prices: items(), Overrides: items(), DraftInvoices: items(),
			FinalizedInvoices: items("inv_commitment"), ActiveSubscriptions: items("subs_active"),
			KeptContractPrices: items(),
		}},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			tt.req.Preview = true
			got, err := s.productService.ChangeProduct(s.ctx, tt.req)
			s.Require().NoError(err)
			s.Empty(got.WorkflowID)
			s.Equal(tt.want, *got.Movements)

			s.Empty(s.temporal.started)
			saved, err := s.priceRepo.Get(s.ctx, current.ID)
			s.Require().NoError(err)
			s.Equal(oldID, saved.ProductID)
		})
	}
}

func (s *ProductServiceSuite) TestPreviewCountsEverySubscriptionOnLatestPrices() {
	oldID := s.createProduct("old").ID
	newID := s.createProduct("new").ID
	planPrice := s.seedPrice(oldID, func(p *price.Price) {
		p.EnvironmentID = types.GetEnvironmentID(s.ctx)
		p.BillingPeriod, p.BillingPeriodCount = types.BILLING_PERIOD_MONTHLY, 1
		p.BillingCadence, p.InvoiceCadence = types.BILLING_CADENCE_RECURRING, types.InvoiceCadenceAdvance
	})

	total := types.MaxSubscriptionsPerProjection + 1
	start := time.Now().UTC().AddDate(0, 0, -1).Truncate(time.Second)
	for range total {
		s.Require().NoError(s.params.SubRepo.Create(s.ctx, &subscription.Subscription{
			ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION),
			CustomerID:         "cust_1",
			PlanID:             "plan_1",
			PricingMode:        types.SubscriptionPricingLatest,
			Currency:           "usd",
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			StartDate:          start,
			BillingAnchor:      start,
			CurrentPeriodStart: start,
			CurrentPeriodEnd:   start.AddDate(0, 1, 0),
			SubscriptionStatus: types.SubscriptionStatusActive,
			EnvironmentID:      types.GetEnvironmentID(s.ctx),
			BaseModel:          types.GetDefaultBaseModel(s.ctx),
		}))
	}

	got, err := s.productService.ChangeProduct(s.ctx, dto.ProductItemsRequest{ProductID: newID, PriceIDs: []string{planPrice.ID}, Preview: true})
	s.Require().NoError(err)
	s.Equal(total, got.Movements.ActiveSubscriptions.Total)
}

func (s *ProductServiceSuite) TestFeaturePriceCount() {
	billed := s.seedFeature("", types.StatusPublished)
	billed.MeterID = "meter_billed"
	s.Require().NoError(s.featureRepo.Update(s.ctx, billed))
	unbilled := s.seedFeature("", types.StatusPublished)
	planPrice := s.seedPrice("", onMeter("meter_billed"))
	s.seedPrice("", onMeter("meter_billed"), onSubscription("subs_1", ""))
	s.seedPrice("", onMeter("meter_billed"), onSubscription("subs_1", planPrice.ID))
	s.seedPrice("", onMeter("meter_billed"), onCostsheet)
	s.seedPrice("", onMeter("meter_billed"), func(p *price.Price) { p.EndDate = lo.ToPtr(time.Now().UTC().Add(-time.Hour)) })

	filter := types.NewNoLimitFeatureFilter()
	filter.Expand = lo.ToPtr(string(types.ExpandPriceCount))
	got, err := NewFeatureService(s.params).GetFeatures(s.ctx, filter)
	s.Require().NoError(err)
	countByID := lo.SliceToMap(got.Items, func(f *dto.FeatureResponse) (string, *int) { return f.ID, f.PriceCount })
	s.Equal(map[string]*int{billed.ID: lo.ToPtr(2), unbilled.ID: lo.ToPtr(0)}, countByID)
}

func (s *ProductServiceSuite) TestContractPricesKeepTheirProduct() {
	newID := s.createProduct("new").ID
	f := s.seedFeature("prod_old", types.StatusPublished)
	f.MeterID = "meter_1"
	s.Require().NoError(s.featureRepo.Update(s.ctx, f))

	planPrice := s.seedPrice("prod_old", onMeter("meter_1"))
	override := s.seedPrice("prod_old", onMeter("meter_1"), onSubscription("subs_1", planPrice.ID))
	contractOverride := s.seedPrice("prod_old", onMeter("meter_1"), onSubscription("subs_contract", planPrice.ID))
	billedByContract := s.seedPrice("prod_old", onMeter("meter_1"), func(p *price.Price) { p.EndDate = lo.ToPtr(time.Now().UTC().Add(-time.Hour)) })
	costsheetPrice := s.seedPrice("prod_old", onMeter("meter_1"), onCostsheet)
	s.seedContractSubscription("subs_contract", contractOverride.ID, billedByContract.ID)
	all := []string{planPrice.ID, override.ID, contractOverride.ID, billedByContract.ID, costsheetPrice.ID}

	tests := []struct {
		name  string
		req   dto.ProductItemsRequest
		moved []string
		kept  []string
	}{
		{"a plan price leaves the contract's override", dto.ProductItemsRequest{ProductID: newID, PriceIDs: []string{planPrice.ID}},
			[]string{planPrice.ID, override.ID}, []string{contractOverride.ID}},
		{"a feature leaves every price a contract bills, an ended one too", dto.ProductItemsRequest{ProductID: newID, FeatureIDs: []string{f.ID}},
			[]string{planPrice.ID, override.ID, costsheetPrice.ID}, []string{contractOverride.ID, billedByContract.ID}},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.Require().NoError(s.featureRepo.SetProduct(s.ctx, []string{f.ID}, "prod_old"))
			s.Require().NoError(s.priceRepo.SetProduct(s.ctx, all, "prod_old"))

			preview := tt.req
			preview.Preview = true
			got, err := s.productService.ChangeProduct(s.ctx, preview)
			s.Require().NoError(err)
			s.Equal([]string{planPrice.ID}, got.Movements.Prices.IDs, "a cost sheet price is not shown")
			s.Equal([]string{override.ID}, got.Movements.Overrides.IDs)
			s.ElementsMatch(tt.kept, got.Movements.KeptContractPrices.IDs)
			s.Equal(len(tt.kept), got.Movements.KeptContractPrices.Total)

			s.temporal.started = nil
			_, err = s.productService.ChangeProduct(s.ctx, tt.req)
			s.Require().NoError(err)
			s.Require().Len(s.temporal.started, 1)
			s.Require().NoError(s.productService.MoveProduct(s.ctx, s.temporal.started[0]))

			var moved []string
			for _, id := range all {
				p, err := s.priceRepo.Get(s.ctx, id)
				s.Require().NoError(err)
				if p.ProductID == newID {
					moved = append(moved, id)
				}
			}
			s.ElementsMatch(tt.moved, moved)
		})
	}
}

func (s *ProductServiceSuite) TestMoveProductPrices() {
	root := s.seedPrice("prod_old", onMeter("meter_1"))
	version := s.seedPrice("prod_old", func(p *price.Price) {
		p.ParentPriceID = root.ID
		p.EndDate = lo.ToPtr(time.Now().Add(-time.Hour))
	})
	override := s.seedPrice("prod_third", onSubscription("subs_1", root.ID))
	noProduct := s.seedPrice("", onMeter("meter_1"))
	ownProduct := s.seedPrice("prod_third", onMeter("meter_1"))
	otherMeter := s.seedPrice("prod_old", onMeter("meter_2"))
	f := s.seedFeature("prod_new", types.StatusPublished)
	f.MeterID = "meter_1"
	s.Require().NoError(s.featureRepo.Update(s.ctx, f))

	products := func(more ...string) map[string]string {
		got := map[string]string{}
		for _, id := range append(more, root.ID, version.ID, override.ID, noProduct.ID, ownProduct.ID, otherMeter.ID) {
			p, err := s.priceRepo.Get(s.ctx, id)
			s.Require().NoError(err)
			got[id] = p.ProductID
		}
		return got
	}

	s.Require().NoError(s.productService.MoveProduct(s.ctx, models.ProductMoveWorkflowInput{
		ProductID: "prod_new", FromProductID: "prod_old", FeatureIDs: []string{f.ID},
	}))
	s.Equal(map[string]string{
		root.ID: "prod_new", noProduct.ID: "prod_new",
		version.ID: "prod_old", override.ID: "prod_third", ownProduct.ID: "prod_third", otherMeter.ID: "prod_old",
	}, products(), "a feature moves its meter's prices that are on its old product or none")

	s.Require().NoError(s.priceRepo.SetProduct(s.ctx, []string{root.ID}, "prod_next"))
	s.Require().NoError(s.productService.MoveProduct(s.ctx, models.ProductMoveWorkflowInput{
		ProductID: "prod_next", FromProductID: "prod_new", PriceIDs: []string{root.ID},
	}))
	s.Equal(map[string]string{
		root.ID: "prod_next", version.ID: "prod_next", override.ID: "prod_next",
		noProduct.ID: "prod_new", ownProduct.ID: "prod_third", otherMeter.ID: "prod_old",
	}, products(), "a price moves every version and override")

	otherOverride := s.seedPrice("prod_next", onSubscription("subs_2", root.ID))
	overrideVersion := s.seedPrice("prod_next", onSubscription("subs_1", root.ID))
	s.Require().NoError(s.priceRepo.SetProduct(s.ctx, []string{override.ID}, "prod_override"))
	s.Require().NoError(s.productService.MoveProduct(s.ctx, models.ProductMoveWorkflowInput{
		ProductID: "prod_override", FromProductID: "prod_next", PriceIDs: []string{override.ID},
	}))
	got := products(otherOverride.ID, overrideVersion.ID)
	s.Equal("prod_override", got[override.ID])
	s.Equal("prod_override", got[overrideVersion.ID], "an override moves its own versions")
	s.Equal("prod_next", got[root.ID], "an override leaves its plan price")
	s.Equal("prod_next", got[version.ID])
	s.Equal("prod_next", got[otherOverride.ID], "an override leaves the other overrides")

	s.Require().NoError(s.productService.MoveProduct(s.ctx, models.ProductMoveWorkflowInput{
		ProductID: "prod_stale", PriceIDs: []string{root.ID},
	}))
	s.Equal("prod_next", products()[version.ID], "a run leaves an item that was changed again since")

	stale := *f
	stale.ProductID = "prod_old"
	s.Require().NoError(s.featureRepo.SetProduct(s.ctx, []string{f.ID}, "prod_fixed"))
	s.params.FeatureRepo = staleFeatureRepo{Repository: s.featureRepo, stale: &stale}
	s.Require().NoError(NewProductService(s.params).MoveProduct(s.ctx, models.ProductMoveWorkflowInput{
		ProductID: "prod_fixed", FromProductID: "prod_new", FeatureIDs: []string{f.ID},
	}))
	s.Equal("prod_fixed", products()[noProduct.ID], "a second change moves the prices while the cache and the replica still show the first product")
}

func (s *ProductServiceSuite) TestMoveProductInvoicesAndJournal() {
	p := s.seedPrice("prod_new")
	c := s.seedCommitment("prod_new", "subs_1")

	line := func(id string, priceID, commitmentID, subscriptionLineItemID string) *invoice.InvoiceLineItem {
		return &invoice.InvoiceLineItem{
			ID: id, InvoiceID: "inv_1", CustomerID: "cust_1", Currency: "usd", Amount: decimal.NewFromInt(100),
			PriceID: lo.EmptyableToPtr(priceID), CommitmentID: lo.EmptyableToPtr(commitmentID),
			SubscriptionLineItemID: lo.EmptyableToPtr(subscriptionLineItemID), ProductID: lo.ToPtr("prod_old"),
			EnvironmentID: types.GetEnvironmentID(s.ctx), BaseModel: types.GetDefaultBaseModel(s.ctx),
		}
	}
	lines := []*invoice.InvoiceLineItem{
		line("line_price", p.ID, "", "sli_1"),
		line("line_price_under_commitment", p.ID, c.ID, "sli_1"),
		line("line_commitment", p.ID, c.ID, ""),
		line("line_other_price", "price_other", "", "sli_2"),
		line("line_zero", p.ID, "", "sli_1"),
	}
	lines[4].Amount = decimal.Zero
	s.Require().NoError(s.params.InvoiceRepo.Create(s.ctx, &invoice.Invoice{
		ID: "inv_1", CustomerID: "cust_1", Currency: "usd", InvoiceStatus: types.InvoiceStatusFinalized,
		EnvironmentID: types.GetEnvironmentID(s.ctx), BaseModel: types.GetDefaultBaseModel(s.ctx),
	}))
	for _, l := range lines {
		s.Require().NoError(s.params.InvoiceLineItemRepo.Create(s.ctx, l))
	}
	s.Require().NoError(s.params.CreditNoteRepo.Create(s.ctx, &creditnote.CreditNote{
		ID: "cn_1", InvoiceID: "inv_1", EnvironmentID: types.GetEnvironmentID(s.ctx), BaseModel: types.GetDefaultBaseModel(s.ctx),
	}))

	post := func(id string, sourceType types.RevRecEntityType, sourceID, pobID string) {
		var journalLines []*domainJournal.Line
		for i, direction := range []types.JournalDirection{types.JournalDirectionDebit, types.JournalDirectionCredit} {
			journalLines = append(journalLines, domainJournal.NewLineBuilder(nil).
				WithID(fmt.Sprintf("%s_%d", id, i)).
				WithAccount(types.LedgerAccountDeferredRevenue).
				WithDirection(direction).
				WithAmount(decimal.NewFromInt(100)).
				WithProductID("prod_old").
				WithPOBID(pobID).
				WithInvoiceLineItemID("line_price").
				Build())
		}
		s.Require().NoError(s.journals.CreateWithLines(s.ctx, domainJournal.NewBuilder(nil).
			WithID(id).
			WithSource(sourceType, sourceID).
			WithEntryStatus(types.JournalEntryStatusDraft).
			WithLines(journalLines).
			Build()))
	}
	post("entry_invoice", types.RevRecEntityTypeInvoice, "inv_1", "")
	post("entry_credit_note", types.RevRecEntityTypeCreditNote, "cn_1", "")
	post("entry_contract", types.RevRecEntityTypeInvoice, "inv_1", "pob_1")
	post("entry_other_source", types.RevRecEntityTypeInvoice, "inv_2", "")

	lineProducts := func() map[string]string {
		got := map[string]string{}
		for _, l := range lines {
			saved, err := s.params.InvoiceLineItemRepo.Get(s.ctx, l.ID)
			s.Require().NoError(err)
			s.True(saved.Amount.Equal(l.Amount))
			got[l.ID] = lo.FromPtr(saved.ProductID)
		}
		return got
	}

	s.Require().NoError(s.productService.MoveProduct(s.ctx, models.ProductMoveWorkflowInput{ProductID: "prod_new", PriceIDs: []string{p.ID}}))
	s.Equal(map[string]string{
		"line_price": "prod_new", "line_price_under_commitment": "prod_new",
		"line_commitment": "prod_old", "line_other_price": "prod_old", "line_zero": "prod_old",
	}, lineProducts())

	for id, want := range map[string]string{
		"entry_invoice": "prod_new", "entry_credit_note": "prod_new", "entry_contract": "prod_old", "entry_other_source": "prod_old",
	} {
		entry, err := s.journals.Get(s.ctx, id)
		s.Require().NoError(err)
		for _, l := range entry.Lines() {
			s.Equal(want, l.ProductID(), id)
			s.True(l.Amount().Equal(decimal.NewFromInt(100)))
		}
	}

	// The commitment still shows its old product, as when the run starts before the request commits.
	s.Require().NoError(s.productService.MoveProduct(s.ctx, models.ProductMoveWorkflowInput{
		ProductID: "prod_commitment", FromProductID: "prod_new", CommitmentIDs: []string{c.ID},
	}))
	s.Equal(map[string]string{
		"line_price": "prod_new", "line_price_under_commitment": "prod_new",
		"line_commitment": "prod_commitment", "line_other_price": "prod_old", "line_zero": "prod_old",
	}, lineProducts())
}
