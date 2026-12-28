package contract

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/connection"

	"github.com/flexprice/flexprice/internal/activity"
	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/plan"
	domainPOB "github.com/flexprice/flexprice/internal/domain/pob"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/ee/agents/services/extraction"
	contractagent "github.com/flexprice/flexprice/internal/ee/agents/services/extraction/contract"
	customersuggestion "github.com/flexprice/flexprice/internal/ee/agents/services/suggestion/customer"
	pobsvc "github.com/flexprice/flexprice/internal/ee/service/pob"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/storage"
	"github.com/flexprice/flexprice/internal/storage/storagetypes"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

var pdfBytes = []byte("%PDF-1.7\n1 0 obj\n<< /Type /Catalog >>\nendobj\n")

type memStorage struct {
	objects map[string][]byte
	types   map[string]string
	failPut bool
	failGet bool
}

func newMemStorage() *memStorage {
	return &memStorage{objects: map[string][]byte{}, types: map[string]string{}}
}

func (m *memStorage) Upload(_ context.Context, req *storagetypes.UploadRequest) (*storagetypes.UploadResponse, error) {
	if m.failPut {
		return nil, errors.New("put failed")
	}
	m.objects[req.Key] = req.Data
	m.types[req.Key] = req.ContentType
	return &storagetypes.UploadResponse{Key: req.Key}, nil
}

func (m *memStorage) UploadStream(context.Context, *storagetypes.StreamUploadRequest) (*storagetypes.UploadResponse, error) {
	return nil, nil
}

func (m *memStorage) Download(_ context.Context, key string) ([]byte, error) {
	if m.failGet {
		return nil, errors.New("get failed")
	}
	data, ok := m.objects[key]
	if !ok {
		return nil, ierr.NewError("missing object").Mark(ierr.ErrNotFound)
	}
	return data, nil
}

func (m *memStorage) Exists(_ context.Context, key string) (bool, error) {
	_, ok := m.objects[key]
	return ok, nil
}

func (m *memStorage) Delete(_ context.Context, key string) error {
	delete(m.objects, key)
	delete(m.types, key)
	return nil
}

func (m *memStorage) PresignGet(context.Context, string, time.Duration) (string, error) {
	return "", nil
}

func (m *memStorage) ValidateConnection(context.Context) error { return nil }

func (m *memStorage) ValidateWrite(context.Context, string) error { return nil }

func (m *memStorage) FileURL(key string) string { return "s3://test/" + key }

func (m *memStorage) Provider() storagetypes.Provider { return storagetypes.ProviderS3 }

type memResolver struct{ store *memStorage }

func (r *memResolver) ForPlatform(_ context.Context, purpose storage.Purpose) (storagetypes.Storage, error) {
	if purpose != storage.PurposeImport {
		return nil, errors.New("unexpected purpose")
	}
	return r.store, nil
}

func (r *memResolver) ForConnection(context.Context, string) (storagetypes.Storage, error) {
	return nil, nil
}

func (r *memResolver) ForConnectionExport(context.Context, *connection.Connection, *types.S3JobConfig) (storagetypes.Storage, error) {
	return nil, nil
}

func (r *memResolver) Provider() storage.Provider { return storage.ProviderS3 }

func (r *memResolver) BucketConfigFor(storage.Purpose) (config.BucketConfig, error) {
	return config.BucketConfig{}, nil
}

type fakeStarter struct {
	inputs []models.ContractExtractionWorkflowInput
	err    error
}

func (f *fakeStarter) ExecuteWorkflow(_ context.Context, wt types.TemporalWorkflowType, params interface{}) (models.WorkflowRun, error) {
	if wt != types.TemporalContractExtractionWorkflow {
		return nil, errors.New("unexpected workflow")
	}
	if f.err != nil {
		return nil, f.err
	}
	f.inputs = append(f.inputs, params.(models.ContractExtractionWorkflowInput))
	return nil, nil
}

type fakeExtractor struct {
	out       *extraction.Extraction
	err       error
	enrichErr error
	requests  []*extraction.ExtractRequest
}

func (f *fakeExtractor) Extract(_ context.Context, req *extraction.ExtractRequest) (*extraction.Extraction, error) {
	f.requests = append(f.requests, req)
	if f.err != nil {
		return nil, f.err
	}
	return f.out, nil
}

type ingestFixture struct {
	svc       *contractIngestService
	contracts *testutil.InMemoryContractStore
	store     *memStorage
	starter   *fakeStarter
	extractor *fakeExtractor
	matcher   *fakeMatcher
	customers *testutil.InMemoryCustomerStore
	products  *storeProductService
}

func newIngestFixture() *ingestFixture {
	f := &ingestFixture{
		contracts: testutil.NewInMemoryContractStore(),
		store:     newMemStorage(),
		starter:   &fakeStarter{},
		matcher:   &fakeMatcher{configured: true},
		customers: testutil.NewInMemoryCustomerStore(),
		products:  &storeProductService{store: testutil.NewInMemoryProductStore()},
		extractor: &fakeExtractor{out: &extraction.Extraction{
			Result: northwind(), Model: "test/model",
			Usage: &extraction.Usage{Pages: 4, Fields: 61, DurationSeconds: 8},
		}},
	}
	cfg := &config.Configuration{
		FlexpriceS3Imports: config.FlexpriceS3ImportsConfig{KeyPrefix: "/imports/"},
		CustomerMatch:      config.CustomerMatchConfig{Enabled: true},
	}
	svc := NewContractIngestService(f.contracts, nil, nil, NewContractService(f.contracts), nil, &memResolver{store: f.store}, f.extractor, f.matcher, testutil.NewInMemoryAliasStore(), testutil.NewStoreCustomerService(f.customers), f.products, nil, cfg, logger.NewNoopLogger()).(*contractIngestService)
	svc.starter = f.starter
	f.svc = svc
	return f
}

func TestUpload_CreatesPendingContractAndEnqueues(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()

	c, err := f.svc.Upload(ctx, &UploadRequest{FileName: "northwind-msa.pdf", Data: pdfBytes})
	require.NoError(t, err)

	require.Equal(t, types.ContractStatusDraft, c.ContractStatus())
	require.Equal(t, types.StatusPublished, c.Status())
	require.Equal(t, types.ContractExtractionStatusPending, c.ExtractionStatus())
	require.Empty(t, c.CustomerID())
	require.Equal(t, types.DefaultTenantID, c.TenantID())
	require.Equal(t, "env_sandbox", c.EnvironmentID())

	doc := c.Document()
	require.Equal(t, "imports/contracts/"+types.DefaultTenantID+"/env_sandbox/"+c.ID()+".pdf", doc.Key)
	require.Equal(t, "northwind-msa.pdf", doc.FileName)
	require.Equal(t, contractagent.MediaTypePDF, doc.MediaType)
	require.Equal(t, int64(len(pdfBytes)), doc.SizeBytes)
	require.Len(t, doc.SHA256, 64)
	require.Equal(t, pdfBytes, f.store.objects[doc.Key])
	require.Equal(t, contractagent.MediaTypePDF, f.store.types[doc.Key])

	stored, err := f.contracts.GetByID(ctx, c.ID())
	require.NoError(t, err)
	require.Equal(t, types.ContractExtractionStatusPending, stored.ExtractionStatus())
	require.Equal(t, types.DefaultTenantID, stored.TenantID())
	require.Equal(t, "env_sandbox", stored.EnvironmentID())
	require.Equal(t, []models.ContractExtractionWorkflowInput{{ContractID: c.ID()}}, f.starter.inputs)
}

func TestDownloadDocument(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	c, err := f.svc.Upload(ctx, &UploadRequest{FileName: "northwind-msa.pdf", Data: pdfBytes})
	require.NoError(t, err)
	_, err = f.svc.Upload(ctx, &UploadRequest{FileName: "other.pdf", Data: append([]byte("%PDF-1.4\n"), "other"...)})
	require.NoError(t, err)

	doc, data, err := f.svc.DownloadDocument(ctx, c.ID())
	require.NoError(t, err)
	require.Equal(t, "northwind-msa.pdf", doc.FileName)
	require.Equal(t, contractagent.MediaTypePDF, doc.MediaType)
	require.Equal(t, pdfBytes, data)

	f.store.failGet = true
	_, _, err = f.svc.DownloadDocument(ctx, c.ID())
	require.True(t, ierr.IsHTTPClient(err), "unexpected error: %v", err)
	f.store.failGet = false

	delete(f.store.objects, doc.Key)
	_, _, downloadErr := f.svc.DownloadDocument(ctx, c.ID())
	for _, err := range []error{downloadErr, f.svc.Process(ctx, c.ID())} {
		require.True(t, ierr.IsNotFound(err), "unexpected error: %v", err)
		require.False(t, ierr.IsHTTPClient(err), "a second marker makes the status random: %v", err)
	}

	require.NoError(t, f.contracts.Update(ctx, newBuilderWithoutDocument(c)))
	_, _, err = f.svc.DownloadDocument(ctx, c.ID())
	require.True(t, ierr.IsNotFound(err), "unexpected error: %v", err)
}

func TestUpload_Rejections(t *testing.T) {
	tests := []struct {
		name string
		data []byte
	}{
		{name: "empty", data: nil},
		{name: "not a contract file", data: []byte("PK\x03\x04 this is a docx zip")},
		{name: "too large", data: append(append([]byte{}, pdfBytes...), make([]byte, maxUploadBytes)...)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newIngestFixture()
			_, err := f.svc.Upload(testutil.SetupContext(), &UploadRequest{FileName: "x", Data: tt.data})
			require.Error(t, err)
			require.True(t, ierr.IsValidation(err), "unexpected error kind: %v", err)
			require.Empty(t, f.store.objects)
			require.Empty(t, f.starter.inputs)
		})
	}
}

func TestUpload_StorageFailureCreatesNothing(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	f.store.failPut = true

	_, err := f.svc.Upload(ctx, &UploadRequest{FileName: "c.pdf", Data: pdfBytes})
	require.Error(t, err)
	n, err := f.contracts.Count(ctx, nil)
	require.NoError(t, err)
	require.Zero(t, n)
	require.Empty(t, f.starter.inputs)
}

// failingCreateRepo fails every contract insert.
type failingCreateRepo struct {
	*testutil.InMemoryContractStore
}

func (r *failingCreateRepo) Create(context.Context, *domainContract.Contract) error {
	return ierr.NewError("insert failed").Mark(ierr.ErrDatabase)
}

func TestUpload_CreateFailureRemovesStoredFile(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	f.svc.contracts = &failingCreateRepo{InMemoryContractStore: f.contracts}

	_, err := f.svc.Upload(ctx, &UploadRequest{FileName: "c.pdf", Data: pdfBytes})

	require.True(t, ierr.IsDatabase(err))
	require.Empty(t, f.store.objects)
	require.Empty(t, f.starter.inputs)
}

func TestUpload_EnqueueFailureMarksContractFailed(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	f.starter.err = ierr.NewError("temporal down").Mark(ierr.ErrServiceUnavailable)

	_, err := f.svc.Upload(ctx, &UploadRequest{FileName: "c.pdf", Data: pdfBytes})
	require.Error(t, err)

	list, err := f.contracts.List(ctx, nil)
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.Equal(t, types.ContractExtractionStatusFailed, list[0].ExtractionStatus())
	require.Equal(t, "Could not start processing the contract", list[0].ExtractionError())
}

func TestProcess_StoresExtraction(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	c, err := f.svc.Upload(ctx, &UploadRequest{FileName: "c.pdf", Data: pdfBytes})
	require.NoError(t, err)

	require.NoError(t, f.svc.Process(ctx, c.ID()))

	require.Len(t, f.extractor.requests, 1)
	require.Equal(t, &extraction.ExtractRequest{FileName: "c.pdf", MediaType: contractagent.MediaTypePDF, Data: pdfBytes}, f.extractor.requests[0])

	stored, err := f.contracts.GetByID(ctx, c.ID())
	require.NoError(t, err)
	require.Equal(t, types.ContractExtractionStatusCompleted, stored.ExtractionStatus())
	require.Empty(t, stored.ExtractionError())

	var got extraction.Extraction
	require.NoError(t, json.Unmarshal(stored.Extraction(), &got))
	require.Equal(t, "test/model", got.Model)
	require.Equal(t, 4, got.Usage.Pages)
	require.Equal(t, "Northwind Health, Inc.", got.Result.Customer.LegalName.Value)
	require.Equal(t, &extraction.CustomerMatch{Status: types.ContractCustomerMatchPending}, got.Result.CustomerMatch)
	require.Equal(t, "2027-10-31", got.Result.Derived.EndDate.Value)

	require.NoError(t, f.svc.Process(ctx, c.ID()))
	require.Len(t, f.extractor.requests, 1, "a completed contract is not extracted again")
}

func TestProcess_ExtractErrorLeavesProcessing(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	c, err := f.svc.Upload(ctx, &UploadRequest{FileName: "c.pdf", Data: pdfBytes})
	require.NoError(t, err)
	f.extractor.err = ierr.NewError("rate limited").Mark(ierr.ErrTooManyRequests)

	err = f.svc.Process(ctx, c.ID())
	require.True(t, ierr.IsTooManyRequests(err))
	stored, _ := f.contracts.GetByID(ctx, c.ID())
	require.Equal(t, types.ContractExtractionStatusProcessing, stored.ExtractionStatus())
}

func TestProcess_ContractWithoutDocument(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	c, err := f.svc.Upload(ctx, &UploadRequest{FileName: "c.pdf", Data: pdfBytes})
	require.NoError(t, err)
	stored, _ := f.contracts.GetByID(ctx, c.ID())
	require.NoError(t, f.contracts.Update(ctx, newBuilderWithoutDocument(stored)))

	err = f.svc.Process(ctx, c.ID())
	require.True(t, ierr.IsInvalidOperation(err))
}

func TestMarkFailed(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	c, err := f.svc.Upload(ctx, &UploadRequest{FileName: "c.pdf", Data: pdfBytes})
	require.NoError(t, err)

	long := make([]byte, maxErrorLength+50)
	for i := range long {
		long[i] = 'x'
	}
	require.NoError(t, f.svc.MarkFailed(ctx, c.ID(), string(long)))
	stored, _ := f.contracts.GetByID(ctx, c.ID())
	require.Equal(t, types.ContractExtractionStatusFailed, stored.ExtractionStatus())
	require.Len(t, stored.ExtractionError(), maxErrorLength)

	require.NoError(t, f.svc.Process(ctx, c.ID()))
	require.NoError(t, f.svc.MarkFailed(ctx, c.ID(), "late failure"))
	stored, _ = f.contracts.GetByID(ctx, c.ID())
	require.Equal(t, types.ContractExtractionStatusCompleted, stored.ExtractionStatus(), "a completed contract is never marked failed")

	f.svc.contracts = &staleReadRepo{InMemoryContractStore: f.contracts, stale: domainContract.NewBuilder(stored).
		WithExtractionStatus(types.ContractExtractionStatusProcessing).Build()}
	require.NoError(t, f.svc.MarkFailed(ctx, c.ID(), "cancelled"))
	stored, _ = f.contracts.GetByID(ctx, c.ID())
	require.Equal(t, types.ContractExtractionStatusCompleted, stored.ExtractionStatus(), "an extraction that completes during the write is kept")
	require.NotEmpty(t, stored.Extraction())
	require.Empty(t, stored.ExtractionError())
}

type staleReadRepo struct {
	*testutil.InMemoryContractStore
	stale *domainContract.Contract
}

func (r *staleReadRepo) GetByID(context.Context, string) (*domainContract.Contract, error) {
	return r.stale, nil
}

func newBuilderWithoutDocument(c *domainContract.Contract) *domainContract.Contract {
	return domainContract.NewBuilder(c).WithDocument(nil).Build()
}

// fakeSubscriptions stands in for the subscription service: it records the subscription it creates and activates.
type fakeSubscriptions struct {
	interfaces.SubscriptionService
	created     []dto.CreateSubscriptionRequest
	activated   []dto.ActivateDraftSubscriptionRequest
	billed      []string
	activateErr error
}

func (f *fakeSubscriptions) CreateSubscription(ctx context.Context, req dto.CreateSubscriptionRequest) (*dto.SubscriptionResponse, error) {
	f.created = append(f.created, req)
	return &dto.SubscriptionResponse{Subscription: &subscription.Subscription{ID: "subs_1", CustomerID: req.CustomerID, BaseModel: types.GetDefaultBaseModel(ctx)}}, nil
}

func (f *fakeSubscriptions) ActivateDraftSubscription(_ context.Context, _ string, req dto.ActivateDraftSubscriptionRequest) (*dto.SubscriptionResponse, error) {
	if f.activateErr != nil {
		return nil, f.activateErr
	}
	f.activated = append(f.activated, req)
	return &dto.SubscriptionResponse{}, nil
}

func (f *fakeSubscriptions) TriggerSubscriptionWorkflow(_ context.Context, subscriptionID string) (*dto.TriggerSubscriptionWorkflowResponse, error) {
	f.billed = append(f.billed, subscriptionID)
	return &dto.TriggerSubscriptionWorkflowResponse{}, nil
}

// fakeCatalogServices creates customers and products with IDs from their external ID and lookup key.
type fakeCatalogServices struct {
	interfaces.CustomerService
	interfaces.ProductService
	customers []dto.CreateCustomerRequest
	timezone  string
}

// fakePlans keeps the plans it creates, so a lookup finds them.
type fakePlans struct {
	interfaces.PlanService
	created []dto.CreatePlanRequest
}

func (f *fakePlans) GetPlans(_ context.Context, filter *types.PlanFilter) (*dto.ListPlansResponse, error) {
	resp := &dto.ListPlansResponse{}
	for _, req := range f.created {
		if req.LookupKey == lo.FromPtr(filter.LookupKey) {
			resp.Items = append(resp.Items, &dto.PlanResponse{Plan: &plan.Plan{ID: "plan_" + req.LookupKey}})
		}
	}
	return resp, nil
}

func (f *fakePlans) CreatePlan(_ context.Context, req dto.CreatePlanRequest) (*dto.CreatePlanResponse, error) {
	f.created = append(f.created, req)
	return &dto.CreatePlanResponse{Plan: &plan.Plan{ID: "plan_" + req.LookupKey}}, nil
}

func (f *fakeCatalogServices) CreateCustomer(_ context.Context, req dto.CreateCustomerRequest) (*dto.CustomerResponse, error) {
	f.customers = append(f.customers, req)
	return &dto.CustomerResponse{Customer: &customer.Customer{ID: "cust_" + req.ExternalID, Timezone: req.Timezone}}, nil
}

func (f *fakeCatalogServices) GetCustomer(_ context.Context, id string) (*dto.CustomerResponse, error) {
	return &dto.CustomerResponse{Customer: &customer.Customer{ID: id, Timezone: lo.CoalesceOrEmpty(f.timezone, "Asia/Kolkata")}}, nil
}

func (*fakeCatalogServices) CreateProduct(_ context.Context, req dto.CreateProductRequest) (*dto.ProductResponse, error) {
	return &dto.ProductResponse{ID: "prod_" + req.LookupKey, LookupKey: req.LookupKey}, nil
}

func (*fakeCatalogServices) GetProduct(_ context.Context, id string, _ types.Expand) (*dto.ProductResponse, error) {
	if id != "prod_platform" {
		return nil, ierr.NewError("product not found").Mark(ierr.ErrNotFound)
	}
	return &dto.ProductResponse{ID: id, Status: types.StatusPublished}, nil
}

var (
	kolkata   = types.LoadTimezone("Asia/Kolkata")
	termStart = time.Date(2026, 1, 1, 0, 0, 0, 0, kolkata)
	termEnd   = time.Date(2027, 1, 1, 0, 0, 0, 0, kolkata)
)

type completeFixture struct {
	svc     *contractIngestService
	aliases *testutil.InMemoryAliasStore
	pobs    *testutil.InMemoryPOBStore
	subs    *fakeSubscriptions
	plans   *fakePlans
	catalog *fakeCatalogServices
}

func newCompleteFixture(t *testing.T, ctx context.Context, contract *domainContract.Builder) *completeFixture {
	contracts := testutil.NewInMemoryContractStore()
	pobs := testutil.NewInMemoryPOBStore(contracts)
	subs := &fakeSubscriptions{}
	plans := &fakePlans{}
	catalog := &fakeCatalogServices{}
	require.NoError(t, contracts.Create(ctx, contract.WithID("contract_1").WithStatus(types.StatusPublished).Build()))

	aliases := testutil.NewInMemoryAliasStore()
	pobService := pobsvc.NewPerformanceObligationService(pobs, contracts, nil, nil, nil, nil, nil, nil)
	svc := NewContractIngestService(contracts, testutil.NewMockPostgresClient(nil), subs, NewContractService(contracts), pobService,
		nil, nil, nil, aliases, catalog, catalog, plans, &config.Configuration{}, logger.NewNoopLogger()).(*contractIngestService)
	return &completeFixture{svc: svc, aliases: aliases, pobs: pobs, subs: subs, plans: plans, catalog: catalog}
}

func draftContract() *domainContract.Builder {
	return domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).WithContractStatus(types.ContractStatusDraft)
}

// completeRequest completes contract_1 for cust_1 over the term, its contract value the POBs' allocations; with no POBs
// given, the monthly platform charge gets a platform POB allocated 0.
func completeRequest(activate bool, pobs ...dto.CreatePOBRequest) *dto.CompleteDraftRequest {
	if len(pobs) == 0 {
		pobs = []dto.CreatePOBRequest{platformPOB(0)}
	}
	value := decimal.Zero
	for _, p := range pobs {
		value = value.Add(p.AllocatedAmount)
	}
	return &dto.CompleteDraftRequest{
		CustomerID:             "cust_1",
		Currency:               "usd",
		TermStart:              lo.ToPtr(termStart),
		TermEnd:                termEnd,
		ContractValue:          value,
		Timezone:               "Asia/Kolkata",
		PaymentTermsType:       lo.ToPtr(types.PaymentTermsTypeDays),
		PaymentTermsDays:       lo.ToPtr(30),
		Charges:                []dto.CreateContractChargeRequest{platformCharge("1200", types.BILLING_PERIOD_MONTHLY, 1, recurringRemainder())},
		PerformanceObligations: pobs,
		Activate:               activate,
	}
}

func platformCharge(total string, period types.BillingPeriod, count int, terms ...dto.BillingTermInput) dto.CreateContractChargeRequest {
	return dto.CreateContractChargeRequest{ProductID: "prod_platform", TotalAmount: decimal.RequireFromString(total),
		BillingPeriod: period, BillingPeriodCount: count, BillingTerms: terms}
}

func recurringRemainder() dto.BillingTermInput {
	return dto.BillingTermInput{Kind: types.BillingTermKindRecurring, ValueType: types.BillingTermValueRemainder,
		InvoiceCadence: lo.ToPtr(types.InvoiceCadenceAdvance)}
}

func onceFixed(value string) dto.BillingTermInput {
	return dto.BillingTermInput{Kind: types.BillingTermKindOnce, ValueType: types.BillingTermValueFixed, Value: lo.ToPtr(decimal.RequireFromString(value))}
}

func platformPOB(amount int64) dto.CreatePOBRequest {
	return dto.CreatePOBRequest{Name: "Platform", ProductID: "prod_platform", RecognitionMethod: types.RecognitionMethodStraightLine,
		ServiceStart: termStart, ServiceEnd: termEnd, AllocatedAmount: decimal.NewFromInt(amount)}
}

func TestCompleteDraft_AttachesDraftSubscriptionAndPOBs(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newCompleteFixture(t, ctx, draftContract())

	resp, err := f.svc.CompleteDraft(ctx, "contract_1", completeRequest(false, platformPOB(120)))
	require.NoError(t, err)

	require.Equal(t, types.ContractStatusDraft, resp.ContractStatus)
	require.Equal(t, "cust_1", resp.CustomerID)
	require.Equal(t, "usd", resp.Currency)
	require.Equal(t, "120", resp.ContractValue.String())
	require.True(t, resp.TermStart.Equal(termStart))
	require.True(t, resp.TermEnd.Equal(termEnd))
	require.Len(t, resp.Associations, 1)
	require.Equal(t, "subs_1", resp.Associations[0].EntityID)
	require.Empty(t, f.subs.activated)

	require.Len(t, f.subs.created, 1)
	sub := f.subs.created[0]
	require.Equal(t, types.SubscriptionStatusDraft, sub.SubscriptionStatus)
	require.Equal(t, "cust_1", sub.CustomerID)
	require.Equal(t, "usd", sub.Currency)
	require.True(t, sub.StartDate.Equal(termStart), "the subscription starts with the term")
	require.True(t, sub.EndDate.Equal(termEnd), "the subscription ends with the term")
	require.Equal(t, "plan_"+contractPlanLookupKey, sub.PlanID)
	require.NotNil(t, sub.IncludePriceIDs)
	require.Empty(t, *sub.IncludePriceIDs, "no plan prices are attached")
	require.Equal(t, types.BILLING_PERIOD_MONTHLY, sub.BillingPeriod)
	require.Equal(t, 1, sub.BillingPeriodCount)
	require.Equal(t, types.PaymentTermsTypeDays, *sub.PaymentTermsType)
	require.Equal(t, 30, *sub.PaymentTermsDays)
	require.Len(t, sub.LineItems, 1)
	price := sub.LineItems[0].Price
	require.Equal(t, "prod_platform", price.ProductID)
	require.Equal(t, types.PRICE_UNIT_TYPE_FIAT, price.PriceUnitType)
	require.Equal(t, "100", price.Amount.String())
	require.Equal(t, types.BILLING_PERIOD_MONTHLY, price.BillingPeriod)
	require.True(t, sub.LineItems[0].StartDate.Equal(termStart))
	require.True(t, sub.LineItems[0].EndDate.Equal(termEnd))

	pobs, err := f.pobs.List(ctx, nil)
	require.NoError(t, err)
	require.Len(t, pobs, 1)
	require.Equal(t, "prod_platform", pobs[0].ProductID())
	require.Equal(t, "120", pobs[0].AllocatedAmount().String())
	require.Equal(t, types.PerformanceObligationStatusDraft, pobs[0].POBStatus())
}

func TestCompleteDraft_SkipInvoicing(t *testing.T) {
	for _, skip := range []bool{false, true} {
		t.Run(fmt.Sprintf("skip_invoicing %t", skip), func(t *testing.T) {
			ctx := testutil.SetupContext()
			f := newCompleteFixture(t, ctx, draftContract())
			req := completeRequest(false)
			req.SkipInvoicing = skip

			_, err := f.svc.CompleteDraft(ctx, "contract_1", req)
			require.NoError(t, err)

			require.Len(t, f.subs.created, 1)
			created := &subscription.Subscription{Settings: f.subs.created[0].Settings}
			require.Equal(t, skip, created.SkipsInvoicing())
		})
	}
}

func TestCompleteDraft_AnyFixedRecognition(t *testing.T) {
	onDelivery := platformPOB(0)
	onDelivery.RecognitionMethod = types.RecognitionMethodPointInTime
	tests := []struct {
		name   string
		charge dto.CreateContractChargeRequest
		pob    dto.CreatePOBRequest
	}{
		{name: "monthly charge on delivery", charge: platformCharge("1200", types.BILLING_PERIOD_MONTHLY, 1, recurringRemainder()), pob: onDelivery},
		{name: "one-time fee evenly", charge: platformCharge("500", "", 0, onceFixed("500")), pob: platformPOB(0)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testutil.SetupContext()
			f := newCompleteFixture(t, ctx, draftContract())
			req := completeRequest(false, tt.pob)
			req.Charges = []dto.CreateContractChargeRequest{tt.charge}

			_, err := f.svc.CompleteDraft(ctx, "contract_1", req)
			require.NoError(t, err)
			created, err := f.pobs.List(ctx, nil)
			require.NoError(t, err)
			require.Len(t, created, 1)
			require.Equal(t, tt.pob.RecognitionMethod, created[0].RecognitionMethod())
		})
	}
}

func TestCompleteDraft_OmittedTimezone(t *testing.T) {
	tests := []struct {
		name     string
		customer *dto.CreateCustomerRequest
		want     string
	}{
		{name: "existing customer's", want: "Asia/Kolkata"},
		{name: "new customer's", customer: &dto.CreateCustomerRequest{ExternalID: "acme", Name: "Acme", Timezone: "Europe/Berlin"}, want: "Europe/Berlin"},
		{name: "UTC for a new customer without one", customer: &dto.CreateCustomerRequest{ExternalID: "acme", Name: "Acme"}, want: "UTC"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testutil.SetupContext()
			f := newCompleteFixture(t, ctx, draftContract())
			req := completeRequest(false)
			req.Timezone = ""
			if tt.customer != nil {
				req.CustomerID = ""
				req.Customer = tt.customer
			}

			_, err := f.svc.CompleteDraft(ctx, "contract_1", req)
			require.NoError(t, err)
			require.Equal(t, tt.want, req.Timezone)
			if tt.customer != nil {
				require.Equal(t, tt.want, f.catalog.customers[0].Timezone)
			}
		})
	}
}

func TestCompleteDraft_CreatesCustomerAndCatalog(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newCompleteFixture(t, ctx, draftContract())
	req := completeRequest(false, dto.CreatePOBRequest{Name: "Agent usage", ProductLookupKey: "agent_usage",
		RecognitionMethod: types.RecognitionMethodStraightLine, ServiceStart: termStart, ServiceEnd: termEnd},
		dto.CreatePOBRequest{Name: "Onboarding", ProductLookupKey: "agent_usage", RecognitionMethod: types.RecognitionMethodPointInTime, ServiceStart: termStart})
	req.CustomerID = ""
	req.Customer = &dto.CreateCustomerRequest{ExternalID: "acme", Name: "Acme"}
	req.Products = []dto.CreateProductRequest{{Name: "Agent usage", LookupKey: "agent_usage"}}
	req.Charges = []dto.CreateContractChargeRequest{{ProductLookupKey: "agent_usage", TotalAmount: decimal.NewFromInt(24),
		BillingPeriod: types.BILLING_PERIOD_MONTHLY, BillingTerms: []dto.BillingTermInput{onceFixed("12"), recurringRemainder()}}}

	resp, err := f.svc.CompleteDraft(ctx, "contract_1", req)
	require.NoError(t, err)

	require.Equal(t, "cust_acme", resp.CustomerID)
	require.Equal(t, "Asia/Kolkata", f.catalog.customers[0].Timezone, "the customer bills in the contract's timezone")
	sub := f.subs.created[0]
	require.Equal(t, "cust_acme", sub.CustomerID)
	require.Len(t, sub.LineItems, 2)
	require.Equal(t, "prod_agent_usage", sub.LineItems[0].Price.ProductID, "the price belongs to the created product")

	pobs, err := f.pobs.List(ctx, nil)
	require.NoError(t, err)
	require.Len(t, pobs, 2)
	require.Equal(t, "prod_agent_usage", pobs[0].ProductID(), "the POB names the created product by lookup key")
	onboarding, ok := lo.Find(pobs, func(p *domainPOB.PerformanceObligation) bool {
		return p.RecognitionMethod() == types.RecognitionMethodPointInTime
	})
	require.True(t, ok)
	require.True(t, onboarding.ServiceEnd().Equal(termStart), "a point-in-time POB without a service end is delivered on its start")
}

func TestCompleteDraft_ActivatesFromTermStart(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newCompleteFixture(t, ctx, draftContract())

	resp, err := f.svc.CompleteDraft(ctx, "contract_1", completeRequest(true))
	require.NoError(t, err)
	require.Equal(t, types.ContractStatusActive, resp.ContractStatus)
	require.Len(t, f.subs.activated, 1)
	require.True(t, f.subs.activated[0].StartDate.Equal(termStart))
	require.Equal(t, []string{"subs_1"}, f.subs.billed, "activation bills the past periods at once")

	failed := newCompleteFixture(t, ctx, draftContract())
	failed.subs.activateErr = ierr.NewError("card declined").Mark(ierr.ErrInvalidOperation)
	_, err = failed.svc.CompleteDraft(ctx, "contract_1", completeRequest(true))
	require.Error(t, err)
	failed.subs.activateErr = nil
	_, err = failed.svc.CompleteDraft(ctx, "contract_1", completeRequest(true))
	require.True(t, ierr.IsInvalidOperation(err), "completion committed before the failed activation, so it is not repeated: %v", err)
	require.Len(t, failed.subs.created, 1, "the subscription is created once")
}

func TestCompleteDraft_Rejects(t *testing.T) {
	tests := []struct {
		name     string
		contract *domainContract.Builder
		req      func(*dto.CompleteDraftRequest)
		twice    bool
		wantErr  func(error) bool
	}{
		{name: "no customer", contract: draftContract(), wantErr: ierr.IsValidation, req: func(r *dto.CompleteDraftRequest) { r.CustomerID = "" }},
		{name: "customer twice", contract: draftContract(), wantErr: ierr.IsValidation, req: func(r *dto.CompleteDraftRequest) {
			r.Customer = &dto.CreateCustomerRequest{ExternalID: "acme"}
		}},
		{name: "no charges", contract: draftContract(), wantErr: ierr.IsValidation, req: func(r *dto.CompleteDraftRequest) {
			r.Charges = nil
		}},
		{name: "charge with product id and lookup key", contract: draftContract(), wantErr: ierr.IsValidation, req: func(r *dto.CompleteDraftRequest) {
			r.Charges[0].ProductLookupKey = "platform"
		}},
		{name: "charge for unknown product id", contract: draftContract(), wantErr: ierr.IsValidation, req: func(r *dto.CompleteDraftRequest) {
			r.Charges[0].ProductID = "prod_other_tenant"
		}},
		{name: "weekly charge over a term of part weeks", contract: draftContract(), wantErr: ierr.IsValidation, req: func(r *dto.CompleteDraftRequest) {
			r.Charges = []dto.CreateContractChargeRequest{platformCharge("1200", types.BILLING_PERIOD_WEEKLY, 1, recurringRemainder())}
		}},
		{name: "recurring term without a billing period", contract: draftContract(), wantErr: ierr.IsValidation, req: func(r *dto.CompleteDraftRequest) {
			r.Charges = []dto.CreateContractChargeRequest{platformCharge("1200", "", 0, recurringRemainder())}
		}},
		{name: "period count on a recurring term", contract: draftContract(), wantErr: ierr.IsValidation, req: func(r *dto.CompleteDraftRequest) {
			term := recurringRemainder()
			term.PeriodCount = lo.ToPtr(3)
			r.Charges = []dto.CreateContractChargeRequest{platformCharge("1200", types.BILLING_PERIOD_MONTHLY, 1, term)}
		}},
		{name: "charges every two and every three months", contract: draftContract(), wantErr: ierr.IsValidation, req: func(r *dto.CompleteDraftRequest) {
			r.Charges = []dto.CreateContractChargeRequest{platformCharge("1200", types.BILLING_PERIOD_MONTHLY, 2, recurringRemainder()), platformCharge("1200", types.BILLING_PERIOD_QUARTER, 1, recurringRemainder())}
		}},
		{name: "quarterly term starting off its quarter", contract: draftContract(), wantErr: ierr.IsValidation, req: func(r *dto.CompleteDraftRequest) {
			term := recurringRemainder()
			term.StartDate = lo.ToPtr(termStart.AddDate(0, 1, 0))
			r.Charges = []dto.CreateContractChargeRequest{platformCharge("900", types.BILLING_PERIOD_QUARTER, 1, term)}
		}},
		{name: "payment terms days without DAYS", contract: draftContract(), wantErr: ierr.IsValidation, req: func(r *dto.CompleteDraftRequest) {
			r.PaymentTermsType = lo.ToPtr(types.PaymentTermsTypeEndOfMonth)
		}},
		{name: "allocations short of the contract value", contract: draftContract(), wantErr: ierr.IsValidation, req: func(r *dto.CompleteDraftRequest) {
			r.PerformanceObligations = []dto.CreatePOBRequest{platformPOB(100)}
			r.ContractValue = decimal.NewFromInt(120)
		}},
		{name: "contract value finer than stored", contract: draftContract(), wantErr: ierr.IsValidation, req: func(r *dto.CompleteDraftRequest) {
			p := platformPOB(0)
			p.AllocatedAmount = decimal.RequireFromString("0.000000001")
			r.PerformanceObligations = []dto.CreatePOBRequest{p}
			r.ContractValue = p.AllocatedAmount
		}},
		{name: "unknown timezone", contract: draftContract(), wantErr: ierr.IsValidation, req: func(r *dto.CompleteDraftRequest) {
			r.Timezone = "Mars/Olympus"
		}},
		{name: "customer in another timezone", contract: draftContract(), wantErr: ierr.IsValidation, req: func(r *dto.CompleteDraftRequest) {
			r.Timezone = "UTC"
		}},
		{name: "terms that don't add up", contract: draftContract(), wantErr: ierr.IsValidation, req: func(r *dto.CompleteDraftRequest) {
			r.Charges = []dto.CreateContractChargeRequest{platformCharge("1200", "", 0, onceFixed("1000"))}
		}},
		{name: "two remainder terms", contract: draftContract(), wantErr: ierr.IsValidation, req: func(r *dto.CompleteDraftRequest) {
			r.Charges = []dto.CreateContractChargeRequest{platformCharge("1200", types.BILLING_PERIOD_MONTHLY, 1, recurringRemainder(), recurringRemainder())}
		}},
		{name: "manual milestone", contract: draftContract(), wantErr: ierr.IsValidation, req: func(r *dto.CompleteDraftRequest) {
			term := onceFixed("1200")
			term.BillTrigger = lo.ToPtr(types.InstalmentBillTriggerManual)
			r.Charges = []dto.CreateContractChargeRequest{platformCharge("1200", "", 0, term)}
		}},
		{name: "proportional split", contract: draftContract(), wantErr: ierr.IsValidation, req: func(r *dto.CompleteDraftRequest) {
			term := recurringRemainder()
			term.Split = lo.ToPtr(types.BillingTermSplitProportional)
			r.Charges = []dto.CreateContractChargeRequest{platformCharge("1200", types.BILLING_PERIOD_MONTHLY, 1, term)}
		}},
		{name: "recurring term over a part month", contract: draftContract(), wantErr: ierr.IsValidation, req: func(r *dto.CompleteDraftRequest) {
			r.TermEnd = termEnd.AddDate(0, 0, -1)
		}},
		{name: "no term start", contract: draftContract(), wantErr: ierr.IsValidation, req: func(r *dto.CompleteDraftRequest) {
			r.TermStart = nil
		}},
		{name: "term ends before it starts", contract: draftContract(), wantErr: ierr.IsValidation, req: func(r *dto.CompleteDraftRequest) {
			r.TermEnd = termStart.AddDate(0, 0, -1)
		}},
		{name: "two POBs with the same product and method", contract: draftContract(), wantErr: ierr.IsValidation, req: func(r *dto.CompleteDraftRequest) {
			r.PerformanceObligations = []dto.CreatePOBRequest{platformPOB(60), platformPOB(60)}
			r.ContractValue = decimal.NewFromInt(120)
		}},
		{name: "charge without a performance obligation", contract: draftContract(), wantErr: ierr.IsValidation, req: func(r *dto.CompleteDraftRequest) {
			r.PerformanceObligations = nil
		}},
		{name: "monthly charge with only an as-consumed POB", contract: draftContract(), wantErr: ierr.IsValidation, req: func(r *dto.CompleteDraftRequest) {
			p := platformPOB(0)
			p.RecognitionMethod = types.RecognitionMethodAsConsumed
			r.PerformanceObligations = []dto.CreatePOBRequest{p}
		}},
		{name: "straight-line POB without a service end", contract: draftContract(), wantErr: ierr.IsValidation, req: func(r *dto.CompleteDraftRequest) {
			p := platformPOB(0)
			p.ServiceEnd = time.Time{}
			r.PerformanceObligations = []dto.CreatePOBRequest{p}
		}},
		{name: "negative allocation", contract: draftContract(), wantErr: ierr.IsValidation, req: func(r *dto.CompleteDraftRequest) {
			r.PerformanceObligations = []dto.CreatePOBRequest{platformPOB(-1)}
		}},
		{name: "POB with product id and lookup key", contract: draftContract(), wantErr: ierr.IsValidation, req: func(r *dto.CompleteDraftRequest) {
			p := platformPOB(0)
			p.ProductLookupKey = "platform"
			r.PerformanceObligations = []dto.CreatePOBRequest{p}
		}},
		{name: "unknown product lookup key", contract: draftContract(), wantErr: ierr.IsValidation, req: func(r *dto.CompleteDraftRequest) {
			p := platformPOB(0)
			p.ProductID, p.ProductLookupKey = "", "missing"
			r.PerformanceObligations = []dto.CreatePOBRequest{p}
		}},
		{name: "unknown product id", contract: draftContract(), wantErr: ierr.IsValidation, req: func(r *dto.CompleteDraftRequest) {
			p := platformPOB(0)
			p.ProductID = "prod_other_tenant"
			r.PerformanceObligations = []dto.CreatePOBRequest{p}
		}},
		{name: "currency mismatch", contract: draftContract().WithCurrency("eur"), wantErr: ierr.IsValidation},
		{name: "not a draft", contract: domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).WithContractStatus(types.ContractStatusActive), wantErr: ierr.IsInvalidOperation},
		{name: "already completed", contract: draftContract(), twice: true, wantErr: ierr.IsInvalidOperation},
		{name: "extraction still running", contract: draftContract().WithExtractionStatus(types.ContractExtractionStatusProcessing), wantErr: ierr.IsInvalidOperation},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testutil.SetupContext()
			f := newCompleteFixture(t, ctx, tt.contract)
			req := completeRequest(false)
			if tt.req != nil {
				tt.req(req)
			}
			if tt.twice {
				_, err := f.svc.CompleteDraft(ctx, "contract_1", req)
				require.NoError(t, err)
			}

			_, err := f.svc.CompleteDraft(ctx, "contract_1", req)
			require.True(t, tt.wantErr(err), "got %v", err)
		})
	}
}

func TestChargeLineItems(t *testing.T) {
	type wantItem struct {
		period types.BillingPeriod
		count  int
		amount string
		start  time.Time
		end    *time.Time
	}
	apr := termStart.AddDate(0, 3, 0)
	jul := termStart.AddDate(0, 6, 0)
	tests := []struct {
		name   string
		charge dto.CreateContractChargeRequest
		want   []wantItem
	}{
		{name: "monthly", charge: platformCharge("1200", types.BILLING_PERIOD_MONTHLY, 1, recurringRemainder()),
			want: []wantItem{{types.BILLING_PERIOD_MONTHLY, 1, "100", termStart, &termEnd}}},
		{name: "deposit then the remainder quarterly", charge: platformCharge("10000", types.BILLING_PERIOD_QUARTER, 1, onceFixed("5000"), recurringRemainder()),
			want: []wantItem{
				{types.BILLING_PERIOD_ONETIME, 1, "5000", termStart, nil},
				{types.BILLING_PERIOD_QUARTER, 1, "1250", termStart, &termEnd},
			}},
		{name: "fixed term total split over quarters", charge: platformCharge("10000", types.BILLING_PERIOD_QUARTER, 1, dto.BillingTermInput{Kind: types.BillingTermKindRecurring,
			ValueType: types.BillingTermValueFixed, Value: lo.ToPtr(decimal.NewFromInt(10000)), InvoiceCadence: lo.ToPtr(types.InvoiceCadenceArrear)}),
			want: []wantItem{{types.BILLING_PERIOD_QUARTER, 1, "2500", termStart, &termEnd}}},
		{name: "deposit and a fixed quarterly term", charge: platformCharge("10000", types.BILLING_PERIOD_QUARTER, 1, onceFixed("5000"), dto.BillingTermInput{Kind: types.BillingTermKindRecurring,
			ValueType: types.BillingTermValueFixed, Value: lo.ToPtr(decimal.NewFromInt(5000)), InvoiceCadence: lo.ToPtr(types.InvoiceCadenceAdvance)}),
			want: []wantItem{
				{types.BILLING_PERIOD_ONETIME, 1, "5000", termStart, nil},
				{types.BILLING_PERIOD_QUARTER, 1, "1250", termStart, &termEnd},
			}},
		{name: "every two months", charge: platformCharge("1200", types.BILLING_PERIOD_MONTHLY, 2, recurringRemainder()),
			want: []wantItem{{types.BILLING_PERIOD_MONTHLY, 2, "200", termStart, &termEnd}}},
		{name: "annual", charge: platformCharge("1200", types.BILLING_PERIOD_ANNUAL, 1, recurringRemainder()),
			want: []wantItem{{types.BILLING_PERIOD_ANNUAL, 1, "1200", termStart, &termEnd}}},
		{name: "remainder keeps the exact share", charge: platformCharge("100000", types.BILLING_PERIOD_MONTHLY, 1, recurringRemainder()),
			want: []wantItem{{types.BILLING_PERIOD_MONTHLY, 1, "8333.3333333333333333", termStart, &termEnd}}},
		{name: "fixed term keeps the exact share", charge: platformCharge("100000", types.BILLING_PERIOD_MONTHLY, 1, dto.BillingTermInput{Kind: types.BillingTermKindRecurring,
			ValueType: types.BillingTermValueFixed, Value: lo.ToPtr(decimal.NewFromInt(100000)), InvoiceCadence: lo.ToPtr(types.InvoiceCadenceArrear)}),
			want: []wantItem{{types.BILLING_PERIOD_MONTHLY, 1, "8333.3333333333333333", termStart, &termEnd}}},
		{name: "quarterly from april", charge: platformCharge("900", types.BILLING_PERIOD_QUARTER, 1, func() dto.BillingTermInput {
			term := recurringRemainder()
			term.StartDate = lo.ToPtr(apr)
			return term
		}()),
			want: []wantItem{{types.BILLING_PERIOD_QUARTER, 1, "300", apr, &termEnd}}},
		{name: "monthly for the first half", charge: platformCharge("600", types.BILLING_PERIOD_MONTHLY, 1, func() dto.BillingTermInput {
			term := recurringRemainder()
			term.EndDate = lo.ToPtr(jul)
			return term
		}()),
			want: []wantItem{{types.BILLING_PERIOD_MONTHLY, 1, "100", termStart, &jul}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			items, err := chargeLineItems(completeRequest(false), 0, tt.charge, "prod_platform")
			require.NoError(t, err)
			require.Len(t, items, len(tt.want))
			for i, want := range tt.want {
				price := items[i].Price
				require.Equal(t, "prod_platform", price.ProductID)
				require.Equal(t, types.PRICE_TYPE_FIXED, price.Type)
				require.Equal(t, want.period, price.BillingPeriod)
				require.Equal(t, want.count, price.BillingPeriodCount)
				require.Equal(t, want.amount, price.Amount.String())
				require.True(t, items[i].StartDate.Equal(want.start), "start %s, want %s", items[i].StartDate, want.start)
				if want.end == nil {
					require.Nil(t, items[i].EndDate)
				} else {
					require.True(t, items[i].EndDate.Equal(*want.end))
				}
			}
		})
	}
}

func TestSubscriptionCadence(t *testing.T) {
	item := func(period types.BillingPeriod, count int) dto.CreateSubscriptionLineItemRequest {
		return dto.CreateSubscriptionLineItemRequest{Price: &dto.SubscriptionPriceCreateRequest{BillingPeriod: period, BillingPeriodCount: count}}
	}
	tests := []struct {
		name      string
		items     []dto.CreateSubscriptionLineItemRequest
		period    types.BillingPeriod
		count     int
		wantError bool
	}{
		{name: "monthly and quarterly", items: []dto.CreateSubscriptionLineItemRequest{item(types.BILLING_PERIOD_QUARTER, 1), item(types.BILLING_PERIOD_MONTHLY, 1)},
			period: types.BILLING_PERIOD_MONTHLY, count: 1},
		{name: "quarterly and annual", items: []dto.CreateSubscriptionLineItemRequest{item(types.BILLING_PERIOD_ANNUAL, 1), item(types.BILLING_PERIOD_QUARTER, 1)},
			period: types.BILLING_PERIOD_QUARTER, count: 1},
		{name: "every two months and a one-time fee", items: []dto.CreateSubscriptionLineItemRequest{item(types.BILLING_PERIOD_ONETIME, 1), item(types.BILLING_PERIOD_MONTHLY, 2)},
			period: types.BILLING_PERIOD_MONTHLY, count: 2},
		{name: "only one-time fees", items: []dto.CreateSubscriptionLineItemRequest{item(types.BILLING_PERIOD_ONETIME, 1)},
			period: types.BILLING_PERIOD_MONTHLY, count: 1},
		{name: "every two and every three months", items: []dto.CreateSubscriptionLineItemRequest{item(types.BILLING_PERIOD_MONTHLY, 2), item(types.BILLING_PERIOD_QUARTER, 1)},
			wantError: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			period, count, err := subscriptionCadence(tt.items)
			if tt.wantError {
				require.True(t, ierr.IsValidation(err), "got %v", err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.period, period)
			require.Equal(t, tt.count, count)
		})
	}
}

func TestCompleteDraft_UsesTheGivenPlan(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newCompleteFixture(t, ctx, draftContract())
	req := completeRequest(false)
	req.PlanID = "plan_enterprise"

	_, err := f.svc.CompleteDraft(ctx, "contract_1", req)
	require.NoError(t, err)

	sub := f.subs.created[0]
	require.Equal(t, "plan_enterprise", sub.PlanID)
	require.Nil(t, sub.IncludePriceIDs, "the given plan's prices are attached")
	require.Empty(t, f.plans.created, "the contracts plan is not created")
}

func TestContractPlanID_CreatesThePlanOnce(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newCompleteFixture(t, ctx, draftContract())

	first, err := f.svc.contractPlanID(ctx)
	require.NoError(t, err)
	second, err := f.svc.contractPlanID(ctx)
	require.NoError(t, err)

	require.Equal(t, first, second)
	require.Len(t, f.plans.created, 1)
	require.Equal(t, contractPlanLookupKey, f.plans.created[0].LookupKey)
}

func TestDraftingIsLoggedOnce(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newIngestFixture()
	logged := &loggedContracts{Repository: f.contracts}
	f.svc.contracts = logged

	id := extractedContract(t, ctx, f)
	_, err := f.svc.SaveReviewStep(ctx, id, types.ContractReviewStepOverview, &dto.SaveContractReviewRequest{Values: map[string]string{"contract_name": "Northwind MSA"}})
	require.NoError(t, err)
	require.Equal(t, []activity.Action{activity.ContractDrafted}, logged.actions)
}

func TestCompleteDraft_LogsOnlyTheActivation(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newCompleteFixture(t, ctx, draftContract())
	logged := &loggedContracts{Repository: f.svc.contracts}
	f.svc.contracts = logged

	_, err := f.svc.CompleteDraft(ctx, "contract_1", completeRequest(true))
	require.NoError(t, err)
	require.Equal(t, []activity.Action{activity.ContractActivated}, logged.actions)
}

func TestActivate(t *testing.T) {
	later := termStart.AddDate(0, 2, 0)
	tests := []struct {
		name     string
		complete bool
		start    time.Time
		want     time.Time
		wantErr  func(error) bool
	}{
		{name: "starts a completed draft on its term start", complete: true, start: later, want: later},
		{name: "a start mid-second begins on the whole second", complete: true, start: later.Add(400 * time.Millisecond), want: later},
		{name: "a draft not yet completed", start: later, wantErr: ierr.IsInvalidOperation},
		{name: "a start after the term ends", complete: true, start: termEnd.AddDate(0, 0, 1), wantErr: ierr.IsValidation},
		{name: "a start before the completed term start would add periods", complete: true, start: termStart.AddDate(0, -1, 0), wantErr: ierr.IsValidation},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testutil.SetupContext()
			f := newCompleteFixture(t, ctx, draftContract().WithTermEnd(lo.ToPtr(termEnd)))
			if tt.complete {
				_, err := f.svc.CompleteDraft(ctx, "contract_1", completeRequest(false))
				require.NoError(t, err)
			}

			resp, err := f.svc.Activate(ctx, "contract_1", &dto.ActivateContractRequest{TermStart: tt.start})
			if tt.wantErr != nil {
				require.True(t, tt.wantErr(err), "got %v", err)
				require.Empty(t, f.subs.activated)
				require.Empty(t, f.subs.billed)
				return
			}
			require.NoError(t, err)
			require.Equal(t, types.ContractStatusActive, resp.ContractStatus, "the response shows the contract active")
			require.True(t, resp.TermStart.Equal(tt.want), "term start %s, want %s", resp.TermStart, tt.want)
			require.Len(t, f.subs.activated, 1)
			require.True(t, f.subs.activated[0].StartDate.Equal(tt.want), "the subscription starts with the contract")
			require.Equal(t, []string{"subs_1"}, f.subs.billed, "activation bills the past periods at once")
		})
	}
}

// extractedDraft is a draft contract whose extraction read the customer's legal name as legalName.
func extractedDraft(t *testing.T, legalName string) *domainContract.Builder {
	result := northwind()
	result.Customer.LegalName = read(legalName, 99, 1, legalName)
	raw, err := json.Marshal(&extraction.Extraction{Result: result})
	require.NoError(t, err)
	return draftContract().WithExtractionStatus(types.ContractExtractionStatusCompleted).WithExtraction(raw)
}

// Completing a contract teaches its extracted legal name as an alias of the customer the person chose; a later
// completion under that name for another customer replaces it.
func TestCompleteDraft_LearnsTheCustomerAlias(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newCompleteFixture(t, ctx, extractedDraft(t, "Northwind Health, Inc."))
	key := customersuggestion.AliasKey("Northwind Health, Inc.", types.SuggestionSubjectContract)

	_, err := f.svc.CompleteDraft(ctx, "contract_1", completeRequest(false))
	require.NoError(t, err)
	got, err := f.aliases.Find(ctx, types.AliasEntityTypeCustomer, []string{key})
	require.NoError(t, err)
	require.Equal(t, map[string]string{key: "cust_1"}, got)
	rows, _, err := f.aliases.List(ctx, types.NewDefaultAliasFilter())
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, types.AliasSourceContract, rows[0].SourceType)
	require.Equal(t, "contract_1", rows[0].SourceID)

	// Another contract under the same name, completed for another customer.
	next := newCompleteFixture(t, ctx, extractedDraft(t, "NORTHWIND HEALTH INC"))
	next.svc.aliases = f.aliases
	req := completeRequest(false)
	req.CustomerID = "cust_2"
	_, err = next.svc.CompleteDraft(ctx, "contract_1", req)
	require.NoError(t, err)
	got, err = f.aliases.Find(ctx, types.AliasEntityTypeCustomer, []string{key})
	require.NoError(t, err)
	require.Equal(t, map[string]string{key: "cust_2"}, got, "the latest confirmation wins")
}

// A contract without an extraction teaches nothing.
func TestCompleteDraft_WithoutAnExtractionLearnsNothing(t *testing.T) {
	ctx := testutil.SetupContext()
	f := newCompleteFixture(t, ctx, draftContract())

	_, err := f.svc.CompleteDraft(ctx, "contract_1", completeRequest(false))
	require.NoError(t, err)
	rows, _, err := f.aliases.List(ctx, types.NewDefaultAliasFilter())
	require.NoError(t, err)
	require.Empty(t, rows)
}
