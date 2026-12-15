package testutil

import (
	"context"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/types"
)

// StoreCustomerService serves the customer reads by id and by filter from an in-memory store; any other method
// panics.
type StoreCustomerService struct {
	interfaces.CustomerService
	Store *InMemoryCustomerStore
}

func NewStoreCustomerService(store *InMemoryCustomerStore) *StoreCustomerService {
	return &StoreCustomerService{Store: store}
}

func (s *StoreCustomerService) GetCustomer(ctx context.Context, id string) (*dto.CustomerResponse, error) {
	c, err := s.Store.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return &dto.CustomerResponse{Customer: c}, nil
}

func (s *StoreCustomerService) GetCustomers(ctx context.Context, filter *types.CustomerFilter) (*dto.ListCustomersResponse, error) {
	rows, err := s.Store.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	resp := &dto.ListCustomersResponse{Items: make([]*dto.CustomerResponse, 0, len(rows))}
	for _, c := range rows {
		resp.Items = append(resp.Items, &dto.CustomerResponse{Customer: c})
	}
	return resp, nil
}
