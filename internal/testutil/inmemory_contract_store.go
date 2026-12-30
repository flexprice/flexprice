package testutil

import (
	"context"
	"sync"

	"github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/domain/pob"
	ierr "github.com/flexprice/flexprice/internal/errors"
	contractRepo "github.com/flexprice/flexprice/internal/repository/contract"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// InMemoryContractStore implements contractRepo.Repository
type InMemoryContractStore struct {
	*InMemoryStore[*contract.Contract]
	// associations are keyed by entity type and id, mirroring the published-unique index.
	associations *InMemoryStore[*contract.Association]
	// pobs resolves the product filter; NewInMemoryPOBStore sets it.
	pobs *InMemoryPOBStore
	// LineItems resolves ListPriceIDs; tests that use it set it.
	LineItems *InMemorySubscriptionLineItemStore
	mu        sync.Mutex
}

func NewInMemoryContractStore() *InMemoryContractStore {
	return &InMemoryContractStore{
		InMemoryStore: NewInMemoryStore[*contract.Contract](),
		associations:  NewInMemoryStore[*contract.Association](),
	}
}

func associationKey(entityType types.RevRecEntityType, entityID string) string {
	return string(entityType) + ":" + entityID
}

func (s *InMemoryContractStore) hasContract(ctx context.Context, subscriptionID string) bool {
	a, err := s.associations.Get(ctx, associationKey(types.RevRecEntityTypeSubscription, subscriptionID))
	return err == nil && a.Status() == types.StatusPublished
}

func (s *InMemoryContractStore) ListPriceIDs(ctx context.Context) ([]string, error) {
	if s.LineItems == nil {
		return nil, nil
	}
	filter := types.NewNoLimitSubscriptionLineItemFilter()
	filter.QueryFilter.Status = lo.ToPtr(types.StatusPublished)
	lines, err := s.LineItems.InMemoryStore.List(ctx, filter, lineItemFilterFn, nil)
	if err != nil {
		return nil, err
	}
	var priceIDs []string
	for _, line := range lines {
		if s.hasContract(ctx, line.SubscriptionID) {
			priceIDs = append(priceIDs, line.PriceID)
		}
	}
	return lo.Uniq(priceIDs), nil
}

func (s *InMemoryContractStore) Create(ctx context.Context, c *contract.Contract) error {
	return s.InMemoryStore.Create(ctx, c.ID(), contract.NewBuilder(c).Build())
}

func (s *InMemoryContractStore) CreateAssociation(ctx context.Context, a *contract.Association) error {
	if err := s.associations.Create(ctx, associationKey(a.EntityType(), a.EntityID()), contract.NewAssociationBuilder(a).Build()); err != nil {
		return ierr.WithError(err).WithHint("Entity already belongs to a contract").Mark(ierr.ErrAlreadyExists)
	}
	return nil
}

// CreateWithAssociation seeds a contract linked to an entity, for tests.
func (s *InMemoryContractStore) CreateWithAssociation(ctx context.Context, c *contract.Contract, a *contract.Association) error {
	if err := s.CreateAssociation(ctx, contract.NewAssociationBuilder(a).WithContractID(c.ID()).Build()); err != nil {
		return err
	}
	return s.Create(ctx, c)
}

func (s *InMemoryContractStore) GetByID(ctx context.Context, id string) (*contract.Contract, error) {
	c, err := s.InMemoryStore.Get(ctx, id)
	if err != nil {
		return nil, ierr.NewError("contract not found").
			WithHintf("Contract with ID %s was not found", id).
			Mark(ierr.ErrNotFound)
	}
	return contract.NewBuilder(c).Build(), nil
}

func (s *InMemoryContractStore) GetBySubscriptionID(ctx context.Context, subscriptionID string) (*contract.Contract, error) {
	a, err := s.associations.Get(ctx, associationKey(types.RevRecEntityTypeSubscription, subscriptionID))
	if err != nil {
		return nil, ierr.NewError("contract not found").
			WithHintf("Contract with subscription_id %s was not found", subscriptionID).
			Mark(ierr.ErrNotFound)
	}
	return s.GetByID(ctx, a.ContractID())
}

func (s *InMemoryContractStore) ListAssociations(ctx context.Context, contractID string) ([]*contract.Association, error) {
	return s.associations.List(ctx, nil, func(_ context.Context, a *contract.Association, _ interface{}) bool {
		return a.ContractID() == contractID && a.Status() == types.StatusPublished
	}, nil)
}

// Update keeps the stored review, and the name once a review is saved, as the ent repository does.
func (s *InMemoryContractStore) Update(ctx context.Context, c *contract.Contract) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, err := s.InMemoryStore.Get(ctx, c.ID())
	if err != nil {
		return err
	}
	name := lo.Ternary(stored.Review() == nil, c.Name(), stored.Name())
	return s.InMemoryStore.Update(ctx, c.ID(), contract.NewBuilder(c).
		WithReview(stored.Review()).
		WithName(name).
		Build())
}

func (s *InMemoryContractStore) UpdateReview(ctx context.Context, c *contract.Contract) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, err := s.GetByID(ctx, c.ID())
	if err != nil {
		return err
	}
	return s.InMemoryStore.Update(ctx, c.ID(), contract.NewBuilder(stored).WithReview(c.Review()).WithName(c.Name()).Build())
}

func (s *InMemoryContractStore) MarkExtractionFailed(ctx context.Context, id, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.GetByID(ctx, id)
	if err != nil {
		return err
	}
	if c.ExtractionStatus() == types.ContractExtractionStatusCompleted {
		return ierr.NewError("contract extraction already completed").
			WithHintf("Contract with ID %s was not found", id).
			Mark(ierr.ErrNotFound)
	}
	return s.InMemoryStore.Update(ctx, id, contract.NewBuilder(c).
		WithExtractionStatus(types.ContractExtractionStatusFailed).
		WithExtractionError(reason).
		Build())
}

func (s *InMemoryContractStore) List(ctx context.Context, filter *contractRepo.Filter) ([]*contract.Contract, error) {
	if filter == nil {
		filter = contractRepo.NewFilter()
	}
	return s.InMemoryStore.List(ctx, filter, s.filterFn, nil)
}

func (s *InMemoryContractStore) Count(ctx context.Context, filter *contractRepo.Filter) (int, error) {
	if filter == nil {
		filter = contractRepo.NewFilter()
	}
	return s.InMemoryStore.Count(ctx, filter, s.filterFn)
}

func (s *InMemoryContractStore) CountByProduct(ctx context.Context, filter *contractRepo.Filter) (map[string]int, error) {
	countByProduct := map[string]int{}
	for _, productID := range filter.ProductIDs {
		one := *filter
		one.ProductIDs = []string{productID}
		count, err := s.InMemoryStore.Count(ctx, &one, s.filterFn)
		if err != nil {
			return nil, err
		}
		if count > 0 {
			countByProduct[productID] = count
		}
	}
	return countByProduct, nil
}

func (s *InMemoryContractStore) ProductValuesByContract(ctx context.Context, contractIDs []string) (map[string]map[string]decimal.Decimal, error) {
	valuesByContract := map[string]map[string]decimal.Decimal{}
	if s.pobs == nil {
		return valuesByContract, nil
	}
	matching, err := s.pobs.InMemoryStore.List(ctx, nil, func(_ context.Context, p *pob.PerformanceObligation, _ interface{}) bool {
		return p.Status() == types.StatusPublished && p.ProductID() != "" && lo.Contains(contractIDs, p.ContractID())
	}, nil)
	if err != nil {
		return nil, err
	}
	for _, p := range matching {
		if valuesByContract[p.ContractID()] == nil {
			valuesByContract[p.ContractID()] = map[string]decimal.Decimal{}
		}
		values := valuesByContract[p.ContractID()]
		values[p.ProductID()] = values[p.ProductID()].Add(p.AllocatedAmount())
	}
	return valuesByContract, nil
}

func (s *InMemoryContractStore) filterFn(ctx context.Context, c *contract.Contract, filter interface{}) bool {
	f, ok := filter.(*contractRepo.Filter)
	if !ok {
		return true
	}
	status := lo.Ternary(f.GetStatus() == "", types.StatusPublished, types.Status(f.GetStatus()))
	if c.Status() != status {
		return false
	}
	if len(f.ContractIDs) > 0 && !lo.Contains(f.ContractIDs, c.ID()) {
		return false
	}
	if len(f.CustomerIDs) > 0 && !lo.Contains(f.CustomerIDs, c.CustomerID()) {
		return false
	}
	if len(f.ContractStatuses) > 0 && !lo.Contains(f.ContractStatuses, c.ContractStatus()) {
		return false
	}
	if f.EndedAtGTE != nil && (c.EndedAt() == nil || c.EndedAt().Before(*f.EndedAtGTE)) {
		return false
	}
	if len(f.ProductIDs) > 0 {
		if s.pobs == nil {
			return false
		}
		matching, _ := s.pobs.InMemoryStore.List(ctx, nil, func(_ context.Context, p *pob.PerformanceObligation, _ interface{}) bool {
			return p.ContractID() == c.ID() && p.Status() == types.StatusPublished && lo.Contains(f.ProductIDs, p.ProductID())
		}, nil)
		if len(matching) == 0 {
			return false
		}
	}
	if len(f.SubscriptionIDs) > 0 {
		return lo.ContainsBy(f.SubscriptionIDs, func(subID string) bool {
			a, err := s.associations.Get(ctx, associationKey(types.RevRecEntityTypeSubscription, subID))
			return err == nil && a.ContractID() == c.ID()
		})
	}
	return true
}
