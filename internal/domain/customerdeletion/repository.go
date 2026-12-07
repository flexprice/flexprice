package customerdeletion

import "context"

// All methods scope to environment
type Repository interface {
	Create(ctx context.Context, request *CustomerDeletionRequest, categories []*CustomerDeletionCategory) error

	GetByCustomerID(ctx context.Context, customerID string) (*CustomerDeletionRequest, error)

	GetByExternalID(ctx context.Context, externalID string) (*CustomerDeletionRequest, error)

	ListCategories(ctx context.Context, requestID string) ([]*CustomerDeletionCategory, error)

	UpdateState(ctx context.Context, requestID string, from, to string) error
}
