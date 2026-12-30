package contract

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/product"
	"github.com/flexprice/flexprice/internal/interfaces"
	productRepo "github.com/flexprice/flexprice/internal/repository/product"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

// storeProductService serves the two product reads the catalog uses from an in-memory store.
type storeProductService struct {
	interfaces.ProductService
	store   *testutil.InMemoryProductStore
	listErr error
}

func (s *storeProductService) GetProduct(ctx context.Context, id string, _ types.Expand) (*dto.ProductResponse, error) {
	p, err := s.store.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	return dto.NewProductResponse(p), nil
}

func (s *storeProductService) GetProducts(ctx context.Context, filter *productRepo.Filter) (*dto.ListProductsResponse, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	rows, err := s.store.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	return &dto.ListProductsResponse{Items: lo.Map(rows, func(p *product.Product, _ int) *dto.ProductResponse { return dto.NewProductResponse(p) })}, nil
}

// seedProducts gives "Platform Fee" an exact match, "API calls" a similar one and "Implementation Fee" none.
func seedProducts(t *testing.T, ctx context.Context, s *storeProductService) {
	t.Helper()
	rows := []struct {
		id, name, lookupKey string
		status              types.Status
	}{
		{"prod_platform", "Platform Fee", "platform_fee", types.StatusPublished},
		{"prod_platform_license", "Platform License Fee", "platform_license", types.StatusPublished},
		{"prod_api_overage", "API Calls Overage", "api_overage", types.StatusPublished},
		{"prod_impl_old", "Implementation Fee", "implementation", types.StatusArchived},
	}
	for _, r := range rows {
		require.NoError(t, s.store.Create(ctx, product.NewBuilder(nil).
			WithID(r.id).WithName(r.name).WithLookupKey(r.lookupKey).WithStatus(r.status).Build()))
	}
}

func TestProductCatalog_Match(t *testing.T) {
	products := []*dto.ProductResponse{
		{ID: "prod_platform", Name: "Platform Fee", LookupKey: "platform_fee"},
		{ID: "prod_platform_license", Name: "Platform License Fee", LookupKey: "platform_license"},
		{ID: "prod_seats", Name: "Seats", LookupKey: "user_seats"},
		{ID: "prod_support_a", Name: "Premium Support", LookupKey: "support_a"},
		{ID: "prod_support_b", Name: "premium-support", LookupKey: "support_b"},
	}
	tests := []struct {
		name        string
		charge      string
		wantStatus  types.ContractProductMatchStatus
		wantProduct string
		wantIDs     []string
		wantReasons []types.ContractProductMatchReason
	}{
		{"exact name, similar ranked after", "platform fee.", types.ContractProductMatchMatched, "prod_platform",
			[]string{"prod_platform", "prod_platform_license"}, []types.ContractProductMatchReason{types.ContractProductMatchReasonExactName, types.ContractProductMatchReasonSimilarName}},
		{"lookup key", "User Seats", types.ContractProductMatchMatched, "prod_seats",
			[]string{"prod_seats"}, []types.ContractProductMatchReason{types.ContractProductMatchReasonLookupKey}},
		{"similar only", "Platform Licence Fee", types.ContractProductMatchPossible, "",
			[]string{"prod_platform", "prod_platform_license"}, []types.ContractProductMatchReason{types.ContractProductMatchReasonSimilarName, types.ContractProductMatchReasonSimilarName}},
		{"two exact names", "Premium Support", types.ContractProductMatchPossible, "",
			[]string{"prod_support_a", "prod_support_b"}, []types.ContractProductMatchReason{types.ContractProductMatchReasonExactName, types.ContractProductMatchReasonExactName}},
		{"nothing close", "Implementation Fee", types.ContractProductMatchNew, "", []string{}, []types.ContractProductMatchReason{}},
		{"empty name", "  ", types.ContractProductMatchNew, "", []string{}, []types.ContractProductMatchReason{}},
	}
	catalog := newProductCatalog(nil)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := catalog.match(tt.charge, products)
			require.Equal(t, tt.wantStatus, got.Status)
			require.Equal(t, tt.wantProduct, got.ProductID)
			require.Equal(t, tt.wantIDs, lo.Map(got.Candidates, func(c dto.ContractProductCandidate, _ int) string { return c.ProductID }))
			require.Equal(t, tt.wantReasons, lo.Map(got.Candidates, func(c dto.ContractProductCandidate, _ int) types.ContractProductMatchReason { return c.Reason }))
		})
	}
}

func TestGetReview_ProductMatches(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	seedProducts(t, ctx, f.products)
	id := extractedContract(t, ctx, f)

	got, err := f.svc.GetReview(ctx, id)
	require.NoError(t, err)
	require.Len(t, got.ProductMatches, 3)
	require.Equal(t, types.ContractProductMatchMatched, got.ProductMatches["charges[0]"].Status)
	require.Equal(t, "prod_platform", got.ProductMatches["charges[0]"].ProductID)
	require.Equal(t, types.ContractProductMatchPossible, got.ProductMatches["charges[1]"].Status)
	require.Equal(t, "prod_api_overage", got.ProductMatches["charges[1]"].Candidates[0].ProductID)
	require.Equal(t, types.ContractProductMatchNew, got.ProductMatches["charges[2]"].Status, "an archived product is not suggested")
	require.Equal(t, map[string]dto.ContractReviewProduct{"charges[0]": existingPlatform, "charges[2]": newImplementation}, got.Products, "a possible match is not chosen")

	require.NoError(t, f.products.store.Create(ctx, product.NewBuilder(nil).
		WithID("prod_platform_new").WithName("Platform Fee").WithStatus(types.StatusPublished).Build()))
	got, err = f.svc.GetReview(ctx, id)
	require.NoError(t, err)
	require.NotContains(t, got.Products, "charges[0]", "a second product with the name leaves the choice to the reviewer")
}

func TestSaveReviewStep_ProductDecisions(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	seedProducts(t, ctx, f.products)
	id := extractedContract(t, ctx, f)
	before, err := f.svc.GetReview(ctx, id)
	require.NoError(t, err)

	decisions := map[string]dto.ContractReviewProduct{
		"charges[1]": {Choice: types.ContractReviewChoiceExisting, ProductID: "prod_api_overage"},
		"charges[2]": {Choice: types.ContractReviewChoiceNew},
	}
	got, err := f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepProducts, &dto.SaveContractReviewRequest{Products: decisions})
	require.NoError(t, err)
	want := map[string]dto.ContractReviewProduct{"charges[0]": existingPlatform, "charges[1]": decisions["charges[1]"], "charges[2]": decisions["charges[2]"]}
	require.Equal(t, want, got.Products, "the clear match stays beside the decisions")

	reloaded, err := f.svc.GetReview(ctx, id)
	require.NoError(t, err)
	require.Equal(t, got, reloaded)

	got, err = f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepProducts, &dto.SaveContractReviewRequest{Values: map[string]string{"charges[0].amount": "190000"}})
	require.NoError(t, err)
	require.Equal(t, want, got.Products, "omitting products keeps them")

	got, err = f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepProducts, &dto.SaveContractReviewRequest{Products: map[string]dto.ContractReviewProduct{}})
	require.NoError(t, err)
	require.Equal(t, before.Products, got.Products, "products replaces the whole map")

	require.NoError(t, f.products.store.Create(ctx, product.NewBuilder(nil).
		WithID("prod_onboarding").WithName("Onboarding Package").WithStatus(types.StatusPublished).Build()))
	got, err = f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepProducts, &dto.SaveContractReviewRequest{Products: map[string]dto.ContractReviewProduct{
		"charges[2]": {Choice: types.ContractReviewChoiceExisting, ProductID: "prod_onboarding"},
	}})
	require.NoError(t, err)
	require.Equal(t, "prod_onboarding", got.SuggestedPromises[2].ProductID)
	require.Equal(t, "Onboarding Package", got.SuggestedPromises[2].ProductName, "a chosen product no charge suggests still gives its name")
	require.Equal(t, "Implementation services", got.SuggestedPromises[2].Name)
}

func TestReview_ProductMatchReadsTheWholeCatalog(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	// The oldest product comes last in a newest-first read.
	require.NoError(t, f.products.store.Create(ctx, product.NewBuilder(nil).
		WithID("prod_platform").WithName("Platform Fee").WithStatus(types.StatusPublished).WithCreatedAt(created).Build()))
	for i := 1; i <= 1000; i++ {
		require.NoError(t, f.products.store.Create(ctx, product.NewBuilder(nil).
			WithID(fmt.Sprintf("prod_filler_%d", i)).WithName(fmt.Sprintf("Filler %d", i)).WithStatus(types.StatusPublished).
			WithCreatedAt(created.Add(time.Duration(i)*time.Minute)).Build()))
	}
	id := extractedContract(t, ctx, f)

	got, err := f.svc.GetReview(ctx, id)
	require.NoError(t, err)
	require.Equal(t, existingPlatform, got.Products["charges[0]"], "the 1,001st product is found")
	require.Equal(t, newImplementation, got.Products["charges[2]"])
}

func TestReview_ProductMatchFollowsTheEditedName(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	seedProducts(t, ctx, f.products)
	id := extractedContract(t, ctx, f)

	got, err := f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepProducts, &dto.SaveContractReviewRequest{Values: map[string]string{"charges[2].name": "Platform License Fee"}})
	require.NoError(t, err)
	require.Equal(t, types.ContractProductMatchMatched, got.ProductMatches["charges[2]"].Status)
	require.Equal(t, "prod_platform_license", got.ProductMatches["charges[2]"].ProductID)

	got, err = f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepProducts, &dto.SaveContractReviewRequest{Values: map[string]string{"charges[0].name": "Onboarding"}})
	require.NoError(t, err)
	require.NotContains(t, got.Products, "charges[0]", "a renamed charge loses the product its old name matched")
}

func TestReview_ProductMatchUnavailable(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	f.products.listErr = errors.New("products down")
	id := extractedContract(t, ctx, f)

	got, err := f.svc.GetReview(ctx, id)
	require.NoError(t, err, "a failed product lookup does not fail the review")
	require.Empty(t, got.Products, "nothing is chosen while the products can't be read")
	for _, m := range got.ProductMatches {
		require.Equal(t, types.ContractProductMatchUnavailable, m.Status)
		require.Empty(t, m.Candidates)
	}
}
