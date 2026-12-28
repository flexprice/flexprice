package contract

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/activity"
	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/ee/agents/services/extraction"
	ierr "github.com/flexprice/flexprice/internal/errors"
	contractRepo "github.com/flexprice/flexprice/internal/repository/contract"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

func TestDeriveContractStatus(t *testing.T) {
	start := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
	cancelledAt := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name          string
		existing      types.ContractStatus
		subStatus     types.SubscriptionStatus
		cancelledAt   *time.Time
		wantStatus    types.ContractStatus
		wantTermStart *time.Time
		wantEndedAt   *time.Time
	}{
		{name: "draft stays draft while subscription is draft", existing: types.ContractStatusDraft, subStatus: types.SubscriptionStatusDraft, wantStatus: types.ContractStatusDraft},
		{name: "draft stays draft while trialing", existing: types.ContractStatusDraft, subStatus: types.SubscriptionStatusTrialing, wantStatus: types.ContractStatusDraft},
		{name: "draft stays draft while incomplete", existing: types.ContractStatusDraft, subStatus: types.SubscriptionStatusIncomplete, wantStatus: types.ContractStatusDraft},
		{name: "draft activates on first activation", existing: types.ContractStatusDraft, subStatus: types.SubscriptionStatusActive, wantStatus: types.ContractStatusActive, wantTermStart: &start},
		{name: "draft activates when sync first sees a paused subscription", existing: types.ContractStatusDraft, subStatus: types.SubscriptionStatusPaused, wantStatus: types.ContractStatusActive, wantTermStart: &start},
		{name: "draft cancels when cancelled before activation", existing: types.ContractStatusDraft, subStatus: types.SubscriptionStatusCancelled, wantStatus: types.ContractStatusCancelled},
		{name: "draft cancels when cancelled at its start", existing: types.ContractStatusDraft, subStatus: types.SubscriptionStatusCancelled, cancelledAt: &start, wantStatus: types.ContractStatusCancelled},
		{name: "draft ends when first synced after a cancel past its start", existing: types.ContractStatusDraft, subStatus: types.SubscriptionStatusCancelled, cancelledAt: &cancelledAt, wantStatus: types.ContractStatusEnded, wantTermStart: &start, wantEndedAt: &cancelledAt},
		{name: "active stays active on incomplete", existing: types.ContractStatusActive, subStatus: types.SubscriptionStatusIncomplete, wantStatus: types.ContractStatusActive},
		{name: "active stays active on pause", existing: types.ContractStatusActive, subStatus: types.SubscriptionStatusPaused, wantStatus: types.ContractStatusActive},
		{name: "active ends on cancel at cancelled_at", existing: types.ContractStatusActive, subStatus: types.SubscriptionStatusCancelled, cancelledAt: &cancelledAt, wantStatus: types.ContractStatusEnded, wantEndedAt: &cancelledAt},
		{name: "active ends on cancel at now without cancelled_at", existing: types.ContractStatusActive, subStatus: types.SubscriptionStatusCancelled, wantStatus: types.ContractStatusEnded, wantEndedAt: &now},
		{name: "ended is terminal", existing: types.ContractStatusEnded, subStatus: types.SubscriptionStatusActive, wantStatus: types.ContractStatusEnded},
		{name: "cancelled is terminal", existing: types.ContractStatusCancelled, subStatus: types.SubscriptionStatusActive, wantStatus: types.ContractStatusCancelled},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sub := &subscription.Subscription{
				SubscriptionStatus: tt.subStatus,
				StartDate:          start,
				CancelledAt:        tt.cancelledAt,
			}
			existing := domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).
				WithContractStatus(tt.existing).
				WithStatus(types.StatusPublished).
				Build()

			got := deriveContractStatus(sub, existing, now)

			require.Equal(t, tt.wantStatus, got.ContractStatus())
			require.Equal(t, types.StatusPublished, got.Status())
			require.Equal(t, tt.wantTermStart, got.TermStart(), "term_start")
			require.Equal(t, tt.wantEndedAt, got.EndedAt(), "ended_at")
		})
	}
}

type ContractServiceSuite struct {
	suite.Suite
	ctx             context.Context
	contractService ContractService
	contractRepo    *testutil.InMemoryContractStore
}

// loggedContracts passes each contract write through the activity hook and keeps the logged actions.
type loggedContracts struct {
	contractRepo.Repository
	actions []activity.Action
}

func (r *loggedContracts) Publish(b activity.Batch) {
	for _, e := range b.Entries {
		r.actions = append(r.actions, e.Action)
	}
}

func (r *loggedContracts) log(ctx context.Context, c *domainContract.Contract, m ent.Mutation) error {
	next := ent.MutateFunc(func(context.Context, ent.Mutation) (ent.Value, error) {
		return &ent.Contract{ID: c.ID(), TenantID: types.GetTenantID(ctx), ContractStatus: string(c.ContractStatus())}, nil
	})
	_, err := activity.Hook(activity.Registrations(), r)(next).Mutate(ctx, m)
	return err
}

func (r *loggedContracts) Create(ctx context.Context, c *domainContract.Contract) error {
	return errors.Join(r.Repository.Create(ctx, c), r.log(ctx, c, ent.NewClient().Contract.Create().Mutation()))
}

func (r *loggedContracts) Update(ctx context.Context, c *domainContract.Contract) error {
	return errors.Join(r.Repository.Update(ctx, c), r.log(ctx, c, ent.NewClient().Contract.UpdateOneID(c.ID()).Mutation()))
}

func (r *loggedContracts) UpdateReview(ctx context.Context, c *domainContract.Contract) error {
	return errors.Join(r.Repository.UpdateReview(ctx, c), r.log(ctx, c, ent.NewClient().Contract.UpdateOneID(c.ID()).Mutation()))
}

func TestContractService(t *testing.T) {
	suite.Run(t, new(ContractServiceSuite))
}

func (s *ContractServiceSuite) SetupTest() {
	s.ctx = testutil.SetupContext()
	s.contractRepo = testutil.NewInMemoryContractStore()
	s.contractService = NewContractService(s.contractRepo)
}

func (s *ContractServiceSuite) newSubscription(status types.SubscriptionStatus) *subscription.Subscription {
	return &subscription.Subscription{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION),
		CustomerID:         "cust_1",
		Currency:           "usd",
		SubscriptionStatus: status,
		StartDate:          time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC),
		BaseModel:          types.GetDefaultBaseModel(s.ctx),
	}
}

func (s *ContractServiceSuite) countContracts() int {
	count, err := s.contractRepo.Count(s.ctx, contractRepo.NewFilter())
	s.Require().NoError(err)
	return count
}

// link seeds a draft contract linked to sub, as completing a contract does.
func (s *ContractServiceSuite) link(sub *subscription.Subscription) {
	c := domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).
		WithID(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CONTRACT)).
		WithCustomerID(sub.CustomerID).
		WithCurrency(sub.Currency).
		WithContractStatus(types.ContractStatusDraft).
		WithStatus(types.StatusPublished).
		Build()
	s.Require().NoError(s.contractRepo.CreateWithAssociation(s.ctx, c, domainContract.NewAssociationBuilder(nil).
		WithID(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CONTRACT_ASSOCIATION)).
		WithEntityType(types.RevRecEntityTypeSubscription).
		WithEntityID(sub.ID).
		WithStatus(types.StatusPublished).
		Build()))
}

func (s *ContractServiceSuite) TestSyncWithoutContractCreatesNone() {
	c, err := s.contractService.SyncForSubscription(s.ctx, s.newSubscription(types.SubscriptionStatusActive))
	s.Require().NoError(err)
	s.Nil(c)
	s.Equal(0, s.countContracts())
}

func (s *ContractServiceSuite) TestSyncIsIdempotent() {
	sub := s.newSubscription(types.SubscriptionStatusActive)
	s.link(sub)

	first, err := s.contractService.SyncForSubscription(s.ctx, sub)
	s.Require().NoError(err)
	second, err := s.contractService.SyncForSubscription(s.ctx, sub)
	s.Require().NoError(err)

	s.Equal(1, s.countContracts())
	s.Equal(first.ID(), second.ID())
	s.Equal(types.ContractStatusActive, second.ContractStatus())
	s.Equal("cust_1", second.CustomerID())
	s.Equal("usd", second.Currency())
}

func (s *ContractServiceSuite) TestSyncFollowsLifecycle() {
	sub := s.newSubscription(types.SubscriptionStatusDraft)
	s.link(sub)

	c, err := s.contractService.SyncForSubscription(s.ctx, sub)
	s.Require().NoError(err)
	s.Equal(types.ContractStatusDraft, c.ContractStatus())
	s.Nil(c.TermStart())

	sub.SubscriptionStatus = types.SubscriptionStatusActive
	c, err = s.contractService.SyncForSubscription(s.ctx, sub)
	s.Require().NoError(err)
	s.Equal(types.ContractStatusActive, c.ContractStatus())
	s.Require().NotNil(c.TermStart())
	s.True(c.TermStart().Equal(sub.StartDate))

	cancelledAt := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	sub.SubscriptionStatus = types.SubscriptionStatusCancelled
	sub.CancelledAt = &cancelledAt
	c, err = s.contractService.SyncForSubscription(s.ctx, sub)
	s.Require().NoError(err)
	s.Equal(types.ContractStatusEnded, c.ContractStatus())
	s.Require().NotNil(c.EndedAt())
	s.True(c.EndedAt().Equal(cancelledAt))

	stored, err := s.contractRepo.GetBySubscriptionID(s.ctx, sub.ID)
	s.Require().NoError(err)
	s.Equal(types.ContractStatusEnded, stored.ContractStatus())
	s.Equal(1, s.countContracts())
}

func (s *ContractServiceSuite) TestLoggedActions() {
	startedThenCancelled := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	termEnd := time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC)
	type step = func(ContractService, *subscription.Subscription) error
	sync := func(change func(*subscription.Subscription)) step {
		return func(svc ContractService, sub *subscription.Subscription) error {
			change(sub)
			_, err := svc.SyncForSubscription(s.ctx, sub)
			return err
		}
	}
	activate := sync(func(sub *subscription.Subscription) { sub.SubscriptionStatus = types.SubscriptionStatusActive })
	cancel := sync(func(sub *subscription.Subscription) { sub.SubscriptionStatus = types.SubscriptionStatusCancelled })
	unchanged := sync(func(*subscription.Subscription) {})

	tests := []struct {
		name  string
		steps []step
		want  []activity.Action
	}{
		{name: "a sync that changes nothing logs nothing", steps: []step{unchanged}},
		{name: "a new end date on a draft logs nothing", steps: []step{sync(func(sub *subscription.Subscription) { sub.EndDate = &termEnd })}},
		{name: "activation is logged once", steps: []step{activate, unchanged}, want: []activity.Action{activity.ContractActivated}},
		{name: "a new end date is an update", steps: []step{
			activate, sync(func(sub *subscription.Subscription) { sub.EndDate = &termEnd }), unchanged,
		}, want: []activity.Action{activity.ContractActivated, "contract.updated"}},
		{name: "cancelling a started subscription ends it", steps: []step{
			activate, sync(func(sub *subscription.Subscription) {
				sub.SubscriptionStatus, sub.CancelledAt = types.SubscriptionStatusCancelled, &startedThenCancelled
			}), unchanged,
		}, want: []activity.Action{activity.ContractActivated, activity.ContractEnded}},
		{name: "cancelling a draft cancels it", steps: []step{cancel, unchanged}, want: []activity.Action{activity.ContractCancelled}},
		{name: "archiving a draft", steps: []step{
			func(svc ContractService, sub *subscription.Subscription) error {
				return svc.ArchiveForSubscription(s.ctx, sub.ID)
			},
		}, want: []activity.Action{activity.ContractArchived}},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			sub := s.newSubscription(types.SubscriptionStatusDraft)
			s.link(sub)
			logged := &loggedContracts{Repository: s.contractRepo}
			svc := NewContractService(logged)
			for _, run := range tt.steps {
				s.Require().NoError(run(svc, sub))
			}
			s.Equal(tt.want, logged.actions)
		})
	}
}

func (s *ContractServiceSuite) TestArchiveForSubscription() {
	draft := s.newSubscription(types.SubscriptionStatusDraft)
	s.link(draft)
	_, err := s.contractService.SyncForSubscription(s.ctx, draft)
	s.Require().NoError(err)
	active := s.newSubscription(types.SubscriptionStatusActive)
	s.link(active)
	_, err = s.contractService.SyncForSubscription(s.ctx, active)
	s.Require().NoError(err)

	s.Require().NoError(s.contractService.ArchiveForSubscription(s.ctx, draft.ID))
	s.Require().NoError(s.contractService.ArchiveForSubscription(s.ctx, active.ID))
	s.Require().NoError(s.contractService.ArchiveForSubscription(s.ctx, "subs_missing"))

	archived, err := s.contractRepo.GetBySubscriptionID(s.ctx, draft.ID)
	s.Require().NoError(err)
	s.Equal(types.StatusArchived, archived.Status())
	kept, err := s.contractRepo.GetBySubscriptionID(s.ctx, active.ID)
	s.Require().NoError(err)
	s.Equal(types.StatusPublished, kept.Status())
}

func (s *ContractServiceSuite) TestGetContractIncludesAssociations() {
	sub := s.newSubscription(types.SubscriptionStatusActive)
	s.link(sub)
	c, err := s.contractService.SyncForSubscription(s.ctx, sub)
	s.Require().NoError(err)

	resp, err := s.contractService.GetContract(s.ctx, c.ID())
	s.Require().NoError(err)
	s.Equal(c.ID(), resp.ID)
	s.Equal(types.ContractStatusActive, resp.ContractStatus)
	s.Require().Len(resp.Associations, 1)
	s.Equal(types.RevRecEntityTypeSubscription, resp.Associations[0].EntityType)
	s.Equal(sub.ID, resp.Associations[0].EntityID)
}

func (s *ContractServiceSuite) TestGetContractsFilters() {
	active := s.newSubscription(types.SubscriptionStatusActive)
	s.link(active)
	activeContract, err := s.contractService.SyncForSubscription(s.ctx, active)
	s.Require().NoError(err)
	draft := s.newSubscription(types.SubscriptionStatusDraft)
	s.link(draft)
	draftContract, err := s.contractService.SyncForSubscription(s.ctx, draft)
	s.Require().NoError(err)

	tests := []struct {
		name    string
		filter  *contractRepo.Filter
		wantIDs []string
		wantErr bool
	}{
		{name: "no filter", filter: contractRepo.NewFilter(), wantIDs: []string{activeContract.ID(), draftContract.ID()}},
		{name: "by subscription", filter: &contractRepo.Filter{SubscriptionIDs: []string{draft.ID}}, wantIDs: []string{draftContract.ID()}},
		{name: "by contract status", filter: &contractRepo.Filter{ContractStatuses: []types.ContractStatus{types.ContractStatusActive}}, wantIDs: []string{activeContract.ID()}},
		{name: "by customer", filter: &contractRepo.Filter{CustomerIDs: []string{"cust_other"}}, wantIDs: []string{}},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			resp, err := s.contractService.GetContracts(s.ctx, tt.filter)
			if tt.wantErr {
				s.True(ierr.IsValidation(err), "got %v", err)
				return
			}
			s.Require().NoError(err)
			gotIDs := make([]string, 0, len(resp.Items))
			for _, item := range resp.Items {
				gotIDs = append(gotIDs, item.ID)
			}
			s.ElementsMatch(tt.wantIDs, gotIDs)
			s.Equal(len(tt.wantIDs), resp.Pagination.Total)
		})
	}
}

func (s *ContractServiceSuite) TestContractName() {
	now := time.Now().UTC()
	harbor := `{"result":{"contract_type":{"value":"new"},"documents":[{"type":"msa","title":"Hosted Services Agreement"},{"type":"order_form","title":"PLATFORM LICENSE & MASTER SERVICES AGREEMENT ORDER FORM"}],` +
		`"customer":{"legal_name":{"value":"Harbor Labs Ltd. D/B/A Beacon.AI"}},"term":{"effective_date":{"value":"2026-06-10"}}}}`
	tests := []struct {
		name       string
		extraction string
		want       string
		wantTitle  string
	}{
		{name: "customer, order form and start month", extraction: harbor, want: "Beacon.AI · Order Form · Jun 2026", wantTitle: "PLATFORM LICENSE & MASTER SERVICES AGREEMENT ORDER FORM"},
		{name: "a renewal, the company form dropped",
			extraction: `{"result":{"contract_type":{"value":"renewal"},"documents":[{"type":"order_form"}],` +
				`"customer":{"legal_name":{"value":"Northwind, Inc"}},"term":{"effective_date":{"value":"2025-07-10"}}}}`,
			want: "Northwind · Renewal · Jul 2025"},
		{name: "no customer read", extraction: `{"result":{}}`, want: ""},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			var out extraction.Extraction
			s.Require().NoError(json.Unmarshal([]byte(tt.extraction), &out))
			s.Equal(tt.want, suggestedContractName(out.Result))

			c := domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).
				WithID(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CONTRACT)).
				WithTenantID(types.GetTenantID(s.ctx)).
				WithEnvironmentID(types.GetEnvironmentID(s.ctx)).
				WithContractStatus(types.ContractStatusDraft).
				WithStatus(types.StatusPublished).
				WithExtractionStatus(types.ContractExtractionStatusCompleted).
				WithExtraction(json.RawMessage(tt.extraction)).
				WithName(tt.want).
				WithCreatedAt(now).
				WithUpdatedAt(now).
				Build()
			s.Require().NoError(s.contractRepo.Create(s.ctx, c))

			resp, err := s.contractService.GetContract(s.ctx, c.ID())
			s.Require().NoError(err)
			s.Equal(tt.want, resp.Name)
			s.Equal(tt.wantTitle, resp.DocumentTitle)
			if tt.want != "" {
				s.Require().NoError(json.Unmarshal(resp.Extraction, &out))
				s.Equal(tt.want, out.Result.ContractName.Value, "an extraction read before contracts were named carries the name too")
			}
			list, err := s.contractService.GetContracts(s.ctx, &contractRepo.Filter{ContractIDs: []string{c.ID()}})
			s.Require().NoError(err)
			s.Require().Len(list.Items, 1)
			s.Equal(tt.want, list.Items[0].Name)
		})
	}
}

func (s *ContractServiceSuite) TestExtractionOnlyOnGetContract() {
	now := time.Now().UTC()
	uploaded := domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).
		WithID(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CONTRACT)).
		WithTenantID(types.GetTenantID(s.ctx)).
		WithEnvironmentID(types.GetEnvironmentID(s.ctx)).
		WithContractStatus(types.ContractStatusDraft).
		WithStatus(types.StatusPublished).
		WithExtractionStatus(types.ContractExtractionStatusCompleted).
		WithExtraction(json.RawMessage(`{"model":"test/model"}`)).
		WithCreatedAt(now).
		WithUpdatedAt(now).
		Build()
	s.Require().NoError(s.contractRepo.Create(s.ctx, uploaded))

	list, err := s.contractService.GetContracts(s.ctx, contractRepo.NewFilter())
	s.Require().NoError(err)
	s.Require().Len(list.Items, 1)
	s.Nil(list.Items[0].Extraction)
	s.Equal(types.ContractExtractionStatusCompleted, list.Items[0].ExtractionStatus)

	got, err := s.contractService.GetContract(s.ctx, uploaded.ID())
	s.Require().NoError(err)
	s.Equal(uploaded.TenantID(), got.TenantID)
	s.Equal(uploaded.EnvironmentID(), got.EnvironmentID)
	s.JSONEq(`{"model":"test/model"}`, string(got.Extraction))
	s.Equal(types.ContractExtractionStatusCompleted, got.ExtractionStatus)
}
