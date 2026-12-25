package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/commitment"
	"github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/domain/feature"
	"github.com/flexprice/flexprice/internal/domain/plan"
	"github.com/flexprice/flexprice/internal/domain/pob"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	productRepo "github.com/flexprice/flexprice/internal/repository/product"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/suite"
)

type ProductServiceSuite struct {
	suite.Suite
	ctx            context.Context
	productService ProductService
	priceService   *priceService
	priceRepo      *testutil.InMemoryPriceStore
	featureRepo    *testutil.InMemoryFeatureStore
	commitmentRepo *testutil.InMemoryCommitmentStore
	contractRepo   *testutil.InMemoryContractStore
	pobRepo        *testutil.InMemoryPOBStore
	params         ServiceParams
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
	log := logger.NewNoopLogger()
	s.params = ServiceParams{
		ProductRepo:              testutil.NewInMemoryProductStore(),
		PriceRepo:                s.priceRepo,
		FeatureRepo:              s.featureRepo,
		CommitmentRepo:           s.commitmentRepo,
		ContractRepo:             s.contractRepo,
		PlanRepo:                 testutil.NewInMemoryPlanStore(),
		AddonRepo:                testutil.NewInMemoryAddonStore(),
		MeterRepo:                testutil.NewInMemoryMeterStore(),
		SubRepo:                  testutil.NewInMemorySubscriptionStore(),
		SubscriptionLineItemRepo: testutil.NewInMemorySubscriptionLineItemStore(),
		SettingsRepo:             testutil.NewInMemorySettingsStore(),
		Logger:                   log,
		DB:                       testutil.NewMockPostgresClient(log),
	}
	s.productService = NewProductService(s.params)
	s.priceService = NewPriceService(s.params).(*priceService)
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

// seedContract stores a contract with one performance obligation per product id given.
func (s *ProductServiceSuite) seedContract(status types.ContractStatus, productIDs ...string) *contract.Contract {
	c := contract.NewBuilder(nil).
		WithID(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CONTRACT)).
		WithContractStatus(status).
		WithStatus(types.StatusPublished).
		Build()
	s.Require().NoError(s.contractRepo.Create(s.ctx, c))
	for _, productID := range productIDs {
		s.Require().NoError(s.pobRepo.Create(s.ctx, pob.NewBuilder(nil).
			WithID(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PERFORMANCE_OBLIGATION)).
			WithContractID(c.ID()).
			WithProductID(productID).
			WithStatus(types.StatusPublished).
			Build()))
	}
	return c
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

	s.seedCommitment(used.ID, "subs_1")
	s.seedCommitment("", "subs_1")

	s.seedContract(types.ContractStatusActive, used.ID, used.ID)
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
		// An archived feature, an override, an ended price and a second obligation of one contract are not counted.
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
	signed := s.seedContract(types.ContractStatusActive, used.ID, used.ID)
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

		pricesByID := lo.KeyBy(refs.Prices.Items, func(p *dto.PriceResponse) string { return p.ID })
		s.ElementsMatch([]string{overridden.ID, plain.ID, currentVersion.ID, subscriptionOnly.ID, edited.ID}, lo.Keys(pricesByID))
		s.Equal(5, refs.Prices.Pagination.Total)
		s.Equal(lo.ToPtr(3), pricesByID[overridden.ID].OverrideCount)
		s.Equal(lo.ToPtr(2), pricesByID[currentVersion.ID].OverrideCount)
		s.Nil(pricesByID[plain.ID].OverrideCount)
		// The edited version of a subscription-only price is its child, not an override of it.
		s.Nil(pricesByID[subscriptionOnly.ID].OverrideCount)
		s.Require().NotNil(pricesByID[overridden.ID].Plan)
		s.Equal("Growth", pricesByID[overridden.ID].Plan.Name)

		s.Require().Len(refs.Commitments.Items, 1)
		s.Equal(held.ID, refs.Commitments.Items[0].ID)
		s.Equal(1, refs.Commitments.Pagination.Total)

		s.Require().Len(refs.Contracts.Items, 1)
		s.Equal(signed.ID(), refs.Contracts.Items[0].ID)
		s.Equal(1, refs.Contracts.Pagination.Total)
	})

	s.Run("an archived product still lists what uses it", func() {
		archived := s.createProduct("archived")
		s.Require().NoError(s.productService.DeleteProduct(s.ctx, archived.ID))
		ended := s.seedContract(types.ContractStatusEnded, archived.ID)

		got, err := s.productService.GetProduct(s.ctx, archived.ID, types.NewExpand("references"))
		s.Require().NoError(err)
		s.Equal(types.StatusArchived, got.Status)
		s.Require().Len(got.References.Contracts.Items, 1)
		s.Equal(ended.ID(), got.References.Contracts.Items[0].ID)
		s.Zero(got.References.Prices.Pagination.Total)
		s.Zero(got.References.Features.Pagination.Total)
		s.Zero(got.References.Commitments.Pagination.Total)
	})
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

	updated, err := s.productService.UpdateProduct(s.ctx, created.ID, dto.UpdateProductRequest{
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
		ended := s.seedContract(types.ContractStatusEnded)
		s.Require().NoError(s.contractRepo.CreateAssociation(s.ctx, contract.NewAssociationBuilder(nil).
			WithID(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CONTRACT)).
			WithContractID(ended.ID()).
			WithEntityType(types.RevRecEntityTypeSubscription).
			WithEntityID(subscriptionID).
			WithStatus(types.StatusPublished).
			Build()))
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
		{name: "a plan price blocks", seed: func(productID string) string { return s.seedPrice(productID).ID }, blockedBy: "prices"},
		{name: "a subscription-only price blocks", seed: func(productID string) string {
			return s.seedPrice(productID, onSubscription("subs_plain", "")).ID
		}, blockedBy: "prices"},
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
				for _, kind := range []string{"contracts", "features", "prices", "commitments"} {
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
