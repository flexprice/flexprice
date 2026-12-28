package service

import (
	"context"
	"slices"
	"strings"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/commitment"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/product"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	contractsvc "github.com/flexprice/flexprice/internal/ee/service/contract"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/postgres"
	contractRepo "github.com/flexprice/flexprice/internal/repository/contract"
	productRepo "github.com/flexprice/flexprice/internal/repository/product"
	"github.com/flexprice/flexprice/internal/temporal/models"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/types"
)

// productReferencesLimit is the page size of each list in a product's references.
const productReferencesLimit = 20

const (
	productMoveBatchSize        = 500
	productMoveInvoiceBatchSize = 100
	productMovePreviewIDs       = 100
)

var productTemporalService = temporalservice.GetGlobalTemporalService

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
// current prices that are not overrides, commitments, and contracts with an obligation on the product. Prices of a
// contract's subscription are left out: the contract stands for them.
// Each asks for its first productReferencesLimit rows.
func productUsageFilters(productIDs []string) (*types.FeatureFilter, *types.PriceFilter, *commitment.Filter, *contractRepo.Filter) {
	features := types.NewDefaultFeatureFilter()
	features.ProductIDs = productIDs
	features.Status = lo.ToPtr(types.StatusPublished)
	features.Limit = lo.ToPtr(productReferencesLimit)

	prices := types.NewPriceFilter()
	prices.ProductIDs = productIDs
	prices.ExcludeOverrides = true
	prices.ExcludeContractCharges = true
	prices.ExcludeCostsheets = true
	prices.Limit = lo.ToPtr(productReferencesLimit)

	commitments := commitment.NewDefaultFilter()
	commitments.ProductIDs = productIDs
	commitments.Limit = lo.ToPtr(productReferencesLimit)

	contracts := contractRepo.NewFilter()
	contracts.ProductIDs = productIDs
	contracts.Limit = lo.ToPtr(productReferencesLimit)

	return features, prices, commitments, contracts
}

// productReferences runs the searches, prices once per kind of price, and returns the page and total of each.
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

	prices.Expand = lo.ToPtr(strings.Join([]string{
		string(types.ExpandPlan), string(types.ExpandAddons), string(types.ExpandOverrideCount),
	}, ","))
	pricesByType := map[types.PriceEntityType]*dto.ListPricesResponse{}
	for _, entityType := range []types.PriceEntityType{
		types.PRICE_ENTITY_TYPE_PLAN, types.PRICE_ENTITY_TYPE_ADDON, types.PRICE_ENTITY_TYPE_SUBSCRIPTION,
	} {
		prices.EntityType = lo.ToPtr(entityType)
		pricesByType[entityType], err = NewPriceService(s.ServiceParams).GetPrices(ctx, prices)
		if err != nil {
			return nil, err
		}
	}

	commitmentList, err := NewCommitmentService(s.ServiceParams).List(ctx, commitments)
	if err != nil {
		return nil, err
	}

	contractList, err := contractsvc.NewContractService(s.ContractRepo).GetContracts(ctx, contracts)
	if err != nil {
		return nil, err
	}

	return &dto.ProductReferences{
		Contracts:          contractList,
		Features:           featureList,
		PlanPrices:         pricesByType[types.PRICE_ENTITY_TYPE_PLAN],
		AddonPrices:        pricesByType[types.PRICE_ENTITY_TYPE_ADDON],
		SubscriptionPrices: pricesByType[types.PRICE_ENTITY_TYPE_SUBSCRIPTION],
		Commitments:        commitmentList,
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

func (s *productService) UpdateProduct(ctx context.Context, req dto.UpdateProductRequest) (*dto.ProductResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	existing, err := s.ProductRepo.GetByID(ctx, req.ProductID)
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
	commitments.ExcludeContractCharges = true
	contracts.ContractStatuses = []types.ContractStatus{types.ContractStatusDraft, types.ContractStatusActive}

	references, err := s.productReferences(ctx, features, prices, commitments, contracts)
	if err != nil {
		return err
	}

	inUse := references.Contracts.Pagination.Total+references.Features.Pagination.Total+
		references.PlanPrices.Pagination.Total+references.AddonPrices.Pagination.Total+
		references.SubscriptionPrices.Pagination.Total+references.Commitments.Pagination.Total > 0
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

func (s *productService) AssignProduct(ctx context.Context, req dto.ProductItemsRequest) (*dto.ProductItemsResponse, error) {
	in := models.ProductMoveWorkflowInput{
		ProductID:     req.ProductID,
		FeatureIDs:    lo.Uniq(req.FeatureIDs),
		PriceIDs:      lo.Uniq(req.PriceIDs),
		CommitmentIDs: lo.Uniq(req.CommitmentIDs),
	}
	products, err := s.itemProducts(ctx, in)
	if err != nil {
		return nil, err
	}

	var assigned []string
	for id, current := range products {
		if current != "" {
			assigned = append(assigned, id)
		}
	}
	if len(assigned) > 0 {
		return nil, ierr.NewError("item already has a product").
			WithHint("This item already has a product. Use change product instead.").
			WithReportableDetails(map[string]any{"item_ids": assigned}).
			Mark(ierr.ErrValidation)
	}
	return s.setProduct(ctx, in, req.Preview)
}

func (s *productService) ChangeProduct(ctx context.Context, req dto.ProductItemsRequest) (*dto.ProductItemsResponse, error) {
	itemIDs := slices.Concat(req.FeatureIDs, req.PriceIDs, req.CommitmentIDs)
	if len(itemIDs) != 1 {
		return nil, ierr.NewError("change product takes one item").
			WithHint("Change the product of one feature, price or commitment at a time.").
			Mark(ierr.ErrValidation)
	}

	in := models.ProductMoveWorkflowInput{
		ProductID:     req.ProductID,
		ChangedItemID: itemIDs[0],
		FeatureIDs:    req.FeatureIDs,
		PriceIDs:      req.PriceIDs,
		CommitmentIDs: req.CommitmentIDs,
	}
	products, err := s.itemProducts(ctx, in)
	if err != nil {
		return nil, err
	}

	in.FromProductID = products[in.ChangedItemID]
	if in.FromProductID == "" {
		return nil, ierr.NewError("item has no product to change").
			WithHint("This item has no product yet. Use assign product instead.").
			WithReportableDetails(map[string]any{"item_id": in.ChangedItemID}).
			Mark(ierr.ErrValidation)
	}
	return s.setProduct(ctx, in, req.Preview)
}

// itemProducts returns the current product of each item, "" for an item with none.
func (s *productService) itemProducts(ctx context.Context, in models.ProductMoveWorkflowInput) (map[string]string, error) {
	// A read replica can still show the product an item had before its last change.
	ctx = types.WithForceWriter(ctx)
	products := map[string]string{}

	for _, ids := range lo.Chunk(in.FeatureIDs, productMoveBatchSize) {
		// ListByIDs can return the product a feature had before a change saved on another server.
		filter := types.NewNoLimitFeatureFilter()
		filter.FeatureIDs = ids
		features, err := s.FeatureRepo.List(ctx, filter)
		if err != nil {
			return nil, err
		}
		for _, f := range features {
			products[f.ID] = f.ProductID
		}
	}

	for _, ids := range lo.Chunk(in.PriceIDs, productMoveBatchSize) {
		prices, err := s.PriceRepo.ListByIDs(ctx, ids)
		if err != nil {
			return nil, err
		}
		for _, p := range prices {
			products[p.ID] = p.ProductID
		}
	}

	for _, ids := range lo.Chunk(in.CommitmentIDs, productMoveBatchSize) {
		filter := commitment.NewNoLimitFilter()
		filter.IDs = ids
		commitments, err := s.CommitmentRepo.List(ctx, filter)
		if err != nil {
			return nil, err
		}
		for _, c := range commitments {
			products[c.ID] = lo.FromPtr(c.ProductID)
		}
	}

	for _, id := range slices.Concat(in.FeatureIDs, in.PriceIDs, in.CommitmentIDs) {
		if _, ok := products[id]; !ok {
			return nil, ierr.NewError("item not found").
				WithHintf("Item with ID %s was not found", id).
				WithReportableDetails(map[string]any{"item_id": id}).
				Mark(ierr.ErrNotFound)
		}
	}
	return products, nil
}

// pricesToMove returns, for each feature and price in the input, the prices that follow it: the versions and
// overrides of a price, and a feature's prices that are on its old product, the new one or none. The second result is the
// prices left out because a contract uses them.
func (s *productService) pricesToMove(ctx context.Context, in models.ProductMoveWorkflowInput) (map[string][]*price.Price, []*price.Price, error) {
	ctx = types.WithForceWriter(ctx)
	pricesByItem := map[string][]*price.Price{}

	for _, ids := range lo.Chunk(in.FeatureIDs, productMoveBatchSize) {
		features, err := s.FeatureRepo.ListByIDs(ctx, ids)
		if err != nil {
			return nil, nil, err
		}
		featureByMeter := map[string]string{}
		for _, f := range features {
			if f.MeterID != "" {
				featureByMeter[f.MeterID] = f.ID
			}
		}
		if len(featureByMeter) == 0 {
			continue
		}

		filter := types.NewNoLimitPriceFilter()
		filter.AllowExpiredPrices = true
		filter.MeterIDs = lo.Keys(featureByMeter)
		prices, err := s.PriceRepo.List(ctx, filter)
		if err != nil {
			return nil, nil, err
		}
		for _, p := range prices {
			if lo.Contains([]string{"", in.FromProductID, in.ProductID}, p.ProductID) {
				featureID := featureByMeter[p.MeterID]
				pricesByItem[featureID] = append(pricesByItem[featureID], p)
			}
		}
	}

	for _, ids := range lo.Chunk(in.PriceIDs, productMoveBatchSize) {
		versionsByItem, err := s.versionsAndOverrides(ctx, ids)
		if err != nil {
			return nil, nil, err
		}
		pricesByItem = lo.Assign(pricesByItem, versionsByItem)
	}
	return s.withoutContractPrices(ctx, in, pricesByItem)
}

// versionsAndOverrides returns every version and override of each price. For an override it returns only the override
// and its own versions, so its plan price and the other overrides stay.
func (s *productService) versionsAndOverrides(ctx context.Context, priceIDs []string) (map[string][]*price.Price, error) {
	requested, err := s.PriceRepo.ListByIDs(ctx, priceIDs)
	if err != nil {
		return nil, err
	}
	requestedByRoot := lo.GroupBy(requested, func(p *price.Price) string { return p.GetRootPriceID() })

	roots, err := s.PriceRepo.ListByIDs(ctx, lo.Keys(requestedByRoot))
	if err != nil {
		return nil, err
	}
	filter := types.NewNoLimitPriceFilter()
	filter.AllowExpiredPrices = true
	filter.ParentPriceIDs = lo.Keys(requestedByRoot)
	children, err := s.PriceRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	rootsByID := lo.KeyBy(roots, func(p *price.Price) string { return p.ID })
	pricesByItem := map[string][]*price.Price{}
	for _, p := range append(children, roots...) {
		for _, item := range requestedByRoot[p.GetRootPriceID()] {
			root := rootsByID[item.GetRootPriceID()]
			isOverride := root == nil || root.EntityID != item.EntityID
			if isOverride && p.EntityID != item.EntityID {
				continue
			}
			pricesByItem[item.ID] = append(pricesByItem[item.ID], p)
		}
	}
	return pricesByItem, nil
}

// withoutContractPrices takes out the prices a contract uses and returns them apart. A contract's revenue finds its
// performance obligation by the product of the price, so that product can't change. A requested price that a contract
// bills itself stays in, for itemsInContract to refuse.
func (s *productService) withoutContractPrices(
	ctx context.Context,
	in models.ProductMoveWorkflowInput,
	pricesByItem map[string][]*price.Price,
) (map[string][]*price.Price, []*price.Price, error) {
	ctx = types.WithForceWriter(ctx)
	contractPriceIDs, err := s.ContractRepo.ListPriceIDs(ctx)
	if err != nil {
		return nil, nil, err
	}
	usedByContract := lo.Keyify(contractPriceIDs)

	var kept []*price.Price
	for itemID, prices := range pricesByItem {
		requested, _ := lo.Find(prices, func(p *price.Price) bool { return p.ID == itemID })
		var moving []*price.Price
		for _, p := range prices {
			_, used := usedByContract[p.ID]
			isOwnVersion := requested != nil && requested.EntityID == p.EntityID
			if used && !isOwnVersion && p.ProductID != in.ProductID {
				kept = append(kept, p)
			} else {
				moving = append(moving, p)
			}
		}
		pricesByItem[itemID] = moving
	}
	return pricesByItem, kept, nil
}

// itemsInContract returns the items that would move a charge a contract uses. A contract's revenue finds its performance
// obligation by the product of the price, so that product can't change.
func (s *productService) itemsInContract(ctx context.Context, in models.ProductMoveWorkflowInput, pricesByItem map[string][]*price.Price) ([]string, error) {
	ctx = types.WithForceWriter(ctx)
	contractPriceIDs, err := s.ContractRepo.ListPriceIDs(ctx)
	if err != nil {
		return nil, err
	}
	usedByContract := lo.Keyify(contractPriceIDs)

	var itemIDs []string
	for itemID, prices := range pricesByItem {
		for _, p := range prices {
			if _, used := usedByContract[p.ID]; used && p.ProductID != in.ProductID {
				itemIDs = append(itemIDs, itemID)
				break
			}
		}
	}

	if len(in.CommitmentIDs) > 0 {
		filter := commitment.NewNoLimitFilter()
		filter.IDs = in.CommitmentIDs
		filter.ExcludeContractCharges = true
		outside, err := s.CommitmentRepo.List(ctx, filter)
		if err != nil {
			return nil, err
		}
		outsideIDs := lo.Map(outside, func(c *commitment.Commitment, _ int) string { return c.ID })
		itemIDs = append(itemIDs, lo.Without(in.CommitmentIDs, outsideIDs...)...)
	}
	return itemIDs, nil
}

// setProduct checks the items, then saves the product on them and starts the run, or for a preview returns what the
// run would move.
func (s *productService) setProduct(ctx context.Context, in models.ProductMoveWorkflowInput, preview bool) (*dto.ProductItemsResponse, error) {
	if err := s.ValidateProduct(ctx, in.ProductID); err != nil {
		return nil, err
	}

	pricesByItem, kept, err := s.pricesToMove(ctx, in)
	if err != nil {
		return nil, err
	}
	inContract, err := s.itemsInContract(ctx, in, pricesByItem)
	if err != nil {
		return nil, err
	}
	if len(inContract) > 0 {
		return nil, ierr.NewError("charge is in a contract").
			WithHint("This charge is in a contract, so its product can't change.").
			WithReportableDetails(map[string]any{"item_ids": inContract}).
			Mark(ierr.ErrValidation)
	}

	if preview {
		movements, err := s.productMovements(ctx, in, pricesByItem, kept)
		if err != nil {
			return nil, err
		}
		return &dto.ProductItemsResponse{Movements: movements}, nil
	}

	temporalSvc := productTemporalService()
	if temporalSvc == nil {
		return nil, ierr.NewError("temporal service not initialized").
			WithHint("Product changes are not available right now").
			Mark(ierr.ErrInternal)
	}

	resp := &dto.ProductItemsResponse{}
	err = s.DB.WithTx(ctx, func(ctx context.Context) error {
		for _, ids := range lo.Chunk(in.FeatureIDs, productMoveBatchSize) {
			if err := s.FeatureRepo.SetProduct(ctx, ids, in.ProductID); err != nil {
				return err
			}
		}
		for _, ids := range lo.Chunk(in.PriceIDs, productMoveBatchSize) {
			if err := s.PriceRepo.SetProduct(ctx, ids, in.ProductID); err != nil {
				return err
			}
		}
		for _, id := range in.CommitmentIDs {
			if err := NewCommitmentService(s.ServiceParams).SetProduct(ctx, id, in.ProductID); err != nil {
				return err
			}
		}

		// Started inside the transaction, so an item whose last change is still running keeps its product.
		run, err := temporalSvc.ExecuteWorkflow(ctx, types.TemporalProductMoveWorkflow, in)
		if err != nil {
			return err
		}
		resp.WorkflowID = run.GetID()
		return nil
	})
	if err != nil {
		return nil, err
	}
	return resp, nil
}

// productMovements lists what the run would move, with the queries the run uses.
func (s *productService) productMovements(
	ctx context.Context,
	in models.ProductMoveWorkflowInput,
	pricesByItem map[string][]*price.Price,
	kept []*price.Price,
) (*dto.ProductMovements, error) {
	pricesByID := map[string]*price.Price{}
	for _, prices := range pricesByItem {
		for _, p := range prices {
			pricesByID[p.ID] = p
		}
	}

	now := clock.Now()
	var moving []*price.Price
	var priceIDs, overrideIDs []string
	for id, p := range pricesByID {
		if p.ProductID == in.ProductID || p.EntityType == types.PRICE_ENTITY_TYPE_COSTSHEET {
			continue
		}
		// A subscription can still bill a price that has ended for new ones.
		moving = append(moving, p)
		if p.EndDate != nil && !p.EndDate.After(now) {
			continue
		}
		// The later versions of a subscription-only price have a parent too, on the same subscription.
		parent := pricesByID[p.ParentPriceID]
		if p.EntityType == types.PRICE_ENTITY_TYPE_SUBSCRIPTION && p.ParentPriceID != "" && (parent == nil || parent.EntityID != p.EntityID) {
			overrideIDs = append(overrideIDs, id)
		} else {
			priceIDs = append(priceIDs, id)
		}
	}

	keptIDs := lo.Map(kept, func(p *price.Price, _ int) string { return p.ID })

	var invoiceIDs []string
	for _, ids := range lo.Chunk(lo.Keys(pricesByID), productMoveBatchSize) {
		found, err := s.InvoiceLineItemRepo.ListInvoicesNotOnProduct(ctx, &types.InvoiceLineItemFilter{PriceIDs: ids}, in.ProductID)
		if err != nil {
			return nil, err
		}
		invoiceIDs = append(invoiceIDs, found...)
	}
	if len(in.CommitmentIDs) > 0 {
		found, err := s.InvoiceLineItemRepo.ListInvoicesNotOnProduct(ctx, &types.InvoiceLineItemFilter{CommitmentIDs: in.CommitmentIDs}, in.ProductID)
		if err != nil {
			return nil, err
		}
		invoiceIDs = append(invoiceIDs, found...)
	}

	idsByStatus := map[types.InvoiceStatus][]string{}
	for _, ids := range lo.Chunk(lo.Uniq(invoiceIDs), productMoveBatchSize) {
		filter := types.NewNoLimitInvoiceFilter()
		filter.InvoiceIDs = ids
		filter.SkipLineItems = true
		invoices, err := s.InvoiceRepo.List(ctx, filter)
		if err != nil {
			return nil, err
		}
		for _, inv := range invoices {
			idsByStatus[inv.InvoiceStatus] = append(idsByStatus[inv.InvoiceStatus], inv.ID)
		}
	}

	subscriptionIDs, err := s.activeSubscriptionIDs(ctx, moving, in.CommitmentIDs)
	if err != nil {
		return nil, err
	}

	firstIDs := func(ids []string) dto.ProductMovementItems {
		slices.Sort(ids)
		return dto.ProductMovementItems{Total: len(ids), IDs: append([]string{}, ids[:min(len(ids), productMovePreviewIDs)]...)}
	}
	return &dto.ProductMovements{
		Prices:              firstIDs(priceIDs),
		Overrides:           firstIDs(overrideIDs),
		DraftInvoices:       firstIDs(idsByStatus[types.InvoiceStatusDraft]),
		FinalizedInvoices:   firstIDs(idsByStatus[types.InvoiceStatusFinalized]),
		ActiveSubscriptions: firstIDs(subscriptionIDs),
		KeptContractPrices:  firstIDs(lo.Uniq(keptIDs)),
	}, nil
}

// activeSubscriptionIDs returns the active and trialing subscriptions that bill any of the prices or commitments.
func (s *productService) activeSubscriptionIDs(ctx context.Context, prices []*price.Price, commitmentIDs []string) ([]string, error) {
	now := clock.Now()
	var subscriptionIDs []string
	addBilled := func(priceIDs, ofSubscriptions []string) error {
		filter := types.NewNoLimitSubscriptionLineItemFilter()
		filter.PriceIDs = priceIDs
		filter.SubscriptionIDs = ofSubscriptions
		filter.ActiveFilter = true
		filter.CurrentPeriodStart = &now
		lineItems, err := s.SubscriptionLineItemRepo.List(ctx, filter)
		if err != nil {
			return err
		}
		for _, item := range lineItems {
			subscriptionIDs = append(subscriptionIDs, item.SubscriptionID)
		}
		return nil
	}

	var planPriceIDs, otherPriceIDs []string
	for _, p := range prices {
		if p.EntityType == types.PRICE_ENTITY_TYPE_PLAN {
			planPriceIDs = append(planPriceIDs, p.ID)
		} else {
			otherPriceIDs = append(otherPriceIDs, p.ID)
		}
	}
	for _, ids := range lo.Chunk(otherPriceIDs, productMoveBatchSize) {
		if err := addBilled(ids, nil); err != nil {
			return nil, err
		}
	}

	// A line item search covers at most MaxSubscriptionsPerProjection subscriptions that follow their plan's prices, so
	// a plan price is searched one page of its subscriptions at a time.
	for _, priceID := range planPriceIDs {
		cursor := ""
		for {
			page, err := s.SubRepo.ListIDsForARRScope(ctx, types.ARRComputeScopePrice, priceID, cursor, types.MaxSubscriptionsPerProjection)
			if err != nil {
				return nil, err
			}
			if len(page) == 0 {
				break
			}
			if err := addBilled([]string{priceID}, page); err != nil {
				return nil, err
			}
			cursor = page[len(page)-1]
		}
	}

	if len(commitmentIDs) > 0 {
		filter := commitment.NewNoLimitFilter()
		filter.IDs = commitmentIDs
		commitments, err := s.CommitmentRepo.List(ctx, filter)
		if err != nil {
			return nil, err
		}
		ofCommitments := lo.Map(commitments, func(c *commitment.Commitment, _ int) string { return c.SubscriptionID })
		subscriptionIDs = append(subscriptionIDs, ofCommitments...)
	}

	var active []string
	for _, ids := range lo.Chunk(lo.Uniq(subscriptionIDs), productMoveBatchSize) {
		filter := types.NewNoLimitSubscriptionFilter()
		filter.SubscriptionIDs = ids
		filter.SubscriptionStatus = []types.SubscriptionStatus{types.SubscriptionStatusActive, types.SubscriptionStatusTrialing}
		subscriptions, err := s.SubRepo.List(ctx, filter)
		if err != nil {
			return nil, err
		}
		activeIDs := lo.Map(subscriptions, func(sub *subscription.Subscription, _ int) string { return sub.ID })
		active = append(active, activeIDs...)
	}
	return active, nil
}

func (s *productService) MoveProduct(ctx context.Context, in models.ProductMoveWorkflowInput) error {
	products, err := s.itemProducts(ctx, in)
	if err != nil {
		return err
	}
	pricesByItem, _, err := s.pricesToMove(ctx, in)
	if err != nil {
		return err
	}

	// The run can start before the request commits, so an item may still show its old product. Any other product means it
	// was changed again since, and that change has its own run.
	expected := []string{"", in.FromProductID, in.ProductID}

	var priceIDs, outdated []string
	for itemID, prices := range pricesByItem {
		if !lo.Contains(expected, products[itemID]) {
			continue
		}
		for _, p := range prices {
			priceIDs = append(priceIDs, p.ID)
			if p.ProductID != in.ProductID {
				outdated = append(outdated, p.ID)
			}
		}
	}
	for _, ids := range lo.Chunk(outdated, productMoveBatchSize) {
		if err := s.PriceRepo.SetProduct(ctx, ids, in.ProductID); err != nil {
			return err
		}
	}
	for _, id := range lo.Uniq(priceIDs) {
		if err := s.moveInvoices(ctx, types.InvoiceLineItemFilter{PriceIDs: []string{id}}, in.ProductID); err != nil {
			return err
		}
	}

	for _, id := range in.CommitmentIDs {
		if !lo.Contains(expected, products[id]) {
			continue
		}
		if products[id] != in.ProductID {
			if err := NewCommitmentService(s.ServiceParams).SetProduct(ctx, id, in.ProductID); err != nil {
				return err
			}
		}
		if err := s.moveInvoices(ctx, types.InvoiceLineItemFilter{CommitmentIDs: []string{id}}, in.ProductID); err != nil {
			return err
		}
	}
	return nil
}

// moveInvoices moves the past invoice lines of the filter's one price or commitment, a batch of invoices at a time.
func (s *productService) moveInvoices(ctx context.Context, filter types.InvoiceLineItemFilter, productID string) error {
	invoiceIDs, err := s.InvoiceLineItemRepo.ListInvoicesNotOnProduct(ctx, &filter, productID)
	if err != nil {
		return err
	}

	// Every batch locks in the same order, so two runs never wait on each other.
	slices.Sort(invoiceIDs)
	for _, ids := range lo.Chunk(invoiceIDs, productMoveInvoiceBatchSize) {
		filter.InvoiceIDs = ids
		if err := s.moveInvoiceBatch(ctx, &filter); err != nil {
			return err
		}
	}
	return nil
}

// moveInvoiceBatch gives the filter's lines, and their journal lines, the current product of their price or commitment.
// It holds the lock that posting and recognition take, and the row lock a draft recompute takes.
func (s *productService) moveInvoiceBatch(ctx context.Context, filter *types.InvoiceLineItemFilter) error {
	return s.DB.WithTx(ctx, func(ctx context.Context) error {
		lockKeys := lo.Map(filter.InvoiceIDs, func(id string, _ int) string { return domainJournal.InvoiceLockKey(id) })
		if err := s.DB.LockWithWait(ctx, postgres.LockRequest{Keys: lockKeys}); err != nil {
			return err
		}
		if err := s.InvoiceRepo.LockForUpdate(ctx, filter.InvoiceIDs); err != nil {
			return err
		}

		products, err := s.itemProducts(ctx, models.ProductMoveWorkflowInput{PriceIDs: filter.PriceIDs, CommitmentIDs: filter.CommitmentIDs})
		if err != nil {
			return err
		}
		productID := products[slices.Concat(filter.PriceIDs, filter.CommitmentIDs)[0]]

		lineIDs, err := s.InvoiceLineItemRepo.SetProduct(ctx, filter, productID)
		if err != nil || len(lineIDs) == 0 {
			return err
		}

		creditNotes := types.NewNoLimitCreditNoteFilter()
		creditNotes.InvoiceIDs = filter.InvoiceIDs
		notes, err := s.CreditNoteRepo.List(ctx, creditNotes)
		if err != nil {
			return err
		}
		sourceIDs := slices.Clone(filter.InvoiceIDs)
		for _, note := range notes {
			sourceIDs = append(sourceIDs, note.ID)
		}
		return s.JournalRepo.SetLineProduct(ctx, sourceIDs, lineIDs, productID)
	})
}
