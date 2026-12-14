package service

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"testing"

	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/customerdeletion"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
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

func (s *CustomerDeletionServiceSuite) seedRequests(n int) []string {
	ids := make([]string, 0, n)
	for i := 1; i <= n; i++ {
		custID := fmt.Sprintf("cust_%d", i)
		s.newCustomer(custID, fmt.Sprintf("ext_%d", i))
		resp, _, err := s.svc.CreateDeletionRequest(s.GetContext(), custID, nil)
		s.Require().NoError(err)
		ids = append(ids, resp.ID)
	}
	return ids
}

func (s *CustomerDeletionServiceSuite) TestListDeletionRequests() {
	ctx := s.GetContext()
	ids := s.seedRequests(3)
	s.NoError(s.repo.UpdateState(ctx, ids[2], types.CustomerDeletionStateSuppressed, types.CustomerDeletionStateRedacting))

	tests := []struct {
		name      string
		seeded    bool
		filter    func() *types.CustomerDeletionFilter
		wantItems int
		wantTotal int
	}{
		{
			name:      "empty result",
			seeded:    false,
			filter:    types.NewCustomerDeletionFilter,
			wantItems: 0,
			wantTotal: 0,
		},
		{
			name:      "all requests with categories",
			seeded:    true,
			filter:    types.NewCustomerDeletionFilter,
			wantItems: 3,
			wantTotal: 3,
		},
		{
			name:   "state filter",
			seeded: true,
			filter: func() *types.CustomerDeletionFilter {
				f := types.NewCustomerDeletionFilter()
				f.States = []types.CustomerDeletionState{types.CustomerDeletionStateRedacting}
				return f
			},
			wantItems: 1,
			wantTotal: 1,
		},
		{
			name:   "customer filter",
			seeded: true,
			filter: func() *types.CustomerDeletionFilter {
				f := types.NewCustomerDeletionFilter()
				f.CustomerIDs = []string{"cust_1", "cust_2"}
				return f
			},
			wantItems: 2,
			wantTotal: 2,
		},
		{
			name:   "limit keeps total",
			seeded: true,
			filter: func() *types.CustomerDeletionFilter {
				f := types.NewCustomerDeletionFilter()
				f.Limit = lo.ToPtr(2)
				return f
			},
			wantItems: 2,
			wantTotal: 3,
		},
		{
			name:   "offset past first page",
			seeded: true,
			filter: func() *types.CustomerDeletionFilter {
				f := types.NewCustomerDeletionFilter()
				f.Limit = lo.ToPtr(2)
				f.Offset = lo.ToPtr(2)
				return f
			},
			wantItems: 1,
			wantTotal: 3,
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			svc := s.svc
			if !tt.seeded {
				svc = &customerDeletionService{ServiceParams: ServiceParams{
					Config:               s.GetConfig(),
					CustomerDeletionRepo: testutil.NewInMemoryCustomerDeletionStore(),
				}}
			}
			resp, err := svc.ListDeletionRequests(ctx, tt.filter())
			s.Require().NoError(err)
			s.Len(resp.Items, tt.wantItems)
			s.Equal(tt.wantTotal, resp.Pagination.Total)
			for _, item := range resp.Items {
				s.Len(item.Categories, 1)
			}
		})
	}
}

func (s *CustomerDeletionServiceSuite) TestListDeletionRequestsPagesAreDisjoint() {
	s.seedRequests(3)

	f1 := types.NewCustomerDeletionFilter()
	f1.Limit = lo.ToPtr(2)
	page1, err := s.svc.ListDeletionRequests(s.GetContext(), f1)
	s.Require().NoError(err)

	f2 := types.NewCustomerDeletionFilter()
	f2.Limit = lo.ToPtr(2)
	f2.Offset = lo.ToPtr(2)
	page2, err := s.svc.ListDeletionRequests(s.GetContext(), f2)
	s.Require().NoError(err)

	seen := map[string]bool{}
	for _, item := range append(page1.Items, page2.Items...) {
		s.False(seen[item.ID])
		seen[item.ID] = true
	}
	s.Len(seen, 3)

	// Clients paginate by following this offset
	s.Equal(2, page1.Pagination.Offset)
	s.Equal(4, page2.Pagination.Offset)
}

func (s *CustomerDeletionServiceSuite) TestListDeletionRequestsSortsByState() {
	ctx := s.GetContext()
	ids := s.seedRequests(3)
	s.Require().NoError(s.repo.UpdateState(ctx, ids[2], types.CustomerDeletionStateSuppressed, types.CustomerDeletionStateRedacting))

	f := types.NewCustomerDeletionFilter()
	f.Sort = lo.ToPtr("state")
	f.Order = lo.ToPtr(string(types.OrderDesc))
	resp, err := s.svc.ListDeletionRequests(ctx, f)
	s.Require().NoError(err)
	s.Require().Len(resp.Items, 3)

	s.Equal(types.CustomerDeletionStateSuppressed, resp.Items[0].State)
	s.Equal(types.CustomerDeletionStateRedacting, resp.Items[2].State)
}

func (s *CustomerDeletionServiceSuite) TestListDeletionRequestsRejectsInvalidSort() {
	f := types.NewCustomerDeletionFilter()
	f.Sort = lo.ToPtr("bogus")
	_, err := s.svc.ListDeletionRequests(s.GetContext(), f)
	s.Error(err)
}

func (s *CustomerDeletionServiceSuite) TestListDeletionRequestsRejectsInvalidState() {
	f := types.NewCustomerDeletionFilter()
	f.States = []types.CustomerDeletionState{"bogus"}
	_, err := s.svc.ListDeletionRequests(s.GetContext(), f)
	s.True(ierr.IsValidation(err))
}

func (s *CustomerDeletionServiceSuite) TestListDeletionRequestsOmitsExternalID() {
	s.seedRequests(2)

	resp, err := s.svc.ListDeletionRequests(s.GetContext(), nil)
	s.Require().NoError(err)
	s.Require().Len(resp.Items, 2)

	raw, err := json.Marshal(resp)
	s.Require().NoError(err)
	s.NotContains(string(raw), "external_id")
	s.NotContains(string(raw), "ext_1")
	s.NotContains(string(raw), "ext_2")
}
