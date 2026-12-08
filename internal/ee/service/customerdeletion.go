package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/customerdeletion"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

type CustomerDeletionService interface {
	CreateDeletionRequest(ctx context.Context, customerID string, req *dto.CreateCustomerDeletionRequest) (*dto.CustomerDeletionRequestResponse, bool, error)
	GetDeletionRequestByCustomerID(ctx context.Context, customerID string) (*dto.CustomerDeletionRequestResponse, error)
	GetDeletionRequestByExternalID(ctx context.Context, externalID string) (*dto.CustomerDeletionRequestResponse, error)
	ListDeletionRequests(ctx context.Context, filter *types.CustomerDeletionFilter) (*dto.ListCustomerDeletionRequestsResponse, error)
}

type customerDeletionService struct {
	ServiceParams
}

func NewCustomerDeletionService(params ServiceParams) CustomerDeletionService {
	return &customerDeletionService{ServiceParams: params}
}

func (s *customerDeletionService) CreateDeletionRequest(ctx context.Context, customerID string, req *dto.CreateCustomerDeletionRequest) (*dto.CustomerDeletionRequestResponse, bool, error) {
	if req == nil {
		req = &dto.CreateCustomerDeletionRequest{}
	}
	if err := req.Validate(); err != nil {
		return nil, false, err
	}

	existing, err := s.CustomerDeletionRepo.GetByCustomerID(ctx, customerID)
	if err == nil {
		resp, err := s.respond(ctx, existing)
		return resp, false, err
	}
	if !ierr.IsNotFound(err) {
		return nil, false, err
	}

	cust, err := s.CustomerRepo.Get(ctx, customerID)
	if err != nil {
		// A concurrent suppression hides the customer
		if ierr.IsNotFound(err) {
			if raced, probeErr := s.CustomerDeletionRepo.GetByCustomerID(ctx, customerID); probeErr == nil {
				resp, respErr := s.respond(ctx, raced)
				return resp, false, respErr
			}
		}
		return nil, false, err
	}

	now := clock.Now()
	base := types.GetDefaultBaseModel(ctx)
	request := &customerdeletion.CustomerDeletionRequest{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER_DELETION_REQUEST),
		CustomerID:    customerID,
		ExternalID:    cust.ExternalID,
		SubjectRef:    s.subjectRef(ctx, cust.ExternalID),
		State:         types.CustomerDeletionStateSuppressed,
		RequestedAt:   now,
		SuppressedAt:  &now,
		RequestedVia:  req.RequestedVia,
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     base,
	}
	categories := []*customerdeletion.CustomerDeletionCategory{{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER_DELETION_CATEGORY),
		RequestID:     request.ID,
		Category:      types.CustomerDeletionCategoryCustomerPG,
		Disposition:   types.CustomerDeletionDispositionPending,
		EnvironmentID: request.EnvironmentID,
		BaseModel:     base,
	}}

	err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := s.CustomerDeletionRepo.Create(txCtx, request, categories); err != nil {
			return err
		}
		return s.CustomerRepo.UpdateStatus(txCtx, customerID, types.StatusSuppressed)
	})
	if err != nil {
		if !ierr.IsAlreadyExists(err) {
			return nil, false, err
		}
		existing, getErr := s.CustomerDeletionRepo.GetByCustomerID(ctx, customerID)
		if getErr != nil {
			return nil, false, err
		}
		resp, respErr := s.respond(ctx, existing)
		return resp, false, respErr
	}
	return dto.NewCustomerDeletionRequestResponse(request, categories), true, nil
}

func (s *customerDeletionService) GetDeletionRequestByCustomerID(ctx context.Context, customerID string) (*dto.CustomerDeletionRequestResponse, error) {
	r, err := s.CustomerDeletionRepo.GetByCustomerID(ctx, customerID)
	if err != nil {
		return nil, err
	}
	return s.respond(ctx, r)
}

func (s *customerDeletionService) GetDeletionRequestByExternalID(ctx context.Context, externalID string) (*dto.CustomerDeletionRequestResponse, error) {
	r, err := s.CustomerDeletionRepo.GetByExternalID(ctx, externalID)
	if err != nil {
		return nil, err
	}
	return s.respond(ctx, r)
}

func (s *customerDeletionService) ListDeletionRequests(ctx context.Context, filter *types.CustomerDeletionFilter) (*dto.ListCustomerDeletionRequestsResponse, error) {
	if filter == nil {
		filter = types.NewCustomerDeletionFilter()
	}
	if err := filter.Validate(); err != nil {
		return nil, err
	}

	requests, err := s.CustomerDeletionRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	total, err := s.CustomerDeletionRepo.Count(ctx, filter)
	if err != nil {
		return nil, err
	}

	ids := lo.Map(requests, func(r *customerdeletion.CustomerDeletionRequest, _ int) string { return r.ID })
	categories, err := s.CustomerDeletionRepo.ListCategoriesByRequestIDs(ctx, ids)
	if err != nil {
		return nil, err
	}

	items := lo.Map(requests, func(r *customerdeletion.CustomerDeletionRequest, _ int) *dto.CustomerDeletionRequestResponse {
		return dto.NewCustomerDeletionRequestResponse(r, categories[r.ID])
	})
	return &dto.ListCustomerDeletionRequestsResponse{
		Items:      items,
		Pagination: types.NewPaginationResponse(total, filter.GetLimit(), filter.GetOffset()),
	}, nil
}

func (s *customerDeletionService) respond(ctx context.Context, r *customerdeletion.CustomerDeletionRequest) (*dto.CustomerDeletionRequestResponse, error) {
	categories, err := s.CustomerDeletionRepo.ListCategories(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	return dto.NewCustomerDeletionRequestResponse(r, categories), nil
}

func (s *customerDeletionService) subjectRef(ctx context.Context, externalID string) string {
	mac := hmac.New(sha256.New, []byte(s.Config.Secrets.EncryptionKey))
	mac.Write([]byte(types.GetTenantID(ctx) + "|" + types.GetEnvironmentID(ctx) + "|" + externalID))
	return hex.EncodeToString(mac.Sum(nil))
}
