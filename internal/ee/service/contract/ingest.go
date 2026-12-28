package contract

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/activity"
	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/alias"
	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/ee/agents/services/extraction"
	contractagent "github.com/flexprice/flexprice/internal/ee/agents/services/extraction/contract"
	"github.com/flexprice/flexprice/internal/ee/agents/services/suggestion"
	customersuggestion "github.com/flexprice/flexprice/internal/ee/agents/services/suggestion/customer"
	pobsvc "github.com/flexprice/flexprice/internal/ee/service/pob"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	contractRepo "github.com/flexprice/flexprice/internal/repository/contract"
	"github.com/flexprice/flexprice/internal/storage"
	"github.com/flexprice/flexprice/internal/storage/storagetypes"
	"github.com/flexprice/flexprice/internal/temporal/models"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

const (
	contractKeyPrefix = "contracts"
	maxUploadBytes    = 20 << 20
	maxErrorLength    = 2000

	contractPlanLookupKey = "flexprice_contracts"
)

type ContractIngestService interface {
	Upload(ctx context.Context, req *UploadRequest) (*domainContract.Contract, error)
	DownloadDocument(ctx context.Context, contractID string) (*types.ContractDocument, []byte, error)
	Process(ctx context.Context, contractID string) error
	MarkFailed(ctx context.Context, contractID, reason string) error
	MatchCustomer(ctx context.Context, contractID string) error
	MarkCustomerMatchUnavailable(ctx context.Context, contractID, reason string) error
	GetReview(ctx context.Context, contractID string) (*dto.ContractReviewResponse, error)
	SaveReviewStep(ctx context.Context, contractID string, step types.ContractReviewStep, req *dto.SaveContractReviewRequest) (*dto.ContractReviewResponse, error)
	// GetReviewValidations lists what stops the reviewed contract from being created.
	GetReviewValidations(ctx context.Context, contractID string) (*dto.ContractValidationsResponse, error)
	// GetReviewSchedules returns what the reviewed contract will invoice, recognize and add to ARR once it is created.
	GetReviewSchedules(ctx context.Context, contractID string) (*dto.ContractSchedulesResponse, error)
	// CompleteDraft attaches a draft subscription and draft POBs to the draft contract, and activates the subscription when asked.
	// Without a request it builds one from the saved review, and activates.
	CompleteDraft(ctx context.Context, contractID string, req *dto.CompleteDraftRequest) (*dto.ContractResponse, error)
	// Activate starts a completed draft contract's subscriptions on the term start; the contract and its POBs follow them.
	Activate(ctx context.Context, contractID string, req *dto.ActivateContractRequest) (*dto.ContractResponse, error)
}

type UploadRequest struct {
	FileName string
	Data     []byte
}

type WorkflowStarter interface {
	ExecuteWorkflow(ctx context.Context, workflowType types.TemporalWorkflowType, params interface{}) (models.WorkflowRun, error)
}

type contractIngestService struct {
	contracts       contractRepo.Repository
	db              postgres.IClient
	subscriptions   interfaces.SubscriptionService
	contractService ContractService
	pobs            pobsvc.PerformanceObligationService
	customers       interfaces.CustomerService
	products        interfaces.ProductService
	plans           interfaces.PlanService
	storage         storage.Resolver
	extractor       extraction.ExtractionServiceInterface
	matcher         suggestion.SuggestionService[*customersuggestion.CustomerRequest]
	aliases         alias.Repository
	catalog         *productCatalog
	config          *config.Configuration
	logger          *logger.Logger
	starter         WorkflowStarter
	reviewThreshold int
}

func NewContractIngestService(
	contracts contractRepo.Repository,
	db postgres.IClient,
	subscriptions interfaces.SubscriptionService,
	contractService ContractService,
	pobs pobsvc.PerformanceObligationService,
	storageResolver storage.Resolver,
	extractor extraction.ExtractionServiceInterface,
	matcher suggestion.SuggestionService[*customersuggestion.CustomerRequest],
	aliases alias.Repository,
	customers interfaces.CustomerService,
	products interfaces.ProductService,
	plans interfaces.PlanService,
	cfg *config.Configuration,
	logger *logger.Logger,
) ContractIngestService {
	return &contractIngestService{
		contracts:       contracts,
		db:              db,
		subscriptions:   subscriptions,
		contractService: contractService,
		pobs:            pobs,
		customers:       customers,
		products:        products,
		plans:           plans,
		storage:         storageResolver,
		extractor:       extractor,
		matcher:         matcher,
		aliases:         aliases,
		catalog:         newProductCatalog(products),
		config:          cfg,
		logger:          logger,
		reviewThreshold: DefaultReviewThreshold,
	}
}

func (c *contractIngestService) Upload(ctx context.Context, req *UploadRequest) (*domainContract.Contract, error) {
	mediaType, err := c.validateUpload(req)
	if err != nil {
		return nil, err
	}

	store, err := c.storage.ForPlatform(ctx, storage.PurposeImport)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Contract uploads are not configured on this deployment").
			Mark(ierr.ErrServiceUnavailable)
	}

	id := types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CONTRACT)
	key := c.objectKey(ctx, id, mediaType)
	if _, err := store.Upload(ctx, &storagetypes.UploadRequest{
		Key:         key,
		Data:        req.Data,
		Format:      c.uploadFormat(mediaType),
		ContentType: mediaType,
	}); err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to store the contract file").
			Mark(ierr.ErrHTTPClient)
	}

	sum := sha256.Sum256(req.Data)
	now := clock.Now()
	contract := domainContract.NewBuilder(nil).
		WithID(id).
		WithTenantID(types.GetTenantID(ctx)).
		WithEnvironmentID(types.GetEnvironmentID(ctx)).
		WithContractStatus(types.ContractStatusDraft).
		WithStatus(types.StatusPublished).
		WithDocument(&types.ContractDocument{
			Key:       key,
			FileName:  c.uploadFileName(req.FileName),
			MediaType: mediaType,
			SizeBytes: int64(len(req.Data)),
			SHA256:    hex.EncodeToString(sum[:]),
		}).
		WithExtractionStatus(types.ContractExtractionStatusPending).
		WithCreatedAt(now).
		WithUpdatedAt(now).
		Build()
	cleanupCtx := context.WithoutCancel(ctx)
	if err := c.contracts.Create(activity.WithAction(ctx, id, activity.ContractDrafted), contract); err != nil {
		if delErr := store.Delete(cleanupCtx, key); delErr != nil {
			c.logger.Error(ctx, "contract upload cleanup failed", "error", delErr, "contract_id", id, "key", key)
		}
		return nil, err
	}

	if err := c.enqueue(ctx, id); err != nil {
		c.logger.Error(ctx, "contract extraction enqueue failed", "error", err, "contract_id", id)
		if markErr := c.MarkFailed(cleanupCtx, id, "Could not start processing the contract"); markErr != nil {
			c.logger.Error(ctx, "contract extraction mark failed", "error", markErr, "contract_id", id)
		}
		return nil, err
	}

	c.logger.Info(ctx, "contract uploaded", "contract_id", id, "media_type", mediaType, "size_bytes", len(req.Data))
	return contract, nil
}

func (c *contractIngestService) DownloadDocument(ctx context.Context, contractID string) (*types.ContractDocument, []byte, error) {
	contract, err := c.contracts.GetByID(ctx, contractID)
	if err != nil {
		return nil, nil, err
	}
	doc := contract.Document()
	if doc == nil || doc.Key == "" {
		return nil, nil, ierr.NewError("contract has no document").
			WithHint("This contract was not created from an uploaded file").
			Mark(ierr.ErrNotFound)
	}

	data, err := c.readFile(ctx, doc.Key)
	if err != nil {
		return nil, nil, err
	}
	return doc, data, nil
}

func (c *contractIngestService) readFile(ctx context.Context, key string) ([]byte, error) {
	store, err := c.storage.ForPlatform(ctx, storage.PurposeImport)
	if err != nil {
		return nil, err
	}
	data, err := store.Download(ctx, key)
	if ierr.IsNotFound(err) {
		return nil, err
	}
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to read the contract file").
			Mark(ierr.ErrHTTPClient)
	}
	return data, nil
}

func (c *contractIngestService) Process(ctx context.Context, contractID string) error {
	contract, err := c.contracts.GetByID(ctx, contractID)
	if err != nil {
		return err
	}
	if contract.ExtractionStatus() == types.ContractExtractionStatusCompleted {
		return nil
	}
	doc := contract.Document()
	if doc == nil || doc.Key == "" {
		return ierr.NewError("contract has no document").
			WithHint("Upload a contract file before extracting it").
			Mark(ierr.ErrInvalidOperation)
	}

	contract = domainContract.NewBuilder(contract).
		WithExtractionStatus(types.ContractExtractionStatusProcessing).
		WithExtractionError("").
		Build()
	if err := c.contracts.Update(ctx, contract); err != nil {
		return err
	}

	data, err := c.readFile(ctx, doc.Key)
	if err != nil {
		return err
	}

	out, err := c.extractor.Extract(ctx, &extraction.ExtractRequest{
		FileName:  doc.FileName,
		MediaType: doc.MediaType,
		Data:      data,
	})
	if err != nil {
		return err
	}
	if err := c.enrich(out.Result); err != nil {
		return err
	}

	out.Result.CustomerMatch = c.initialMatch()
	raw, err := json.Marshal(out)
	if err != nil {
		return ierr.WithError(err).
			WithHint("Failed to save the extraction").
			Mark(ierr.ErrInternal)
	}

	contract = domainContract.NewBuilder(contract).
		WithExtraction(raw).
		WithExtractionStatus(types.ContractExtractionStatusCompleted).
		WithName(suggestedContractName(out.Result)).
		Build()
	if err := c.contracts.Update(ctx, contract); err != nil {
		return err
	}

	c.logger.Info(ctx, "contract extraction completed", "contract_id", contractID, "model", out.Model)
	return nil
}

func (c *contractIngestService) MarkFailed(ctx context.Context, contractID, reason string) error {
	contract, err := c.contracts.GetByID(ctx, contractID)
	if err != nil {
		return err
	}
	if contract.ExtractionStatus() == types.ContractExtractionStatusCompleted {
		return nil
	}
	err = c.contracts.MarkExtractionFailed(ctx, contractID, c.truncate(reason, maxErrorLength))
	if ierr.IsNotFound(err) {
		return nil
	}
	return err
}

func (c *contractIngestService) enqueue(ctx context.Context, contractID string) error {
	starter := c.starter
	if starter == nil {
		if global := temporalservice.GetGlobalTemporalService(); global != nil {
			starter = global
		}
	}
	if starter == nil {
		return ierr.NewError("temporal service not available").
			WithHint("Contract processing is not available on this deployment").
			Mark(ierr.ErrServiceUnavailable)
	}
	_, err := starter.ExecuteWorkflow(ctx, types.TemporalContractExtractionWorkflow, models.ContractExtractionWorkflowInput{
		ContractID: contractID,
	})
	return err
}

func (c *contractIngestService) objectKey(ctx context.Context, contractID, mediaType string) string {
	name := path.Join(contractKeyPrefix, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), contractID+c.extensionFor(mediaType))
	if prefix := strings.Trim(c.config.FlexpriceS3Imports.KeyPrefix, "/"); prefix != "" {
		return prefix + "/" + name
	}
	return name
}

func (c *contractIngestService) validateUpload(req *UploadRequest) (string, error) {
	if req == nil || len(req.Data) == 0 {
		return "", ierr.NewError("file is required").
			WithHint("Upload a contract file").
			Mark(ierr.ErrValidation)
	}
	if len(req.Data) > maxUploadBytes {
		return "", ierr.NewError("file too large").
			WithHintf("Contract files must be %d MB or smaller", maxUploadBytes>>20).
			Mark(ierr.ErrValidation)
	}

	mediaType, _, _ := strings.Cut(http.DetectContentType(req.Data), ";")
	switch mediaType {
	case contractagent.MediaTypePDF, contractagent.MediaTypePNG, contractagent.MediaTypeJPEG:
		return mediaType, nil
	default:
		return "", ierr.NewErrorf("unsupported file type %q", mediaType).
			WithHint("Upload a PDF, PNG or JPG file").
			Mark(ierr.ErrValidation)
	}
}

func (c *contractIngestService) extensionFor(mediaType string) string {
	switch mediaType {
	case contractagent.MediaTypePNG:
		return ".png"
	case contractagent.MediaTypeJPEG:
		return ".jpg"
	default:
		return ".pdf"
	}
}

func (c *contractIngestService) uploadFormat(mediaType string) storagetypes.UploadFormat {
	if mediaType == contractagent.MediaTypePDF {
		return storagetypes.UploadFormatPDF
	}
	return ""
}

func (c *contractIngestService) truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "")
}

func (c *contractIngestService) uploadFileName(name string) string {
	if n := strings.TrimSpace(name); n != "" {
		return n
	}
	return "contract.pdf"
}

func (c *contractIngestService) CompleteDraft(ctx context.Context, contractID string, req *dto.CompleteDraftRequest) (*dto.ContractResponse, error) {
	if req == nil {
		var err error
		req, err = c.reviewedDraft(ctx, contractID)
		if err != nil {
			return nil, err
		}
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}

	// Subscriptions start on a whole second, so the contract's term does too.
	req.TermStart = lo.ToPtr(req.TermStart.Truncate(time.Second))

	var customerID string
	err := c.db.WithTx(ctx, func(ctx context.Context) error {
		// The lock serializes completions of one contract, so a double submit can't create two subscriptions.
		if err := c.db.LockWithWait(ctx, postgres.LockRequest{Key: "contract_complete:" + contractID}); err != nil {
			return err
		}
		contract, err := c.contracts.GetByID(ctx, contractID)
		if err != nil {
			return err
		}
		if err := c.canCompleteDraft(ctx, contract, req); err != nil {
			return err
		}

		customerID, err = c.contractCustomer(ctx, req)
		if err != nil {
			return err
		}

		productIDs, err := c.createProducts(ctx, req.Products)
		if err != nil {
			return err
		}

		var lineItems []dto.CreateSubscriptionLineItemRequest
		for i, charge := range req.Charges {
			productID, err := c.resolveProduct(ctx, charge.ProductID, charge.ProductLookupKey, productIDs)
			if err != nil {
				return err
			}

			items, err := chargeLineItems(req, i, charge, productID)
			if err != nil {
				return err
			}
			lineItems = append(lineItems, items...)
		}

		period, periodCount, err := subscriptionCadence(lineItems)
		if err != nil {
			return err
		}

		subReq := dto.CreateSubscriptionRequest{
			CustomerID:         customerID,
			PlanID:             req.PlanID,
			Currency:           req.Currency,
			StartDate:          req.TermStart,
			EndDate:            lo.ToPtr(req.TermEnd),
			BillingPeriod:      period,
			BillingPeriodCount: periodCount,
			BillingCycle:       types.BillingCycleAnniversary,
			SubscriptionStatus: types.SubscriptionStatusDraft,
			LineItems:          lineItems,
			PaymentTermsType:   req.PaymentTermsType,
			PaymentTermsDays:   req.PaymentTermsDays,
		}
		if req.SkipInvoicing {
			subReq.Settings = &types.SettingsOverride{
				SubscriptionConfig: &types.SubscriptionConfigOverride{SkipInvoicing: lo.ToPtr(true)},
			}
		}
		if subReq.PlanID == "" {
			subReq.PlanID, err = c.contractPlanID(ctx)
			if err != nil {
				return err
			}
			subReq.IncludePriceIDs = lo.ToPtr([]string{})
		}

		sub, err := c.subscriptions.CreateSubscription(ctx, subReq)
		if err != nil {
			return err
		}

		if err := c.contracts.CreateAssociation(ctx, domainContract.NewAssociationBuilder(nil).
			WithID(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CONTRACT_ASSOCIATION)).
			WithContractID(contract.ID()).
			WithEntityType(types.RevRecEntityTypeSubscription).
			WithEntityID(sub.ID).
			WithStatus(types.StatusPublished).
			WithCreatedAt(clock.Now()).
			Build()); err != nil {
			return err
		}

		completed := domainContract.NewBuilder(contract).
			WithCustomerID(customerID).
			WithCurrency(req.Currency).
			WithContractValue(lo.ToPtr(req.ContractValue)).
			WithTermStart(req.TermStart).
			WithTermEnd(lo.ToPtr(req.TermEnd)).
			Build()
		if err := c.contracts.Update(ctx, completed); err != nil {
			return err
		}

		pobs, err := c.resolvePOBProducts(ctx, req.PerformanceObligations, productIDs, lineItems)
		if err != nil {
			return err
		}
		_, err = c.pobs.CreateForContract(ctx, completed, pobs)
		return err
	})
	if err != nil {
		return nil, err
	}
	c.learnCustomer(ctx, contractID, customerID)

	// Activation runs after completion commits: it may collect payment, and a failed activation leaves a completed
	// draft to activate again rather than one that completes twice.
	if req.Activate {
		if err := c.activate(ctx, contractID, *req.TermStart); err != nil {
			return nil, err
		}
	}
	return c.contractService.GetContract(ctx, contractID)
}

// reviewedDraft is the saved review as a request, refused while anything stops the contract from being created.
func (c *contractIngestService) reviewedDraft(ctx context.Context, contractID string) (*dto.CompleteDraftRequest, error) {
	ctx = types.WithForceWriter(ctx)
	contract, out, doc, err := c.loadReview(ctx, contractID)
	if err != nil {
		return nil, err
	}
	req, validations, err := c.buildDraft(ctx, contract, out, doc)
	if err != nil {
		return nil, err
	}
	if err := c.canCompleteDraft(ctx, contract, req); err != nil {
		return nil, err
	}
	if len(validations) > 0 {
		return nil, ierr.NewError("contract review is not finished").
			WithHint("Fix what is left on the review before creating the contract").
			WithReportableDetails(map[string]any{"validations": validations}).
			Mark(ierr.ErrValidation)
	}
	return req, nil
}

// learnCustomer remembers the extracted legal name of a completed contract as an alias of the customer the person
// completed it for, so the next contract under that name resolves to it. It runs after completion commits, through
// the alias repository's latest-wins create: the person's choice replaces an older alias, and a concurrent
// confirmation of the same name keeps its own. A failure is logged: the contract is complete.
func (c *contractIngestService) learnCustomer(ctx context.Context, contractID, customerID string) {
	if c.aliases == nil {
		return
	}
	_, out, err := c.loadExtraction(ctx, contractID)
	if err == nil && out != nil {
		key := customersuggestion.AliasKey(out.Result.Customer.LegalName.Value, types.SuggestionSubjectContract)
		if key == "" {
			return
		}
		err = c.aliases.Create(ctx, &alias.Alias{
			ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_ALIAS),
			EntityID:        customerID,
			EntityType:      types.AliasEntityTypeCustomer,
			ValueNormalized: key,
			SourceType:      types.AliasSourceContract,
			SourceID:        contractID,
			EnvironmentID:   types.GetEnvironmentID(ctx),
			BaseModel:       types.GetDefaultBaseModel(ctx),
		})
	}
	if err != nil {
		c.logger.Error(ctx, "failed to learn the contract customer alias", "error", err, "contract_id", contractID)
	}
}

func (c *contractIngestService) Activate(ctx context.Context, contractID string, req *dto.ActivateContractRequest) (*dto.ContractResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if err := c.activate(ctx, contractID, req.TermStart); err != nil {
		return nil, err
	}
	return c.contractService.GetContract(ctx, contractID)
}

// activate starts a completed draft contract and its subscriptions on termStart, on or after the completed term start.
func (c *contractIngestService) activate(ctx context.Context, contractID string, termStart time.Time) error {
	// Subscriptions start on a whole second, so the contract's term does too.
	termStart = termStart.Truncate(time.Second)

	return c.db.WithTx(ctx, func(ctx context.Context) error {
		// Same lock as completion, so activation reads the contract completion committed.
		if err := c.db.LockWithWait(ctx, postgres.LockRequest{Key: "contract_complete:" + contractID}); err != nil {
			return err
		}
		contract, err := c.contracts.GetByID(ctx, contractID)
		if err != nil {
			return err
		}
		if contract.ContractStatus() != types.ContractStatusDraft {
			return ierr.NewError("contract is not a draft").
				WithHint("Only a draft contract can be activated").
				WithReportableDetails(map[string]any{"contract_status": contract.ContractStatus()}).
				Mark(ierr.ErrInvalidOperation)
		}
		// The charges' per-period prices are split over the completed term; an earlier start would add periods.
		if contract.TermStart() != nil && termStart.Before(contract.TermStart().Truncate(time.Second)) {
			return ierr.NewError("term_start must not be before the contract's term start").
				WithHint("Start the contract on or after the term start it was completed with").
				WithReportableDetails(map[string]any{"term_start": contract.TermStart()}).
				Mark(ierr.ErrValidation)
		}
		if contract.TermEnd() != nil && !contract.TermEnd().After(termStart) {
			return ierr.NewError("term_start must be before the contract's term end").
				WithHint("Start the contract before its term ends").
				Mark(ierr.ErrValidation)
		}

		linked, err := c.contracts.ListAssociations(ctx, contractID)
		if err != nil {
			return err
		}
		subIDs := lo.FilterMap(linked, func(a *domainContract.Association, _ int) (string, bool) {
			return a.EntityID(), a.EntityType() == types.RevRecEntityTypeSubscription
		})
		if len(subIDs) == 0 {
			return ierr.NewError("contract is not completed").
				WithHint("Complete the draft contract before activating it").
				Mark(ierr.ErrInvalidOperation)
		}

		activated := domainContract.NewBuilder(contract).
			WithContractStatus(types.ContractStatusActive).
			WithTermStart(lo.ToPtr(termStart)).
			Build()
		if err := c.contracts.Update(activity.WithAction(ctx, contractID, activity.ContractActivated), activated); err != nil {
			return err
		}
		for _, id := range subIDs {
			if _, err := c.subscriptions.ActivateDraftSubscription(ctx, id, dto.ActivateDraftSubscriptionRequest{StartDate: lo.ToPtr(termStart)}); err != nil {
				return err
			}
		}

		// A backdated start owes invoices for every past period: bill them once the activation commits.
		bill := func() {
			ctx := types.WithoutDBTransaction(ctx)
			for _, id := range subIDs {
				if _, err := c.subscriptions.TriggerSubscriptionWorkflow(ctx, id); err != nil {
					c.logger.Error(ctx, "billing run after contract activation failed; the scheduled run will catch up",
						"error", err, "contract_id", contractID, "subscription_id", id)
				}
			}
		}
		if !types.RegisterPostCommit(ctx, bill) {
			bill()
		}
		return nil
	})
}

// canCompleteDraft checks the contract is a draft with no subscription or running extraction, and agrees with the requested currency.
func (c *contractIngestService) canCompleteDraft(ctx context.Context, contract *domainContract.Contract, req *dto.CompleteDraftRequest) error {
	created, err := c.isCreated(ctx, contract)
	if err != nil {
		return err
	}
	if created {
		return ierr.NewError("contract is already completed").
			WithHint("Only a draft contract without a subscription can be completed").
			WithReportableDetails(map[string]any{"contract_status": contract.ContractStatus()}).
			Mark(ierr.ErrInvalidOperation)
	}

	if status := contract.ExtractionStatus(); status == types.ContractExtractionStatusPending || status == types.ContractExtractionStatusProcessing {
		return ierr.NewError("contract extraction is still running").
			WithHint("Wait for the extraction to finish before completing the contract").
			Mark(ierr.ErrInvalidOperation)
	}

	if contract.Currency() != "" && !strings.EqualFold(contract.Currency(), req.Currency) {
		return ierr.NewError("currency does not match the contract").
			WithHintf("Use the contract's currency %s", contract.Currency()).
			Mark(ierr.ErrValidation)
	}

	return nil
}

// isCreated reports whether the contract is no longer a draft, or a draft that already has its subscription: one
// whose activation failed.
func (c *contractIngestService) isCreated(ctx context.Context, contract *domainContract.Contract) (bool, error) {
	if contract.ContractStatus() != types.ContractStatusDraft {
		return true, nil
	}
	linked, err := c.contracts.ListAssociations(ctx, contract.ID())
	return len(linked) > 0, err
}

// contractCustomer puts the customer in the contract's timezone, since the subscription takes it from the customer.
// An omitted contract timezone takes the customer's, else UTC.
func (c *contractIngestService) contractCustomer(ctx context.Context, req *dto.CompleteDraftRequest) (string, error) {
	if req.Customer != nil {
		req.Timezone = lo.CoalesceOrEmpty(req.Timezone, req.Customer.Timezone, types.DefaultTimezone)
		create := *req.Customer
		create.Timezone = req.Timezone
		customer, err := c.customers.CreateCustomer(ctx, create)
		if err != nil {
			return "", err
		}
		return customer.ID, nil
	}

	customer, err := c.customers.GetCustomer(ctx, req.CustomerID)
	if err != nil {
		return "", err
	}

	timezone := lo.CoalesceOrEmpty(customer.Timezone, types.DefaultTimezone)
	req.Timezone = lo.CoalesceOrEmpty(req.Timezone, timezone)
	if timezone != req.Timezone {
		return "", ierr.NewError("timezone does not match the customer").
			WithHint("The customer's and contract timezone are not matching, please fix that.").
			Mark(ierr.ErrValidation)
	}
	return customer.ID, nil
}

func (c *contractIngestService) createProducts(ctx context.Context, reqs []dto.CreateProductRequest) (map[string]string, error) {
	productIDs := make(map[string]string, len(reqs))
	for _, req := range reqs {
		product, err := c.products.CreateProduct(ctx, req)
		if err != nil {
			return nil, err
		}
		productIDs[product.LookupKey] = product.ID
	}

	return productIDs, nil
}

// resolveProduct finds a product created in the request by lookup key, or checks id is a published product.
func (c *contractIngestService) resolveProduct(ctx context.Context, id, lookupKey string, productIDs map[string]string) (string, error) {
	if lookupKey != "" {
		created, ok := productIDs[lookupKey]
		if !ok {
			return "", ierr.NewError("no product created with the lookup key").
				WithHint("product_lookup_key must match a product in the request's products").
				WithReportableDetails(map[string]any{"product_lookup_key": lookupKey}).
				Mark(ierr.ErrValidation)
		}
		return created, nil
	}

	_, err := c.catalog.Get(ctx, id)
	if ierr.IsNotFound(err) {
		return "", ierr.WithError(err).
			WithHint("The product was not found").
			WithReportableDetails(map[string]any{"product_id": id}).
			Mark(ierr.ErrValidation)
	}
	if err != nil {
		return "", err
	}

	return id, nil
}

// resolvePOBProducts names each POB's product by id. Invoice lines find their POB by product and recognition method,
// so two POBs can't share both, and every charge's line items need one.
func (c *contractIngestService) resolvePOBProducts(ctx context.Context, reqs []dto.CreatePOBRequest, productIDs map[string]string, lineItems []dto.CreateSubscriptionLineItemRequest) ([]dto.CreatePOBRequest, error) {
	resolved := make([]dto.CreatePOBRequest, 0, len(reqs))
	seen := map[string]bool{}
	for _, req := range reqs {
		productID, err := c.resolveProduct(ctx, req.ProductID, req.ProductLookupKey, productIDs)
		if err != nil {
			return nil, err
		}

		key := productID + ":" + string(req.RecognitionMethod)
		if seen[key] {
			return nil, ierr.NewError("two performance obligations have the same product and recognition method").
				WithHint("Invoice lines are matched to a performance obligation by product and recognition method; keep one obligation per pair").
				WithReportableDetails(map[string]any{"product_id": productID, "recognition_method": req.RecognitionMethod}).
				Mark(ierr.ErrValidation)
		}
		seen[key] = true

		req.ProductID = productID
		resolved = append(resolved, req)
	}

	// e.g. a monthly platform charge needs a straight_line or a point_in_time POB for the platform product.
	for _, li := range lineItems {
		methods := pobsvc.RecognitionMethods(li.Price.Type, li.Price.BillingPeriod)
		if !lo.SomeBy(methods, func(m types.RecognitionMethod) bool { return seen[li.Price.ProductID+":"+string(m)] }) {
			return nil, ierr.NewError("a charge has no performance obligation for its product and recognition method").
				WithHint("Add a performance obligation with the charge's product and recognition method").
				WithReportableDetails(map[string]any{"product_id": li.Price.ProductID, "recognition_methods": methods}).
				Mark(ierr.ErrValidation)
		}
	}

	return resolved, nil
}

// contractPlanID returns the environment's shared plan with no prices, creating it on first use.
func (c *contractIngestService) contractPlanID(ctx context.Context) (string, error) {
	// The lock stops two first completions in an environment from both creating the plan.
	if err := c.db.LockWithWait(ctx, postgres.LockRequest{Key: "contract_plan:" + types.GetEnvironmentID(ctx)}); err != nil {
		return "", err
	}

	filter := types.NewPlanFilter()
	filter.LookupKey = lo.ToPtr(contractPlanLookupKey)
	plans, err := c.plans.GetPlans(ctx, filter)
	if err != nil {
		return "", err
	}
	if len(plans.Items) > 0 {
		return plans.Items[0].ID, nil
	}

	created, err := c.plans.CreatePlan(ctx, dto.CreatePlanRequest{
		Name:        "Contracts",
		LookupKey:   contractPlanLookupKey,
		Description: "Subscriptions created from contracts. It has no prices; each contract adds its own.",
	})
	if err != nil {
		return "", err
	}
	return created.ID, nil
}

// periodsTo returns how many charge billing periods t is after the term start, and false when t is not a period edge.
// Edges are compared to the second.
func periodsTo(req *dto.CompleteDraftRequest, t time.Time, period types.BillingPeriod, count int) (int, bool, error) {
	t = t.Truncate(time.Second)
	edge := *req.TermStart
	for periods := 0; ; periods++ {
		if edge.Truncate(time.Second).Equal(t) {
			return periods, true, nil
		}
		if edge.After(t) {
			return 0, false, nil
		}

		next, err := types.NextBillingDate(&types.NextBillingDateParams{
			CurrentPeriodStart: edge,
			BillingAnchor:      *req.TermStart,
			Unit:               count,
			Period:             period,
			Timezone:           req.Timezone,
		})
		if err != nil {
			return 0, false, err
		}
		edge = next
	}
}

// chargeLineItems turns each of the charge's billing terms into a line item with a new fixed price of the product.
// A term's value is its total, split evenly over its instalments and not rounded, e.g. 100,000 over a year, monthly →
// 8,333.3333…; invoices round it.
func chargeLineItems(req *dto.CompleteDraftRequest, index int, charge dto.CreateContractChargeRequest, productID string) ([]dto.CreateSubscriptionLineItemRequest, error) {
	total := charge.TotalAmount
	if !total.IsPositive() || !total.Equal(types.RoundToCurrencyPrecision(total, req.Currency)) {
		return nil, ierr.Validationf("charges[%d].total_amount: must be greater than 0 and rounded to %s", index, req.Currency)
	}

	items := make([]dto.CreateSubscriptionLineItemRequest, len(charge.BillingTerms))
	remainder, remainderInstalments := -1, 0
	billed := decimal.Zero
	for j, in := range charge.BillingTerms {
		fail := func(field, reason string) error {
			return ierr.Validationf("charges[%d].billing_terms[%d].%s: %s", index, j, field, reason)
		}
		if err := checkTermValue(req.Currency, in, fail); err != nil {
			return nil, err
		}

		items[j] = dto.CreateSubscriptionLineItemRequest{
			Price: &dto.SubscriptionPriceCreateRequest{
				ProductID:     productID,
				Type:          types.PRICE_TYPE_FIXED,
				PriceUnitType: types.PRICE_UNIT_TYPE_FIAT,
				BillingModel:  types.BILLING_MODEL_FLAT_FEE,
				Description:   charge.Description,
			},
			Quantity:    decimal.NewFromInt(1),
			DisplayName: charge.DisplayName,
			Metadata:    lo.Assign(charge.Metadata, map[string]string(in.Metadata)),
		}

		var instalments int
		var err error
		switch in.Kind {
		case types.BillingTermKindOnce:
			instalments, err = onceTerm(req, in, &items[j], fail)
		case types.BillingTermKindRecurring:
			instalments, err = recurringTerm(req, charge, in, &items[j], fail)
		default:
			err = fail("kind", "must be once or recurring")
		}
		if err != nil {
			return nil, err
		}

		if in.ValueType == types.BillingTermValueRemainder {
			if remainder >= 0 {
				return nil, fail("value_type", "only one term can be the remainder")
			}
			remainder, remainderInstalments = j, instalments
			continue
		}
		items[j].Price.Amount = lo.ToPtr(in.Value.Div(decimal.NewFromInt(int64(instalments))))
		billed = billed.Add(*in.Value)
	}

	if remainder < 0 {
		if !billed.Equal(total) {
			return nil, ierr.Validationf("charges[%d].billing_terms: add up to %s, not the total_amount of %s; adjust them or add a remainder term", index, billed, total)
		}
		return items, nil
	}

	// The remainder term gets what the fixed terms leave, evenly over its instalments.
	left := total.Sub(billed)
	amount := left.Div(decimal.NewFromInt(int64(remainderInstalments)))
	if !amount.IsPositive() {
		return nil, ierr.Validationf("charges[%d].billing_terms[%d].value_type: the other terms leave %s of the total_amount of %s for the remainder", index, remainder, left, total)
	}
	items[remainder].Price.Amount = &amount
	return items, nil
}

func checkTermValue(currency string, in dto.BillingTermInput, fail func(field, reason string) error) error {
	switch in.ValueType {
	case types.BillingTermValueFixed:
		if in.Value == nil || !in.Value.IsPositive() || !in.Value.Equal(types.RoundToCurrencyPrecision(*in.Value, currency)) {
			return fail("value", "must be greater than 0 and rounded to "+currency)
		}
	case types.BillingTermValueRemainder:
		if in.Value != nil {
			return fail("value", "a remainder term takes no value")
		}
	case types.BillingTermValuePercentage:
		return fail("value_type", "percentage terms are not supported yet")
	default:
		return fail("value_type", "must be fixed or remainder")
	}

	if in.InstalmentInvoicing != nil && *in.InstalmentInvoicing != types.InstalmentDeliverySubscriptionInvoice {
		return fail("instalment_invoicing", "only subscription_invoice is supported for charges")
	}
	if in.InvoiceLabel != nil {
		return fail("invoice_label", "is not supported for charges")
	}
	return nil
}

// onceTerm bills the item once on bill_on, the term start by default.
func onceTerm(req *dto.CompleteDraftRequest, in dto.BillingTermInput, item *dto.CreateSubscriptionLineItemRequest, fail func(field, reason string) error) (int, error) {
	for _, f := range []struct {
		name string
		set  bool
	}{
		{"start_date", in.StartDate != nil},
		{"end_date", in.EndDate != nil},
		{"period_count", in.PeriodCount != nil},
		{"invoice_cadence", in.InvoiceCadence != nil},
		{"split", in.Split != nil},
	} {
		if f.set {
			return 0, fail(f.name, "is not used by once terms")
		}
	}

	if lo.FromPtrOr(in.BillTrigger, types.InstalmentBillTriggerDate) != types.InstalmentBillTriggerDate {
		return 0, fail("bill_trigger", "only date is supported for charges")
	}

	billOn := lo.FromPtrOr(in.BillOn, *req.TermStart)
	if billOn.Before(*req.TermStart) || !billOn.Before(req.TermEnd) {
		return 0, fail("bill_on", "must fall within the contract term")
	}

	item.Price.BillingPeriod = types.BILLING_PERIOD_ONETIME
	item.Price.BillingPeriodCount = 1
	item.Price.InvoiceCadence = types.InvoiceCadenceAdvance
	item.StartDate = lo.ToPtr(billOn)
	return 1, nil
}

// recurringTerm bills the item every charge billing period, e.g. a year on a quarterly charge → 4 instalments.
func recurringTerm(req *dto.CompleteDraftRequest, charge dto.CreateContractChargeRequest, in dto.BillingTermInput, item *dto.CreateSubscriptionLineItemRequest, fail func(field, reason string) error) (int, error) {
	if charge.BillingPeriod == "" {
		return 0, fail("kind", "a recurring term needs the charge's billing_period")
	}
	for _, f := range []struct {
		name string
		set  bool
	}{
		{"bill_trigger", in.BillTrigger != nil},
		{"bill_on", in.BillOn != nil},
		{"period_count", in.PeriodCount != nil},
	} {
		if f.set {
			return 0, fail(f.name, "is not used by recurring terms; the charge's billing period sets the frequency")
		}
	}

	cadence := lo.FromPtr(in.InvoiceCadence)
	if cadence != types.InvoiceCadenceAdvance && cadence != types.InvoiceCadenceArrear {
		return 0, fail("invoice_cadence", "must be ADVANCE or ARREAR")
	}

	if in.Split != nil && in.ValueType != types.BillingTermValueRemainder {
		return 0, fail("split", "is only used by remainder terms")
	}
	if lo.FromPtrOr(in.Split, types.BillingTermSplitEven) != types.BillingTermSplitEven {
		return 0, fail("split", "only even is supported for charges")
	}

	start := lo.FromPtrOr(in.StartDate, *req.TermStart)
	end := lo.FromPtrOr(in.EndDate, req.TermEnd)
	if start.Before(*req.TermStart) || end.After(req.TermEnd) || !end.After(start) {
		return 0, fail("start_date", "start_date and end_date must fall within the contract term, start_date first")
	}

	period, count := charge.BillingPeriod, max(charge.BillingPeriodCount, 1)
	first, ok, err := periodsTo(req, start, period, count)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, fail("start_date", "must be a whole number of the charge's billing periods after the term start")
	}

	last, ok, err := periodsTo(req, end, period, count)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, fail("end_date", "must be a whole number of the charge's billing periods after the term start")
	}

	item.Price.BillingPeriod = period
	item.Price.BillingPeriodCount = count
	item.Price.InvoiceCadence = cadence
	item.StartDate = lo.ToPtr(start)
	item.EndDate = lo.ToPtr(end)
	return last - first, nil
}

// subscriptionCadence is the shortest price frequency, which every other must be a multiple of; monthly when all
// prices are one-time.
func subscriptionCadence(items []dto.CreateSubscriptionLineItemRequest) (types.BillingPeriod, int, error) {
	var shortest *dto.SubscriptionPriceCreateRequest
	for _, item := range items {
		price := item.Price
		if price.BillingPeriod == types.BILLING_PERIOD_ONETIME {
			continue
		}
		if shortest == nil || types.IsLongerCadence(shortest.BillingPeriod, shortest.BillingPeriodCount, price.BillingPeriod, price.BillingPeriodCount) {
			shortest = price
		}
	}
	if shortest == nil {
		return types.BILLING_PERIOD_MONTHLY, 1, nil
	}

	for _, item := range items {
		price := item.Price
		if price.BillingPeriod == types.BILLING_PERIOD_ONETIME {
			continue
		}
		if !types.IsCadenceCompatible(price.BillingPeriod, price.BillingPeriodCount, shortest.BillingPeriod, shortest.BillingPeriodCount) {
			return "", 0, ierr.Validationf("charges: a %s x%d charge does not bill on a multiple of the shortest, %s x%d",
				price.BillingPeriod, price.BillingPeriodCount, shortest.BillingPeriod, shortest.BillingPeriodCount)
		}
	}
	return shortest.BillingPeriod, shortest.BillingPeriodCount, nil
}
