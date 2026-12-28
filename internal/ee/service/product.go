package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/commitment"
	"github.com/flexprice/flexprice/internal/domain/product"
	contractsvc "github.com/flexprice/flexprice/internal/ee/service/contract"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	contractRepo "github.com/flexprice/flexprice/internal/repository/contract"
	productRepo "github.com/flexprice/flexprice/internal/repository/product"
	"github.com/flexprice/flexprice/internal/types"
)

// productReferencesLimit is the page size of each list in a product's references.
const productReferencesLimit = 20

type ProductService = interfaces.ProductService

type productService struct {
	ServiceParams
}

func NewProductService(params ServiceParams) ProductService {
	return &productService{ServiceParams: params}
}

func (s *productService) CreateProduct(ctx context.Context, req dto.CreateProductRequest) (*dto.ProductResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	p := req.ToProduct()
	if err := s.ProductRepo.Create(ctx, p); err != nil {
		return nil, err
	}
	return dto.NewProductResponse(p), nil
}

func (s *productService) GetProduct(ctx context.Context, id string, expand types.Expand) (*dto.ProductResponse, error) {
	if err := expand.Validate(types.ExpandConfig{AllowedFields: []types.ExpandableField{types.ExpandReferences}}); err != nil {
		return nil, err
	}

	p, err := s.ProductRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}

	resp := dto.NewProductResponse(p)
	if !expand.Has(types.ExpandReferences) {
		return resp, nil
	}

	features, prices, commitments, contracts := productUsageFilters([]string{id})
	resp.References, err = s.productReferences(ctx, features, prices, commitments, contracts)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func (s *productService) GetProducts(ctx context.Context, filter *productRepo.Filter) (*dto.ListProductsResponse, error) {
	if filter == nil {
		filter = productRepo.NewFilter()
	}
	if err := filter.Validate(); err != nil {
		return nil, err
	}
	expand := filter.GetExpand()
	if err := expand.Validate(types.ExpandConfig{AllowedFields: []types.ExpandableField{types.ExpandReferenceCounts}}); err != nil {
		return nil, err
	}

	products, err := s.ProductRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	count := len(products)
	if !filter.IsUnlimited() {
		count, err = s.ProductRepo.Count(ctx, filter)
		if err != nil {
			return nil, err
		}
	}

	items := lo.Map(products, func(p *product.Product, _ int) *dto.ProductResponse { return dto.NewProductResponse(p) })
	if expand.Has(types.ExpandReferenceCounts) && len(items) > 0 {
		if err := s.setReferenceCounts(ctx, items); err != nil {
			return nil, err
		}
	}

	return &dto.ListProductsResponse{
		Items:      items,
		Pagination: types.NewPaginationResponse(count, filter.GetLimit(), filter.GetOffset()),
	}, nil
}

// productUsageFilters are the searches that define what uses any of the products: published features,
// current prices that are not overrides, commitments, and contracts with an obligation on the product.
// Each asks for its first productReferencesLimit rows.
func productUsageFilters(productIDs []string) (*types.FeatureFilter, *types.PriceFilter, *commitment.Filter, *contractRepo.Filter) {
	features := types.NewDefaultFeatureFilter()
	features.ProductIDs = productIDs
	features.Status = lo.ToPtr(types.StatusPublished)
	features.Limit = lo.ToPtr(productReferencesLimit)

	prices := types.NewPriceFilter()
	prices.ProductIDs = productIDs
	prices.ExcludeOverrides = true
	prices.Limit = lo.ToPtr(productReferencesLimit)

	commitments := commitment.NewDefaultFilter()
	commitments.ProductIDs = productIDs
	commitments.Limit = lo.ToPtr(productReferencesLimit)

	contracts := contractRepo.NewFilter()
	contracts.ProductIDs = productIDs
	contracts.Limit = lo.ToPtr(productReferencesLimit)

	return features, prices, commitments, contracts
}

// productReferences runs the four searches and returns the page and total of each. A plan or add-on
// price carries the number of subscription overrides made from it.
func (s *productService) productReferences(
	ctx context.Context,
	features *types.FeatureFilter,
	prices *types.PriceFilter,
	commitments *commitment.Filter,
	contracts *contractRepo.Filter,
) (*dto.ProductReferences, error) {
	featureList, err := NewFeatureService(s.ServiceParams).GetFeatures(ctx, features)
	if err != nil {
		return nil, err
	}

	prices.Expand = lo.ToPtr(string(types.ExpandPlan) + "," + string(types.ExpandAddons))
	priceList, err := NewPriceService(s.ServiceParams).GetPrices(ctx, prices)
	if err != nil {
		return nil, err
	}

	commitmentList, err := NewCommitmentService(s.ServiceParams).List(ctx, commitments)
	if err != nil {
		return nil, err
	}

	contractList, err := contractsvc.NewContractService(s.ContractRepo).GetContracts(ctx, contracts)
	if err != nil {
		return nil, err
	}

	// A subscription-only price that was edited also has a child on a subscription; that child is not an override.
	catalogPrices := lo.Filter(priceList.Items, func(p *dto.PriceResponse, _ int) bool {
		return p.EntityType == types.PRICE_ENTITY_TYPE_PLAN || p.EntityType == types.PRICE_ENTITY_TYPE_ADDON
	})
	if len(catalogPrices) > 0 {
		overrides := types.NewNoLimitPriceFilter()
		overrides.EntityType = lo.ToPtr(types.PRICE_ENTITY_TYPE_SUBSCRIPTION)
		overrides.Filters = []*types.FilterCondition{{
			Field:    lo.ToPtr("parent_price_id"),
			Operator: lo.ToPtr(types.IN),
			DataType: lo.ToPtr(types.DataTypeArray),
			// An override's parent is the first version of the price, whichever version it was made from.
			Value: &types.Value{Array: lo.Map(catalogPrices, func(p *dto.PriceResponse, _ int) string {
				return p.GetRootPriceID()
			})},
		}}

		overridesByRoot, err := s.PriceRepo.CountBy(ctx, overrides, "parent_price_id")
		if err != nil {
			return nil, err
		}

		for _, p := range catalogPrices {
			if count := overridesByRoot[p.GetRootPriceID()]; count > 0 {
				p.OverrideCount = lo.ToPtr(count)
			}
		}
	}

	return &dto.ProductReferences{
		Contracts:   contractList,
		Features:    featureList,
		Prices:      priceList,
		Commitments: commitmentList,
	}, nil
}

// setReferenceCounts fills the counts of every product with one grouped query per kind.
func (s *productService) setReferenceCounts(ctx context.Context, items []*dto.ProductResponse) error {
	productIDs := lo.Map(items, func(p *dto.ProductResponse, _ int) string { return p.ID })
	features, prices, commitments, contracts := productUsageFilters(productIDs)

	featureCounts, err := s.FeatureRepo.CountBy(ctx, features, "product_id")
	if err != nil {
		return err
	}

	priceCounts, err := s.PriceRepo.CountBy(ctx, prices, "product_id")
	if err != nil {
		return err
	}

	commitmentCounts, err := s.CommitmentRepo.CountBy(ctx, commitments, "product_id")
	if err != nil {
		return err
	}

	contractCounts, err := s.ContractRepo.CountByProduct(ctx, contracts)
	if err != nil {
		return err
	}

	for _, item := range items {
		item.ReferenceCounts = &dto.ProductReferenceCounts{
			Contracts:   contractCounts[item.ID],
			Features:    featureCounts[item.ID],
			Prices:      priceCounts[item.ID],
			Commitments: commitmentCounts[item.ID],
		}
	}
	return nil
}

func (s *productService) UpdateProduct(ctx context.Context, id string, req dto.UpdateProductRequest) (*dto.ProductResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	existing, err := s.ProductRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}

	b := product.NewBuilder(existing).WithUpdatedAt(clock.Now())
	if req.Name != nil {
		b.WithName(*req.Name)
	}
	if req.Description != nil {
		b.WithDescription(*req.Description)
	}
	updated := b.Build()

	if err := s.ProductRepo.Update(ctx, updated); err != nil {
		return nil, err
	}
	return dto.NewProductResponse(updated), nil
}

// DeleteProduct archives a product that nothing uses.
func (s *productService) DeleteProduct(ctx context.Context, id string) error {
	if _, err := s.ProductRepo.GetByID(ctx, id); err != nil {
		return err
	}

	// An ended or cancelled contract keeps its product for good, and so do the charges of any contract's
	// subscription, so neither may block: the product could never be archived.
	features, prices, commitments, contracts := productUsageFilters([]string{id})
	prices.ExcludeContractCharges = true
	commitments.ExcludeContractCharges = true
	contracts.ContractStatuses = []types.ContractStatus{types.ContractStatusDraft, types.ContractStatusActive}

	references, err := s.productReferences(ctx, features, prices, commitments, contracts)
	if err != nil {
		return err
	}

	inUse := references.Contracts.Pagination.Total+references.Features.Pagination.Total+
		references.Prices.Pagination.Total+references.Commitments.Pagination.Total > 0
	if inUse {
		return ierr.NewError("product is still in use").
			WithHint("This product is still in use").
			WithReportableDetails(map[string]interface{}{
				"product_id": id,
				"references": references,
			}).
			Mark(ierr.ErrValidation)
	}

	return s.ProductRepo.Delete(ctx, id)
}

// ValidateProduct reads an unknown, archived or other-environment product as not found.
func (s *productService) ValidateProduct(ctx context.Context, productID string) error {
	p, err := s.ProductRepo.GetByID(ctx, productID)
	if err != nil && !ierr.IsNotFound(err) {
		return err
	}
	if p == nil || p.Status() != types.StatusPublished {
		return ierr.NewError("product not found").
			WithHint("Product not found").
			WithReportableDetails(map[string]any{"product_id": productID}).
			Mark(ierr.ErrValidation)
	}
	return nil
}
