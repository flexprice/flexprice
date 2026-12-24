package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/commitment"
	"github.com/flexprice/flexprice/internal/domain/product"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	contractRepo "github.com/flexprice/flexprice/internal/repository/contract"
	productRepo "github.com/flexprice/flexprice/internal/repository/product"
	"github.com/flexprice/flexprice/internal/types"
)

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

func (s *productService) GetProduct(ctx context.Context, id string) (*dto.ProductResponse, error) {
	p, err := s.ProductRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	return dto.NewProductResponse(p), nil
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
func productUsageFilters(productIDs []string) (*types.FeatureFilter, *types.PriceFilter, *commitment.Filter, *contractRepo.Filter) {
	features := types.NewDefaultFeatureFilter()
	features.ProductIDs = productIDs
	features.Status = lo.ToPtr(types.StatusPublished)

	prices := types.NewPriceFilter()
	prices.ProductIDs = productIDs
	prices.ExcludeOverrides = true

	commitments := commitment.NewDefaultFilter()
	commitments.ProductIDs = productIDs

	contracts := contractRepo.NewFilter()
	contracts.ProductIDs = productIDs

	return features, prices, commitments, contracts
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

// DeleteProduct archives a product that no published price or feature references.
func (s *productService) DeleteProduct(ctx context.Context, id string) error {
	if _, err := s.ProductRepo.GetByID(ctx, id); err != nil {
		return err
	}

	filter := types.NewNoLimitPriceFilter()
	filter.ProductIDs = []string{id}
	filter.AllowExpiredPrices = true
	count, err := s.PriceRepo.Count(ctx, filter)
	if err != nil {
		return err
	}
	if count > 0 {
		return ierr.NewError("product is referenced by prices").
			WithHint("Delete every price that references this product before deleting it").
			WithReportableDetails(map[string]interface{}{
				"product_id":  id,
				"price_count": count,
			}).
			Mark(ierr.ErrValidation)
	}

	featureFilter := types.NewNoLimitFeatureFilter()
	featureFilter.ProductIDs = []string{id}
	featureFilter.Status = lo.ToPtr(types.StatusPublished)
	featureCount, err := s.FeatureRepo.Count(ctx, featureFilter)
	if err != nil {
		return err
	}
	if featureCount > 0 {
		return ierr.NewError("product is referenced by features").
			WithHint("Delete every feature that references this product before deleting it").
			WithReportableDetails(map[string]interface{}{
				"product_id":    id,
				"feature_count": featureCount,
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
