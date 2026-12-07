package service

import (
	"context"
	"regexp"
	"testing"

	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/customerdeletion"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/suite"
)

type CustomerDeletionServiceSuite struct {
	testutil.BaseServiceTestSuite
	svc  *customerDeletionService
	repo *testutil.InMemoryCustomerDeletionStore
}

func TestCustomerDeletionService(t *testing.T) {
	suite.Run(t, new(CustomerDeletionServiceSuite))
}

func (s *CustomerDeletionServiceSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.repo = testutil.NewInMemoryCustomerDeletionStore()
	s.svc = &customerDeletionService{ServiceParams: ServiceParams{
		Config:               s.GetConfig(),
		DB:                   s.GetDB(),
		CustomerRepo:         s.GetStores().CustomerRepo,
		CustomerDeletionRepo: s.repo,
	}}
}

// missFirstProbeRepo simulates losing the create race.
type missFirstProbeRepo struct {
	*testutil.InMemoryCustomerDeletionStore
	probed bool
}

func (m *missFirstProbeRepo) GetByCustomerID(ctx context.Context, customerID string) (*customerdeletion.CustomerDeletionRequest, error) {
	if !m.probed {
		m.probed = true
		return nil, ierr.NewError("not found").Mark(ierr.ErrNotFound)
	}
	return m.InMemoryCustomerDeletionStore.GetByCustomerID(ctx, customerID)
}

func (s *CustomerDeletionServiceSuite) TestCreateSuppressesCustomer() {
	s.newCustomer("cust_1", "ext_1")

	_, _, err := s.svc.CreateDeletionRequest(s.GetContext(), "cust_1", nil)
	s.NoError(err)

	_, err = s.GetStores().CustomerRepo.Get(s.GetContext(), "cust_1")
	s.True(ierr.IsNotFound(err))
}

func (s *CustomerDeletionServiceSuite) TestRepeatCreateAfterSuppressedReturnsExisting() {
	s.newCustomer("cust_1", "ext_1")

	first, _, err := s.svc.CreateDeletionRequest(s.GetContext(), "cust_1", nil)
	s.NoError(err)

	second, created, err := s.svc.CreateDeletionRequest(s.GetContext(), "cust_1", nil)
	s.NoError(err)
	s.False(created)
	s.Equal(first.ID, second.ID)

	requests, categories := s.repo.Counts(s.GetContext())
	s.Equal(1, requests)
	s.Equal(1, categories)
}

func (s *CustomerDeletionServiceSuite) TestCreateAlreadyExistsReturnsExisting() {
	s.newCustomer("cust_1", "ext_1")
	first, _, err := s.svc.CreateDeletionRequest(s.GetContext(), "cust_1", nil)
	s.NoError(err)

	// Loser still sees the customer as readable.
	s.NoError(s.GetStores().CustomerRepo.UpdateStatus(s.GetContext(), "cust_1", types.StatusPublished))
	s.svc.CustomerDeletionRepo = &missFirstProbeRepo{InMemoryCustomerDeletionStore: s.repo}
	second, created, err := s.svc.CreateDeletionRequest(s.GetContext(), "cust_1", nil)
	s.NoError(err)
	s.False(created)
	s.Equal(first.ID, second.ID)
	s.Len(second.Categories, 1)
}

func (s *CustomerDeletionServiceSuite) TestCreateReturnsExistingWhenCustomerAlreadySuppressed() {
	s.newCustomer("cust_1", "ext_1")
	first, _, err := s.svc.CreateDeletionRequest(s.GetContext(), "cust_1", nil)
	s.NoError(err)

	s.svc.CustomerDeletionRepo = &missFirstProbeRepo{InMemoryCustomerDeletionStore: s.repo}
	second, created, err := s.svc.CreateDeletionRequest(s.GetContext(), "cust_1", nil)
	s.NoError(err)
	s.False(created)
	s.Equal(first.ID, second.ID)
	s.Len(second.Categories, 1)
}

func (s *CustomerDeletionServiceSuite) newCustomer(id, externalID string) {
	s.NoError(s.GetStores().CustomerRepo.Create(s.GetContext(), &customer.Customer{
		ID:         id,
		ExternalID: externalID,
		Name:       id,
		BaseModel:  types.GetDefaultBaseModel(s.GetContext()),
	}))
}

func (s *CustomerDeletionServiceSuite) TestCreateRecordsSuppressedWithOnePendingCategory() {
	s.newCustomer("cust_1", "ext_1")

	resp, created, err := s.svc.CreateDeletionRequest(s.GetContext(), "cust_1", nil)
	s.NoError(err)
	s.True(created)
	s.Equal(types.CustomerDeletionStateSuppressed, resp.State)
	s.Equal(s.svc.subjectRef(s.GetContext(), "ext_1"), resp.SubjectRef)
	s.Equal(types.CustomerDeletionRequestedViaAPI, resp.RequestedVia)
	s.Require().Len(resp.Categories, 1)
	s.Equal(types.CustomerDeletionCategoryCustomerPG, resp.Categories[0].Category)
	s.Equal(types.CustomerDeletionDispositionPending, resp.Categories[0].Disposition)
}

func (s *CustomerDeletionServiceSuite) TestRepeatCreateReturnsExisting() {
	s.newCustomer("cust_1", "ext_1")

	first, created, err := s.svc.CreateDeletionRequest(s.GetContext(), "cust_1", nil)
	s.NoError(err)
	s.True(created)

	second, created, err := s.svc.CreateDeletionRequest(s.GetContext(), "cust_1", nil)
	s.NoError(err)
	s.False(created)
	s.Equal(first.ID, second.ID)
	s.Len(second.Categories, 1)
	requests, categories := s.repo.Counts(s.GetContext())
	s.Equal(1, requests)
	s.Equal(1, categories)
}

func (s *CustomerDeletionServiceSuite) TestCreateUnknownCustomerNotFound() {
	_, _, err := s.svc.CreateDeletionRequest(s.GetContext(), "missing", nil)
	s.True(ierr.IsNotFound(err))
}

func (s *CustomerDeletionServiceSuite) TestGetByCustomerAndExternalID() {
	s.newCustomer("cust_1", "ext_1")
	created, _, err := s.svc.CreateDeletionRequest(s.GetContext(), "cust_1", nil)
	s.NoError(err)

	byCustomer, err := s.svc.GetDeletionRequestByCustomerID(s.GetContext(), "cust_1")
	s.NoError(err)
	s.Equal(created.ID, byCustomer.ID)
	s.Len(byCustomer.Categories, 1)

	byExternal, err := s.svc.GetDeletionRequestByExternalID(s.GetContext(), "ext_1")
	s.NoError(err)
	s.Equal(created.ID, byExternal.ID)
	s.Len(byExternal.Categories, 1)
}

func (s *CustomerDeletionServiceSuite) TestGetWithoutRequestNotFound() {
	s.newCustomer("cust_1", "ext_1")

	_, err := s.svc.GetDeletionRequestByCustomerID(s.GetContext(), "cust_1")
	s.True(ierr.IsNotFound(err))
	_, err = s.svc.GetDeletionRequestByExternalID(s.GetContext(), "ext_1")
	s.True(ierr.IsNotFound(err))
}

func (s *CustomerDeletionServiceSuite) TestSubjectRef() {
	ctx := s.GetContext()
	ref := s.svc.subjectRef(ctx, "ext_1")

	s.Regexp(regexp.MustCompile(`^[0-9a-f]{64}$`), ref)
	s.Equal(ref, s.svc.subjectRef(ctx, "ext_1"))
	s.NotEqual(ref, s.svc.subjectRef(ctx, "ext_2"))
	s.NotEqual(ref, s.svc.subjectRef(types.SetTenantID(ctx, "tenant_other"), "ext_1"))
	s.NotEqual(ref, s.svc.subjectRef(types.SetEnvironmentID(ctx, "env_other"), "ext_1"))
}
