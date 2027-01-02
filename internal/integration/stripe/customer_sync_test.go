package stripe

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/entityintegrationmapping"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	stripeapi "github.com/stripe/stripe-go/v82"
)

// ── fake interfaces.CustomerService ──────────────────────────────────────────

type syncTestCustomerService struct {
	interfaces.CustomerService
	customer *customer.Customer
	getCalls int
	// stripeIDOnCall simulates the caller holding the lock finishing its sync: from that
	// GetCustomer call onwards, metadata carries stripeID.
	stripeIDOnCall int
	stripeID       string
	updateCalls    []dto.UpdateCustomerRequest
	updateErr      error
	created        []dto.CreateCustomerRequest
	createErr      error
	byLookupKey    *customer.Customer
}

func (s *syncTestCustomerService) GetCustomer(_ context.Context, _ string) (*dto.CustomerResponse, error) {
	s.getCalls++
	if s.stripeID != "" && s.stripeIDOnCall > 0 && s.getCalls >= s.stripeIDOnCall {
		if s.customer.Metadata == nil {
			s.customer.Metadata = map[string]string{}
		}
		s.customer.Metadata["stripe_customer_id"] = s.stripeID
	}
	return &dto.CustomerResponse{Customer: s.customer}, nil
}

func (s *syncTestCustomerService) CreateCustomer(_ context.Context, req dto.CreateCustomerRequest) (*dto.CustomerResponse, error) {
	s.created = append(s.created, req)
	if s.createErr != nil {
		return nil, s.createErr
	}
	return &dto.CustomerResponse{Customer: &customer.Customer{ID: "cust_test", Name: req.Name, Email: req.Email}}, nil
}

func (s *syncTestCustomerService) UpdateCustomer(_ context.Context, _ string, req dto.UpdateCustomerRequest) (*dto.CustomerResponse, error) {
	s.updateCalls = append(s.updateCalls, req)
	if s.updateErr != nil {
		return nil, s.updateErr
	}
	s.customer.Metadata = req.Metadata
	return &dto.CustomerResponse{Customer: s.customer}, nil
}

func (s *syncTestCustomerService) GetCustomerByLookupKey(_ context.Context, _ string) (*dto.CustomerResponse, error) {
	if s.byLookupKey == nil {
		return nil, ierr.NewError("customer not found").Mark(ierr.ErrNotFound)
	}
	return &dto.CustomerResponse{Customer: s.byLookupKey}, nil
}

// ── fake entityintegrationmapping.Repository ─────────────────────────────────

type syncTestMappingRepo struct {
	entityintegrationmapping.Repository
	mappings  []*entityintegrationmapping.EntityIntegrationMapping
	listCalls int
	listErr   error
	created   []*entityintegrationmapping.EntityIntegrationMapping
	createErr error
}

func (r *syncTestMappingRepo) Create(_ context.Context, m *entityintegrationmapping.EntityIntegrationMapping) error {
	r.created = append(r.created, m)
	return r.createErr
}

func (r *syncTestMappingRepo) List(_ context.Context, f *types.EntityIntegrationMappingFilter) ([]*entityintegrationmapping.EntityIntegrationMapping, error) {
	r.listCalls++
	if r.listErr != nil {
		return nil, r.listErr
	}
	if f == nil {
		return r.mappings, nil
	}
	return lo.Filter(r.mappings, func(m *entityintegrationmapping.EntityIntegrationMapping, _ int) bool {
		if f.EntityID != "" && m.EntityID != f.EntityID {
			return false
		}
		if len(f.ProviderEntityIDs) > 0 && !lo.Contains(f.ProviderEntityIDs, m.ProviderEntityID) {
			return false
		}
		conn := lo.FromPtr(m.ConnectionID)
		return f.ConnectionID == "" || conn == "" || conn == f.ConnectionID
	}), nil
}

// ── fake cache.Locker ────────────────────────────────────────────────────────

type syncTestLock struct {
	acquired     bool
	releaseCalls *int
}

func (l syncTestLock) AcquiredSuccessfully() bool { return l.acquired }

func (l syncTestLock) Release(_ context.Context) error {
	*l.releaseCalls++
	return nil
}

type syncTestLocker struct {
	// acquiredOnCall is the attempt at which the lock becomes free; earlier attempts
	// simulate another caller still holding it.
	acquiredOnCall int
	acquireCalls   int
	releaseCalls   int
}

func (l *syncTestLocker) AcquireLock(_ context.Context, _ string, _ time.Duration) (cache.Lock, error) {
	l.acquireCalls++
	acquired := l.acquiredOnCall > 0 && l.acquireCalls >= l.acquiredOnCall
	return syncTestLock{acquired: acquired, releaseCalls: &l.releaseCalls}, nil
}

// stubConnectionRepo resolves every provider to one published test connection.
type stubConnectionRepo struct {
	connection.Repository
}

func (stubConnectionRepo) GetByProvider(_ context.Context, provider types.SecretProvider) (*connection.Connection, error) {
	return &connection.Connection{ID: "conn_test", ProviderType: provider}, nil
}

type stubStripeAPI struct {
	status   int
	body     string
	requests []string
}

func (a *stubStripeAPI) RoundTrip(req *http.Request) (*http.Response, error) {
	a.requests = append(a.requests, req.Method+" "+req.URL.Path)
	return &http.Response{
		StatusCode: a.status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(a.body)),
		Request:    req,
	}, nil
}

func stubStripe(t *testing.T, status int, body string) *stubStripeAPI {
	t.Helper()
	api := &stubStripeAPI{status: status, body: body}
	original := http.DefaultTransport
	http.DefaultTransport = api
	t.Cleanup(func() { http.DefaultTransport = original })
	return api
}

func testClient() *Client {
	return NewClient(stubConnectionRepo{}, nil, logger.NewNoopLogger())
}

func testContext() context.Context {
	ctx := types.SetTenantID(context.Background(), "tenant_test")
	return types.SetEnvironmentID(ctx, "env_test")
}

func TestEnsureCustomerSyncedToStripe(t *testing.T) {
	const (
		customerID = "cust_test001"
		metaCus    = "cus_frommetadata"
		mappedCus  = "cus_frommapping"
		holderCus  = "cus_fromconcurrentholder"
	)

	tests := []struct {
		name string
		// lockAcquiredOnCall only matters when the customer is not already linked.
		lockAcquiredOnCall int
		metadata           map[string]string
		mappings           []*entityintegrationmapping.EntityIntegrationMapping
		stripeIDOnCall     int
		concurrentID       string
		updateErr          error
		wantStripeID       string
		wantAcquireCalls   int
		wantReleaseCalls   int
		wantUpdateCalls    int
	}{
		{
			name:               "metadata already set returns without taking the lock",
			lockAcquiredOnCall: 1,
			metadata:           map[string]string{"stripe_customer_id": metaCus},
			wantStripeID:       metaCus,
		},
		{
			name:               "mapping present backfills metadata without taking the lock",
			lockAcquiredOnCall: 1,
			mappings: []*entityintegrationmapping.EntityIntegrationMapping{
				{EntityID: customerID, ProviderEntityID: mappedCus},
			},
			wantStripeID:    mappedCus,
			wantUpdateCalls: 1,
		},
		{
			name:               "mapping present still returns the id when the metadata backfill fails",
			lockAcquiredOnCall: 1,
			mappings: []*entityintegrationmapping.EntityIntegrationMapping{
				{EntityID: customerID, ProviderEntityID: mappedCus},
			},
			updateErr:       errors.New("db unavailable"),
			wantStripeID:    mappedCus,
			wantUpdateCalls: 1,
		},
		{
			name:               "this connection's mapping wins over another connection's id in metadata",
			lockAcquiredOnCall: 1,
			metadata:           map[string]string{"stripe_customer_id": metaCus},
			mappings: []*entityintegrationmapping.EntityIntegrationMapping{
				{EntityID: customerID, ProviderEntityID: mappedCus, ConnectionID: lo.ToPtr("conn_test")},
				{EntityID: customerID, ProviderEntityID: metaCus, ConnectionID: lo.ToPtr("conn_other")},
			},
			wantStripeID: mappedCus,
		},
		{
			name:               "an unmapped id in metadata is an operator override and is kept",
			lockAcquiredOnCall: 1,
			metadata:           map[string]string{"stripe_customer_id": metaCus},
			mappings: []*entityintegrationmapping.EntityIntegrationMapping{
				{EntityID: customerID, ProviderEntityID: mappedCus, ConnectionID: lo.ToPtr("conn_test")},
			},
			wantStripeID: metaCus,
		},
		{
			name:               "lock held by a concurrent sync is retried until released",
			lockAcquiredOnCall: 2,
			stripeIDOnCall:     2,
			concurrentID:       holderCus,
			wantStripeID:       holderCus,
			wantAcquireCalls:   2,
			wantReleaseCalls:   1,
		},
		{
			name:               "re-check under the lock picks up a sync that just finished",
			lockAcquiredOnCall: 1,
			stripeIDOnCall:     2,
			concurrentID:       holderCus,
			wantStripeID:       holderCus,
			wantAcquireCalls:   1,
			wantReleaseCalls:   1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			customerSvc := &syncTestCustomerService{
				customer:       &customer.Customer{ID: customerID, Metadata: tt.metadata},
				stripeIDOnCall: tt.stripeIDOnCall,
				stripeID:       tt.concurrentID,
				updateErr:      tt.updateErr,
			}
			mappingRepo := &syncTestMappingRepo{mappings: tt.mappings}
			locker := &syncTestLocker{acquiredOnCall: tt.lockAcquiredOnCall}

			stubStripe(t, http.StatusOK, fmt.Sprintf(`{"id":%q,"object":"customer"}`, tt.wantStripeID))
			svc := NewCustomerService(testClient(), nil, mappingRepo, locker, logger.NewNoopLogger())

			resp, err := svc.EnsureCustomerSyncedToStripe(testContext(), customerID, customerSvc)

			require.NoError(t, err)
			require.NotNil(t, resp)
			require.Equal(t, tt.wantStripeID, resp.Customer.Metadata["stripe_customer_id"])
			require.Equal(t, tt.wantAcquireCalls, locker.acquireCalls)
			require.Equal(t, tt.wantReleaseCalls, locker.releaseCalls)
			require.Len(t, customerSvc.updateCalls, tt.wantUpdateCalls)
		})
	}
}

// GetStripeCustomerID must never create a Stripe customer, so no case takes the sync lock.
func TestGetStripeCustomerID(t *testing.T) {
	const (
		customerID = "cust_test001"
		metaCus    = "cus_frommetadata"
		mappedCus  = "cus_frommapping"
	)

	tests := []struct {
		name         string
		metadata     map[string]string
		mappings     []*entityintegrationmapping.EntityIntegrationMapping
		updateErr    error
		wantStripeID string
		wantNotFound bool
	}{
		{
			name:         "metadata set",
			metadata:     map[string]string{"stripe_customer_id": metaCus},
			wantStripeID: metaCus,
		},
		{
			name: "linked only through the mapping",
			mappings: []*entityintegrationmapping.EntityIntegrationMapping{
				{EntityID: customerID, ProviderEntityID: mappedCus},
			},
			wantStripeID: mappedCus,
		},
		{
			name: "linked through the mapping and the metadata backfill fails",
			mappings: []*entityintegrationmapping.EntityIntegrationMapping{
				{EntityID: customerID, ProviderEntityID: mappedCus},
			},
			updateErr:    errors.New("db unavailable"),
			wantStripeID: mappedCus,
		},
		{
			name:         "never synced is not found",
			wantNotFound: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			customerSvc := &syncTestCustomerService{
				customer:  &customer.Customer{ID: customerID, Metadata: tt.metadata},
				updateErr: tt.updateErr,
			}
			locker := &syncTestLocker{acquiredOnCall: 1}
			svc := NewCustomerService(testClient(), nil, &syncTestMappingRepo{mappings: tt.mappings}, locker, logger.NewNoopLogger())

			stripeID, err := svc.GetStripeCustomerID(testContext(), customerID, customerSvc)

			require.Zero(t, locker.acquireCalls)
			if tt.wantNotFound {
				require.True(t, ierr.IsNotFound(err), "got %v", err)
				require.Empty(t, stripeID)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantStripeID, stripeID)
		})
	}
}

func TestCustomerCreateIdempotencyKeyIsStablePerCustomer(t *testing.T) {
	ctx := testContext()

	require.Equal(t,
		customerCreateIdempotencyKey(ctx, "cust_test001"),
		customerCreateIdempotencyKey(ctx, "cust_test001"),
	)
	require.NotEqual(t,
		customerCreateIdempotencyKey(ctx, "cust_test001"),
		customerCreateIdempotencyKey(ctx, "cust_test002"),
	)

	otherEnv := types.SetEnvironmentID(ctx, "env_other")
	require.NotEqual(t,
		customerCreateIdempotencyKey(ctx, "cust_test001"),
		customerCreateIdempotencyKey(otherEnv, "cust_test001"),
	)
}

func TestDefaultPaymentMethodID(t *testing.T) {
	assert.Equal(t, "", defaultPaymentMethodID(nil))
	assert.Equal(t, "", defaultPaymentMethodID(&stripeapi.Customer{}))
	assert.Equal(t, "", defaultPaymentMethodID(&stripeapi.Customer{
		InvoiceSettings: &stripeapi.CustomerInvoiceSettings{},
	}))
	assert.Equal(t, "pm_default", defaultPaymentMethodID(&stripeapi.Customer{
		InvoiceSettings: &stripeapi.CustomerInvoiceSettings{
			DefaultPaymentMethod: &stripeapi.PaymentMethod{ID: "pm_default"},
		},
	}))
}

// The service has no Stripe client, so reaching Stripe would panic: an unlinked customer must
// return first.
func TestUpdateCustomerInStripe_UnlinkedCustomerIsSkipped(t *testing.T) {
	customerSvc := &syncTestCustomerService{
		customer: &customer.Customer{
			ID:   "cust_test001",
			Name: "Acme",
		},
	}
	svc := NewCustomerService(testClient(), nil, &syncTestMappingRepo{}, &syncTestLocker{}, logger.NewNoopLogger())

	err := svc.UpdateCustomerInStripe(testContext(), customerSvc.customer, customerSvc)

	require.NoError(t, err)
}

func TestCustomerUpdateParams(t *testing.T) {
	tests := []struct {
		name        string
		customer    *customer.Customer
		wantAddress *stripeapi.AddressParams
	}{
		{
			name: "full address",
			customer: &customer.Customer{
				Name:              "Acme",
				Email:             "billing@acme.test",
				AddressLine1:      "1 Main St",
				AddressLine2:      "Suite 2",
				AddressCity:       "Austin",
				AddressState:      "TX",
				AddressPostalCode: "78701",
				AddressCountry:    "US",
			},
			wantAddress: &stripeapi.AddressParams{
				Line1:      stripeapi.String("1 Main St"),
				Line2:      stripeapi.String("Suite 2"),
				City:       stripeapi.String("Austin"),
				State:      stripeapi.String("TX"),
				PostalCode: stripeapi.String("78701"),
				Country:    stripeapi.String("US"),
			},
		},
		{
			name: "country and postal code alone are still sent, which is all Stripe Tax needs",
			customer: &customer.Customer{
				Name:              "Acme",
				Email:             "billing@acme.test",
				AddressPostalCode: "78701",
				AddressCountry:    "US",
			},
			wantAddress: &stripeapi.AddressParams{
				Line1:      stripeapi.String(""),
				Line2:      stripeapi.String(""),
				City:       stripeapi.String(""),
				State:      stripeapi.String(""),
				PostalCode: stripeapi.String("78701"),
				Country:    stripeapi.String("US"),
			},
		},
		{
			name: "no address leaves Stripe's alone",
			customer: &customer.Customer{
				Name:  "Acme",
				Email: "billing@acme.test",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			params := customerUpdateParams(tt.customer)

			assert.Equal(t, tt.customer.Name, *params.Name)
			assert.Equal(t, tt.customer.Email, *params.Email)
			assert.Equal(t, tt.wantAddress, params.Address)
		})
	}
}

func TestCreateCustomerFromStripe_NameFallsBackToEmail(t *testing.T) {
	tests := []struct {
		name      string
		stripe    *stripeapi.Customer
		wantName  string
		wantEmail string
	}{
		{
			name:      "blank stripe name uses email",
			stripe:    &stripeapi.Customer{ID: "cus_noname", Email: "ada@example.com"},
			wantName:  "ada@example.com",
			wantEmail: "ada@example.com",
		},
		{
			name:      "stripe name is kept",
			stripe:    &stripeapi.Customer{ID: "cus_named", Name: "Ada Lovelace", Email: "ada@example.com"},
			wantName:  "Ada Lovelace",
			wantEmail: "ada@example.com",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			customers := &syncTestCustomerService{}
			svc := NewCustomerService(testClient(), nil, nil, nil, logger.NewNoopLogger())

			err := svc.CreateCustomerFromStripe(context.Background(), tt.stripe, "env_test", customers)
			require.NoError(t, err)
			require.Len(t, customers.created, 1)
			assert.Equal(t, tt.wantName, customers.created[0].Name)
			assert.Equal(t, tt.wantEmail, customers.created[0].Email)
			assert.Equal(t, tt.stripe.ID, customers.created[0].ExternalID)
		})
	}
}

func TestCreateCustomerFromStripe_FailuresAndRepeatDelivery(t *testing.T) {
	alreadyExists := ierr.NewError("customer already exists").Mark(ierr.ErrAlreadyExists)
	existing := &customer.Customer{ID: "cust_existing", ExternalID: "cus_repeat"}
	existingMapping := []*entityintegrationmapping.EntityIntegrationMapping{{EntityID: existing.ID, ProviderEntityID: "cus_repeat"}}

	tests := []struct {
		name             string
		stripe           *stripeapi.Customer
		createErr        error
		byLookupKey      *customer.Customer
		mappings         []*entityintegrationmapping.EntityIntegrationMapping
		mappingCreateErr error
		wantErr          func(error) bool
		wantMappedTo     []string
	}{
		{
			name:         "new customer is mapped",
			stripe:       &stripeapi.Customer{ID: "cus_new", Name: "Ada"},
			wantMappedTo: []string{"cust_test"},
		},
		{
			name:      "validation failure is returned",
			stripe:    &stripeapi.Customer{ID: "cus_blank"},
			createErr: ierr.NewError("name is required").Mark(ierr.ErrValidation),
			wantErr:   ierr.IsValidation,
		},
		{
			name:             "mapping failure for a new customer is returned",
			stripe:           &stripeapi.Customer{ID: "cus_new", Name: "Ada"},
			mappingCreateErr: ierr.NewError("connection refused").Mark(ierr.ErrDatabase),
			wantErr:          ierr.IsDatabase,
			wantMappedTo:     []string{"cust_test"},
		},
		{
			name:         "repeat delivery maps the existing customer",
			stripe:       &stripeapi.Customer{ID: "cus_repeat", Name: "Ada"},
			createErr:    alreadyExists,
			byLookupKey:  existing,
			wantMappedTo: []string{existing.ID},
		},
		{
			name:        "repeat delivery with mapping in place is a no-op",
			stripe:      &stripeapi.Customer{ID: "cus_repeat", Name: "Ada"},
			createErr:   alreadyExists,
			byLookupKey: existing,
			mappings:    existingMapping,
		},
		{
			name:        "repeat delivery does not relink a Stripe customer mapped to another customer",
			stripe:      &stripeapi.Customer{ID: "cus_repeat", Name: "Ada"},
			createErr:   alreadyExists,
			byLookupKey: existing,
			mappings:    []*entityintegrationmapping.EntityIntegrationMapping{{EntityID: "cust_original", ProviderEntityID: "cus_repeat"}},
		},
		{
			name:             "concurrent mapping creation counts as done",
			stripe:           &stripeapi.Customer{ID: "cus_repeat", Name: "Ada"},
			createErr:        alreadyExists,
			byLookupKey:      existing,
			mappingCreateErr: ierr.NewError("mapping already exists").Mark(ierr.ErrAlreadyExists),
			wantMappedTo:     []string{existing.ID},
		},
		{
			name:      "already exists without a matching customer is returned",
			stripe:    &stripeapi.Customer{ID: "cus_repeat", Name: "Ada"},
			createErr: alreadyExists,
			wantErr:   ierr.IsAlreadyExists,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			customers := &syncTestCustomerService{createErr: tt.createErr, byLookupKey: tt.byLookupKey}
			mappings := &syncTestMappingRepo{mappings: tt.mappings, createErr: tt.mappingCreateErr}
			svc := NewCustomerService(testClient(), nil, mappings, nil, logger.NewNoopLogger())

			err := svc.CreateCustomerFromStripe(testContext(), tt.stripe, "env_test", customers)
			if tt.wantErr != nil {
				require.Error(t, err)
				assert.True(t, tt.wantErr(err))
			} else {
				require.NoError(t, err)
			}
			require.Len(t, customers.created, 1)
			mappedTo := []string{}
			for _, m := range mappings.created {
				mappedTo = append(mappedTo, m.EntityID)
				assert.Equal(t, tt.stripe.ID, m.ProviderEntityID)
				assert.Equal(t, types.IntegrationEntityTypeCustomer, m.EntityType)
			}
			assert.ElementsMatch(t, tt.wantMappedTo, mappedTo)
		})
	}
}

func TestEnsureCustomerSyncedToStripe_CreatesOnceAndSavesBoth(t *testing.T) {
	api := stubStripe(t, http.StatusOK, `{"id":"cus_new","object":"customer"}`)
	customerSvc := &syncTestCustomerService{customer: &customer.Customer{ID: "cust_test001", Email: "billing@acme.test"}}
	repo := &syncTestMappingRepo{}
	svc := NewCustomerService(testClient(), nil, repo, &syncTestLocker{acquiredOnCall: 1}, logger.NewNoopLogger())

	resp, err := svc.EnsureCustomerSyncedToStripe(testContext(), "cust_test001", customerSvc)

	require.NoError(t, err)
	assert.Equal(t, []string{"POST /v1/customers"}, api.requests)
	assert.Equal(t, "cus_new", resp.Customer.Metadata["stripe_customer_id"])
	require.Len(t, repo.created, 1)
	assert.Equal(t, "cus_new", repo.created[0].ProviderEntityID)
}

func TestListCustomerPaymentMethods_UnlinkedCustomerIsNotCreatedInStripe(t *testing.T) {
	api := stubStripe(t, http.StatusOK, `{"id":"cus_new","object":"customer"}`)
	customerSvc := &syncTestCustomerService{customer: &customer.Customer{ID: "cust_test001"}}
	client := testClient()
	svc := &PaymentService{
		client:      client,
		customerSvc: NewCustomerService(client, nil, &syncTestMappingRepo{}, &syncTestLocker{acquiredOnCall: 1}, logger.NewNoopLogger()),
		logger:      logger.NewNoopLogger(),
	}

	resp, err := svc.ListCustomerPaymentMethods(testContext(), "cust_test001", &dto.ListPaymentMethodsRequest{}, customerSvc)

	require.NoError(t, err)
	assert.Empty(t, resp.Stripe)
	assert.Empty(t, api.requests)
}
