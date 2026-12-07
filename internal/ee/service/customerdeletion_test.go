package service

import (
	"regexp"
	"testing"

	"github.com/flexprice/flexprice/internal/domain/customer"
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
		CustomerRepo:         s.GetStores().CustomerRepo,
		CustomerDeletionRepo: s.repo,
	}}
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
	s.Equal("ext_1", resp.ExternalID)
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
}
