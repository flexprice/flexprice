package marketplace

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	servicecontrol "google.golang.org/api/servicecontrol/v1"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/entityintegrationmapping"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/usagerecord"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/integration/awsmarketplace"
	"github.com/flexprice/flexprice/internal/integration/azuremarketplace"
	"github.com/flexprice/flexprice/internal/integration/gcpmarketplace"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/security"
	temporalModels "github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
)

type fakeAWSClient struct {
	assumeRoleErr error
	meterResult   *awsmarketplace.BatchMeterUsageResult
	meterErr      error
	meterFn       func(awsmarketplace.UsageRecordInput) (*awsmarketplace.BatchMeterUsageResult, error)
}

func (f *fakeAWSClient) AssumeRole(context.Context, string, string, time.Duration) (awssdk.Credentials, error) {
	return awssdk.Credentials{}, f.assumeRoleErr
}

func (f *fakeAWSClient) BatchMeterUsage(_ context.Context, _ awssdk.Credentials, _ string, input awsmarketplace.UsageRecordInput) (*awsmarketplace.BatchMeterUsageResult, error) {
	if f.meterFn != nil {
		return f.meterFn(input)
	}
	return f.meterResult, f.meterErr
}

type fakeGCPClient struct {
	wifErr       error
	reportResult *gcpmarketplace.ReportResult
	reportErr    error
}

func (f *fakeGCPClient) WifSession(context.Context, string) (*servicecontrol.Service, error) {
	if f.wifErr != nil {
		return nil, f.wifErr
	}
	return &servicecontrol.Service{}, nil
}

func (f *fakeGCPClient) Report(context.Context, *servicecontrol.Service, gcpmarketplace.UsageReportInput) (*gcpmarketplace.ReportResult, error) {
	return f.reportResult, f.reportErr
}

type fakeAzureClient struct {
	tokenErr  error
	reportErr error
}

func (f *fakeAzureClient) GetToken(context.Context, string, string, string) (azuremarketplace.Token, error) {
	return azuremarketplace.Token{}, f.tokenErr
}

func (f *fakeAzureClient) ReportUsageEvent(context.Context, azuremarketplace.Token, azuremarketplace.UsageEventInput) (*azuremarketplace.UsageEventResult, error) {
	if f.reportErr != nil {
		return nil, f.reportErr
	}
	return &azuremarketplace.UsageEventResult{UsageEventID: "evt_1"}, nil
}

// webhookFixture is one tenant with a single subscription mapped to provider through conn.
type webhookFixture struct {
	ctx          context.Context
	reporter     *MarketplaceReporter
	publisher    *testutil.InMemoryWebhookPublisher
	conn         *connection.Connection
	rec          *usagerecord.UsageRecord
	connStore    *testutil.InMemoryConnectionStore
	mappingStore entityintegrationmapping.Repository
	subStore     *testutil.InMemorySubscriptionStore
}

func newWebhookFixture(t *testing.T, provider types.SecretProvider, aws awsmarketplace.Client, gcp gcpmarketplace.Client, azure azuremarketplace.Client) *webhookFixture {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_mkt"), "env_mkt")

	cfg := &config.Configuration{}
	cfg.Secrets.EncryptionKey = testutil.NewEncryptionKey()
	encryption, err := security.NewEncryptionService(cfg, logger.NewNoopLogger())
	require.NoError(t, err)
	encrypted := func(plain string) string {
		value, err := encryption.Encrypt(plain)
		require.NoError(t, err)
		return value
	}

	conn := &connection.Connection{
		ID:           "conn_mkt",
		Name:         "marketplace",
		ProviderType: provider,
		EncryptedSecretData: types.ConnectionMetadata{
			AWSMarketplace:   &types.AWSMarketplaceConnectionSecrets{RoleArn: encrypted("arn"), ExternalID: encrypted("ext")},
			GCPMarketplace:   &types.GCPMarketplaceConnectionSecrets{CredentialsJSON: encrypted("{}")},
			AzureMarketplace: &types.AzureMarketplaceConnectionSecrets{TenantID: encrypted("t"), ClientID: encrypted("c"), ClientSecret: encrypted("s")},
		},
		SyncConfig: &types.SyncConfig{AWSMarketplace: &types.AWSMarketplaceSyncConfig{Region: "us-east-1"}},
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}

	mappingStore := testutil.NewInMemoryEntityIntegrationMappingStore()
	planMetadata := map[string]interface{}{"dimension": "usage_cents", "metric_name": "svc/usage", "concurrent_agreements": true}
	for _, m := range []struct {
		entityType types.IntegrationEntityType
		entityID   string
		providerID string
		metadata   map[string]interface{}
	}{
		{types.IntegrationEntityTypeSubscription, "subs_1", "agreement_1", nil},
		{types.IntegrationEntityTypeCustomer, "cust_1", "aws_account_1", nil},
		{types.IntegrationEntityTypePlan, "plan_1", "product_1", planMetadata},
	} {
		require.NoError(t, mappingStore.Create(ctx, &entityintegrationmapping.EntityIntegrationMapping{
			ID:               "eim_" + m.entityID,
			EntityType:       m.entityType,
			EntityID:         m.entityID,
			ProviderType:     string(provider),
			ProviderEntityID: m.providerID,
			Metadata:         m.metadata,
			ConnectionID:     lo.ToPtr(conn.ID),
			EnvironmentID:    "env_mkt",
			BaseModel:        types.GetDefaultBaseModel(ctx),
		}))
	}

	subStore := testutil.NewInMemorySubscriptionStore()
	require.NoError(t, subStore.Create(ctx, &subscription.Subscription{
		ID: "subs_1", CustomerID: "cust_1", PlanID: "plan_1", EnvironmentID: "env_mkt", BaseModel: types.GetDefaultBaseModel(ctx),
	}))

	connStore := testutil.NewInMemoryConnectionStore()
	require.NoError(t, connStore.Create(ctx, conn))

	publisher := testutil.NewInMemoryWebhookPublisher()
	return &webhookFixture{
		connStore:    connStore,
		mappingStore: mappingStore,
		subStore:     subStore,
		ctx:          ctx,
		reporter: &MarketplaceReporter{
			entityIntegrationMappingRepo: mappingStore,
			encryptionService:            encryption,
			marketplaceService:           service.NewMarketplaceService(service.ServiceParams{WebhookPublisher: publisher, Logger: logger.NewNoopLogger()}),
			awsClient:                    aws,
			gcpClient:                    gcp,
			azureClient:                  azure,
			logger:                       logger.NewNoopLogger(),
		},
		publisher: publisher,
		conn:      conn,
		rec: &usagerecord.UsageRecord{
			ID: "ur_1", SubscriptionID: "subs_1", CustomerID: "cust_1", PlanID: "plan_1",
			Amount: decimal.NewFromFloat(12.34), Currency: "usd",
			PeriodStart:        time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC),
			PeriodEnd:          time.Date(2026, 12, 15, 6, 0, 0, 0, time.UTC),
			ReportingTimestamp: time.Date(2026, 12, 15, 6, 0, 0, 0, time.UTC),
		},
	}
}

func decodeMarketplaceEvent(t *testing.T, event *types.WebhookEvent) webhookDto.InternalMarketplaceEvent {
	var internal webhookDto.InternalMarketplaceEvent
	require.NoError(t, json.Unmarshal(event.Payload, &internal))
	return internal
}

func TestReportRecordPublishesUsageReportOutcome(t *testing.T) {
	azure409 := ierr.NewError(`status 409: {"code":"Conflict","message":"This usage event already exist."}`).Mark(ierr.ErrHTTPClient)

	tests := []struct {
		name          string
		provider      types.SecretProvider
		aws           *fakeAWSClient
		gcp           *fakeGCPClient
		azure         *fakeAzureClient
		unmappedPlan  bool
		markSyncFails bool
		wantEvent     types.WebhookEventName
		wantReason    types.MarketplaceFailureReason
		wantCode      string
	}{
		{
			name:      "aws accepted publishes succeeded",
			provider:  types.SecretProviderAWSMarketplace,
			aws:       &fakeAWSClient{meterResult: &awsmarketplace.BatchMeterUsageResult{Status: awsmarketplace.StatusSuccess, MeteringRecordID: "mr_1"}},
			wantEvent: types.WebhookEventMarketplaceUsageReportSucceeded,
		},
		{
			name:          "aws acceptance without a saved receipt publishes nothing",
			provider:      types.SecretProviderAWSMarketplace,
			aws:           &fakeAWSClient{meterResult: &awsmarketplace.BatchMeterUsageResult{Status: awsmarketplace.StatusSuccess, MeteringRecordID: "mr_1"}},
			markSyncFails: true,
		},
		{
			name:      "gcp accepted publishes succeeded",
			provider:  types.SecretProviderGCPMarketplace,
			gcp:       &fakeGCPClient{reportResult: &gcpmarketplace.ReportResult{Accepted: true, OperationID: "op_1"}},
			wantEvent: types.WebhookEventMarketplaceUsageReportSucceeded,
		},
		{
			name:      "azure accepted publishes succeeded",
			provider:  types.SecretProviderAzureMarketplace,
			azure:     &fakeAzureClient{},
			wantEvent: types.WebhookEventMarketplaceUsageReportSucceeded,
		},
		{
			name:       "aws customer not subscribed names the aws status",
			provider:   types.SecretProviderAWSMarketplace,
			aws:        &fakeAWSClient{meterResult: &awsmarketplace.BatchMeterUsageResult{Status: awsmarketplace.StatusCustomerNotSubscribed}},
			wantEvent:  types.WebhookEventMarketplaceUsageReportFailed,
			wantReason: types.MarketplaceFailureReasonProviderError,
			wantCode:   awsmarketplace.StatusCustomerNotSubscribed,
		},
		{
			name:       "aws call error keeps the raw SDK error out of the webhook",
			provider:   types.SecretProviderAWSMarketplace,
			aws:        &fakeAWSClient{meterErr: ierr.NewError("ThrottlingException: rate exceeded").Mark(ierr.ErrHTTPClient)},
			wantEvent:  types.WebhookEventMarketplaceUsageReportFailed,
			wantReason: types.MarketplaceFailureReasonProviderError,
		},
		{
			name:       "gcp rejection names the reportErrors code",
			provider:   types.SecretProviderGCPMarketplace,
			gcp:        &fakeGCPClient{reportResult: &gcpmarketplace.ReportResult{ErrorCode: 5, ErrorMessage: "consumer not found"}},
			wantEvent:  types.WebhookEventMarketplaceUsageReportFailed,
			wantReason: types.MarketplaceFailureReasonProviderError,
			wantCode:   "5",
		},
		{
			name:       "gcp call error keeps the raw SDK error out of the webhook",
			provider:   types.SecretProviderGCPMarketplace,
			gcp:        &fakeGCPClient{reportErr: ierr.NewError("dial failed at internal host").Mark(ierr.ErrHTTPClient)},
			wantEvent:  types.WebhookEventMarketplaceUsageReportFailed,
			wantReason: types.MarketplaceFailureReasonProviderError,
		},
		{
			name:         "gcp missing plan mapping omits message and sets missing_mapping reason",
			provider:     types.SecretProviderGCPMarketplace,
			gcp:          &fakeGCPClient{},
			unmappedPlan: true,
			wantEvent:    types.WebhookEventMarketplaceUsageReportFailed,
			wantReason:   types.MarketplaceFailureReasonMissingMapping,
		},
		{
			name:       "azure rejection keeps the response body out of the webhook",
			provider:   types.SecretProviderAzureMarketplace,
			azure:      &fakeAzureClient{reportErr: azure409},
			wantEvent:  types.WebhookEventMarketplaceUsageReportFailed,
			wantReason: types.MarketplaceFailureReasonProviderError,
		},
		{
			name:     "azure zero quantity skip publishes nothing",
			provider: types.SecretProviderAzureMarketplace,
			azure:    &fakeAzureClient{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newWebhookFixture(t, tt.provider, tt.aws, tt.gcp, tt.azure)
			if tt.unmappedPlan {
				f.rec.PlanID = "plan_unmapped"
			}
			if tt.wantEvent == "" && !tt.markSyncFails {
				f.rec.Amount = decimal.Zero
			}
			usageStore := testutil.NewInMemoryUsageRecordStore()
			f.rec.EnvironmentID = "env_mkt"
			f.rec.BaseModel = types.GetDefaultBaseModel(f.ctx)
			if !tt.markSyncFails {
				require.NoError(t, usageStore.Create(f.ctx, f.rec))
			}

			marketplaceConn, err := f.reporter.prepareMarketplaceConnection(f.ctx, f.conn)
			require.NoError(t, err)
			report := &ReportActivities{
				reporter:        f.reporter,
				usageRecordRepo: usageStore,
				logger:          logger.NewNoopLogger(),
			}
			report.reportRecord(f.ctx, f.rec, []*marketplaceConnection{marketplaceConn}, &temporalModels.MarketplaceUsageReportWorkflowResult{})

			events := f.publisher.Events()
			if tt.wantEvent == "" {
				assert.Empty(t, events)
				return
			}
			require.Len(t, events, 1)
			assert.Equal(t, tt.wantEvent, events[0].EventName)
			assert.Equal(t, "subs_1", events[0].EntityID)

			internal := decodeMarketplaceEvent(t, events[0])
			assert.Equal(t, tt.provider, internal.Marketplace)
			assert.Equal(t, "conn_mkt", internal.ConnectionID)
			assert.Equal(t, "subs_1", internal.SubscriptionID)
			assert.Equal(t, "agreement_1", internal.AgreementID)
			assert.Equal(t, "ur_1", internal.UsageRecord.ID)
			if tt.wantEvent == types.WebhookEventMarketplaceUsageReportSucceeded {
				assert.Nil(t, internal.Error)
				assert.True(t, internal.UsageRecord.Synced)
				assert.Contains(t, internal.UsageRecord.Syncs, string(tt.provider))
				return
			}
			assert.False(t, internal.UsageRecord.Synced)
			require.NotNil(t, internal.Error)
			assert.Equal(t, tt.wantReason, internal.Error.Reason)
			report.reportRecord(f.ctx, f.rec, []*marketplaceConnection{marketplaceConn}, &temporalModels.MarketplaceUsageReportWorkflowResult{})
			retried := f.publisher.Events()
			require.Len(t, retried, 2)
			assert.Equal(t, events[0].ID, retried[1].ID)
			assert.Equal(t, tt.wantCode, internal.Error.ProviderErrorCode)
		})
	}
}

func TestReportRecord_MultiMarketplaceOutcomes(t *testing.T) {
	tests := []struct {
		name        string
		initialSync map[string]types.UsageRecordSyncEntry
		gcpResult   *gcpmarketplace.ReportResult
		wantSynced  bool
		wantEvents  []struct {
			eventName   types.WebhookEventName
			marketplace types.SecretProvider
			connID      string
			agreementID string
			wantCode    string
		}
	}{
		{
			name:       "aws accepted and gcp failed emits one succeeded and one failed",
			gcpResult:  &gcpmarketplace.ReportResult{ErrorCode: 5, ErrorMessage: "consumer not found"},
			wantSynced: false,
			wantEvents: []struct {
				eventName   types.WebhookEventName
				marketplace types.SecretProvider
				connID      string
				agreementID string
				wantCode    string
			}{
				{types.WebhookEventMarketplaceUsageReportSucceeded, types.SecretProviderAWSMarketplace, "conn_aws", "arn_1", ""},
				{types.WebhookEventMarketplaceUsageReportFailed, types.SecretProviderGCPMarketplace, "conn_gcp", "consumer_1", "5"},
			},
		},
		{
			name: "already-synced aws is not re-emitted when gcp succeeds on retry",
			initialSync: map[string]types.UsageRecordSyncEntry{
				string(types.SecretProviderAWSMarketplace): {
					AgreementID: "arn_1", ReportingID: "mr_prev", SyncedAt: time.Date(2026, 12, 15, 6, 1, 0, 0, time.UTC), ConnectionID: "conn_aws",
				},
			},
			gcpResult:  &gcpmarketplace.ReportResult{Accepted: true, OperationID: "op_1"},
			wantSynced: true,
			wantEvents: []struct {
				eventName   types.WebhookEventName
				marketplace types.SecretProvider
				connID      string
				agreementID string
				wantCode    string
			}{
				{types.WebhookEventMarketplaceUsageReportSucceeded, types.SecretProviderGCPMarketplace, "conn_gcp", "consumer_1", ""},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			aws := &fakeAWSClient{meterResult: &awsmarketplace.BatchMeterUsageResult{Status: awsmarketplace.StatusSuccess, MeteringRecordID: "mr_1"}}
			gcp := &fakeGCPClient{reportResult: tt.gcpResult}
			f := newWebhookFixture(t, types.SecretProviderAWSMarketplace, aws, gcp, nil)

			usageStore := testutil.NewInMemoryUsageRecordStore()
			f.rec.EnvironmentID = "env_mkt"
			f.rec.Syncs = tt.initialSync
			f.rec.BaseModel = types.GetDefaultBaseModel(f.ctx)
			require.NoError(t, usageStore.Create(f.ctx, f.rec))

			awsConn := &marketplaceConnection{
				conn: &connection.Connection{ID: "conn_aws", ProviderType: types.SecretProviderAWSMarketplace},
				awsMappings: &awsConnectionMappings{
					licenseArnBySubscription: map[string]string{"subs_1": "arn_1"},
					awsAccountByCustomer:     map[string]string{"cust_1": "aws_account_1"},
					plan:                     map[string]awsPlanMapping{"plan_1": {dimension: "usage_cents", concurrentAgreements: true}},
				},
			}
			gcpConn := &marketplaceConnection{
				conn:   &connection.Connection{ID: "conn_gcp", ProviderType: types.SecretProviderGCPMarketplace},
				gcpSvc: &servicecontrol.Service{},
				gcpMappings: &gcpConnectionMappings{
					usageReportingIDBySubscription: map[string]string{"subs_1": "consumer_1"},
					plan: map[string]gcpPlanMapping{
						"plan_1": {serviceName: "svc.googleapis.com", metricName: "svc/usage", metricValueType: types.GCPMetricValueTypeInt64},
					},
				},
			}

			report := &ReportActivities{reporter: f.reporter, usageRecordRepo: usageStore, logger: logger.NewNoopLogger()}
			report.reportRecord(f.ctx, f.rec, []*marketplaceConnection{awsConn, gcpConn}, &temporalModels.MarketplaceUsageReportWorkflowResult{})

			events := f.publisher.Events()
			require.Len(t, events, len(tt.wantEvents))
			for i, want := range tt.wantEvents {
				assert.Equal(t, want.eventName, events[i].EventName)
				internal := decodeMarketplaceEvent(t, events[i])
				assert.Equal(t, want.marketplace, internal.Marketplace)
				assert.Equal(t, want.connID, internal.ConnectionID)
				assert.Equal(t, want.agreementID, internal.AgreementID)
				assert.Equal(t, tt.wantSynced, internal.UsageRecord.Synced)
				if want.eventName == types.WebhookEventMarketplaceUsageReportSucceeded {
					assert.Nil(t, internal.Error)
					continue
				}
				require.NotNil(t, internal.Error)
				assert.Equal(t, types.MarketplaceFailureReasonProviderError, internal.Error.Reason)
				assert.Equal(t, want.wantCode, internal.Error.ProviderErrorCode)
			}
		})
	}
}

func TestPrepareConnectionPublishesAuthFailed(t *testing.T) {
	entraExpired := ierr.NewError(`status 401: {"error":"invalid_client","error_description":"AADSTS7000222: The provided client secret keys are expired."}`).Mark(ierr.ErrValidation)
	transportTimeout := ierr.NewError("context deadline exceeded").Mark(ierr.ErrHTTPClient)
	platformMissing := ierr.NewError("aws marketplace credentials are not configured").Mark(ierr.ErrSystem)

	tests := []struct {
		name        string
		provider    types.SecretProvider
		aws         *fakeAWSClient
		gcp         *fakeGCPClient
		azure       *fakeAzureClient
		wantPublish bool
	}{
		{
			name:        "expired azure secret is the tenant's to fix",
			provider:    types.SecretProviderAzureMarketplace,
			azure:       &fakeAzureClient{tokenErr: entraExpired},
			wantPublish: true,
		},
		{
			name:        "tenant role that cannot be assumed",
			provider:    types.SecretProviderAWSMarketplace,
			aws:         &fakeAWSClient{assumeRoleErr: ierr.NewError("AccessDenied: not authorized").Mark(ierr.ErrValidation)},
			wantPublish: true,
		},
		{
			name:        "tenant gcp wif exchange failure is the tenant's to fix",
			provider:    types.SecretProviderGCPMarketplace,
			gcp:         &fakeGCPClient{wifErr: ierr.NewError("oauth2: invalid_grant").Mark(ierr.ErrValidation)},
			wantPublish: true,
		},
		{
			name:     "transient transport timeout during auth does not publish auth_failed",
			provider: types.SecretProviderAWSMarketplace,
			aws:      &fakeAWSClient{assumeRoleErr: transportTimeout},
		},
		{
			name:     "transient entra 5xx or timeout does not publish auth_failed",
			provider: types.SecretProviderAzureMarketplace,
			azure:    &fakeAzureClient{tokenErr: transportTimeout},
		},
		{
			name:     "flexprice's own missing aws credentials are not sent to the tenant",
			provider: types.SecretProviderAWSMarketplace,
			aws:      &fakeAWSClient{assumeRoleErr: platformMissing},
		},
		{
			name:     "flexprice's own missing gcp platform credentials are not sent to the tenant",
			provider: types.SecretProviderGCPMarketplace,
			gcp:      &fakeGCPClient{wifErr: platformMissing},
		},
		{
			name:     "authenticated connection publishes nothing",
			provider: types.SecretProviderAzureMarketplace,
			azure:    &fakeAzureClient{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newWebhookFixture(t, tt.provider, tt.aws, tt.gcp, tt.azure)

			_, err := f.reporter.prepareMarketplaceConnection(f.ctx, f.conn)
			events := f.publisher.Events()
			if !tt.wantPublish {
				assert.Empty(t, events)
				return
			}
			require.Error(t, err)
			require.Len(t, events, 1)
			assert.Equal(t, types.WebhookEventMarketplaceConnectionAuthFailed, events[0].EventName)
			assert.Empty(t, events[0].EntityType)

			internal := decodeMarketplaceEvent(t, events[0])
			assert.Equal(t, tt.provider, internal.Marketplace)
			assert.Equal(t, "conn_mkt", internal.ConnectionID)
			require.NotNil(t, internal.Error)
			assert.Equal(t, types.MarketplaceFailureReasonAuthFailed, internal.Error.Reason)
			assert.Empty(t, internal.Error.ProviderErrorCode)
			window := internal.Error.OccurredAt.UTC().Truncate(3 * time.Hour).Format(time.RFC3339)
			assert.Equal(t, marketplaceWebhookEventID(string(types.WebhookEventMarketplaceConnectionAuthFailed),
				"tenant_mkt", "env_mkt", "conn_mkt", window), events[0].ID)
		})
	}
}

func TestPublishMarketplaceFlushWebhookActivity(t *testing.T) {
	cancelAt := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	agreements := []temporalModels.MarketplaceFlushAgreement{{
		Marketplace:  types.SecretProviderGCPMarketplace,
		ConnectionID: "conn_mkt",
		AgreementID:  "agreement_1",
	}}
	unreported := []*webhookDto.MarketplaceUsageRecord{
		{ID: "ur_backlog_1", SubscriptionID: "subs_1"},
		{ID: "ur_backlog_2", SubscriptionID: "subs_1"},
	}
	tests := []struct {
		name              string
		result            temporalModels.MarketplaceSubscriptionFinalUsageFlushWorkflowResult
		failureReason     types.MarketplaceFailureReason
		providerErrorCode string
		wantEvent         types.WebhookEventName
		wantAgreements    []temporalModels.MarketplaceFlushAgreement
		wantFailedIDs     []string
	}{
		{
			name:           "flush with nothing left unreported publishes completed",
			result:         temporalModels.MarketplaceSubscriptionFinalUsageFlushWorkflowResult{Agreements: agreements, RecordsSucceeded: 3},
			wantEvent:      types.WebhookEventMarketplaceUsageFlushCompleted,
			wantAgreements: agreements,
		},
		{
			name: "failed flush lists every record still unreported",
			result: temporalModels.MarketplaceSubscriptionFinalUsageFlushWorkflowResult{
				Agreements: agreements, RecordsSucceeded: 1, RecordsFailed: 2, FailedUsageRecords: unreported,
			},
			failureReason:     types.MarketplaceFailureReasonProviderError,
			providerErrorCode: "5",
			wantEvent:         types.WebhookEventMarketplaceUsageFlushFailed,
			wantAgreements:    agreements,
			wantFailedIDs:     []string{"ur_backlog_1", "ur_backlog_2"},
		},
		{
			name: "multi-marketplace flush publishes one webhook per agreement",
			result: temporalModels.MarketplaceSubscriptionFinalUsageFlushWorkflowResult{
				Agreements: []temporalModels.MarketplaceFlushAgreement{
					{Marketplace: types.SecretProviderAWSMarketplace, ConnectionID: "conn_aws", AgreementID: "arn_1"},
					{Marketplace: types.SecretProviderGCPMarketplace, ConnectionID: "conn_gcp", AgreementID: "consumer_1"},
				},
				RecordsFailed:      2,
				FailedUsageRecords: unreported,
			},
			failureReason:     types.MarketplaceFailureReasonProviderError,
			providerErrorCode: "5",
			wantEvent:         types.WebhookEventMarketplaceUsageFlushFailed,
			wantAgreements: []temporalModels.MarketplaceFlushAgreement{
				{Marketplace: types.SecretProviderAWSMarketplace, ConnectionID: "conn_aws", AgreementID: "arn_1"},
				{Marketplace: types.SecretProviderGCPMarketplace, ConnectionID: "conn_gcp", AgreementID: "consumer_1"},
			},
			wantFailedIDs: []string{"ur_backlog_1", "ur_backlog_2"},
		},
		{
			name: "missing connection still publishes marketplace and agreement without message",
			result: temporalModels.MarketplaceSubscriptionFinalUsageFlushWorkflowResult{
				Agreements: []temporalModels.MarketplaceFlushAgreement{{
					Marketplace: types.SecretProviderAWSMarketplace,
					AgreementID: "agreement_1",
				}},
				RecordsFailed:      1,
				FailedUsageRecords: unreported[:1],
			},
			failureReason:  types.MarketplaceFailureReasonConnectionUnavailable,
			wantEvent:      types.WebhookEventMarketplaceUsageFlushFailed,
			wantAgreements: []temporalModels.MarketplaceFlushAgreement{{Marketplace: types.SecretProviderAWSMarketplace, AgreementID: "agreement_1"}},
			wantFailedIDs:  []string{"ur_backlog_1"},
		},
		{
			name:           "flush that failed before resolving an agreement is still reported",
			failureReason:  types.MarketplaceFailureReasonFlushFailed,
			wantEvent:      types.WebhookEventMarketplaceUsageFlushFailed,
			wantAgreements: []temporalModels.MarketplaceFlushAgreement{{}},
		},
		{
			name: "subscription with no marketplace agreement publishes nothing",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newWebhookFixture(t, types.SecretProviderAzureMarketplace, nil, nil, &fakeAzureClient{})
			flush := &FlushActivities{mktplaceReporter: f.reporter, logger: logger.NewNoopLogger()}

			flushInput := temporalModels.MarketplaceFlushWebhookInput{
				TenantID: "tenant_mkt", EnvironmentID: "env_mkt", SubscriptionID: "subs_1", CancelAt: cancelAt,
				WorkflowRunID: "run_1", Result: tt.result, FailureReason: tt.failureReason, ProviderErrorCode: tt.providerErrorCode,
			}
			err := flush.PublishMarketplaceFlushWebhookActivity(context.Background(), flushInput)
			require.NoError(t, err)

			events := f.publisher.Events()
			if tt.wantEvent == "" {
				assert.Empty(t, events)
				return
			}
			require.Len(t, events, len(tt.wantAgreements))

			// Retrying the same workflow run must reuse the exact same event ID per agreement (and
			// for the agreement-less failure event) so system_events and Svix deduplicate it.
			require.NoError(t, flush.PublishMarketplaceFlushWebhookActivity(context.Background(), flushInput))
			allEvents := f.publisher.Events()
			require.Len(t, allEvents, 2*len(tt.wantAgreements))
			seenIDs := map[string]bool{}
			for i, want := range tt.wantAgreements {
				assert.Equal(t, tt.wantEvent, events[i].EventName)
				assert.Equal(t, "tenant_mkt", events[i].TenantID)
				assert.Equal(t, types.SystemEntityTypeSubscription, events[i].EntityType)
				assert.Equal(t, "subs_1", events[i].EntityID)
				assert.LessOrEqual(t, len(events[i].ID), 50)
				assert.Equal(t, events[i].ID, allEvents[len(tt.wantAgreements)+i].ID)
				assert.False(t, seenIDs[events[i].ID], "each agreement in a flush must get a distinct event ID")
				seenIDs[events[i].ID] = true

				internal := decodeMarketplaceEvent(t, events[i])
				assert.Equal(t, want.Marketplace, internal.Marketplace)
				assert.Equal(t, want.ConnectionID, internal.ConnectionID)
				assert.Equal(t, "subs_1", internal.SubscriptionID)
				assert.Equal(t, want.AgreementID, internal.AgreementID)
				require.NotNil(t, internal.CancelAt)
				assert.True(t, cancelAt.Equal(*internal.CancelAt))

				var failedIDs []string
				for _, failed := range internal.FailedUsageRecords {
					failedIDs = append(failedIDs, failed.ID)
				}
				assert.Equal(t, tt.wantFailedIDs, failedIDs)

				if tt.failureReason == "" {
					assert.Nil(t, internal.Error)
					continue
				}
				require.NotNil(t, internal.Error)
				assert.Equal(t, tt.failureReason, internal.Error.Reason)
				assert.Equal(t, tt.providerErrorCode, internal.Error.ProviderErrorCode)
				assert.False(t, internal.Error.OccurredAt.IsZero())
			}
		})
	}
}

func TestFlushActivity_UnreportedBillableRecordsOnFailure(t *testing.T) {
	now := clock.Now().UTC().Truncate(time.Second)
	cancelAt := now.Add(-1 * time.Hour)
	backlog1End := cancelAt.Add(-6 * time.Hour)
	backlog2End := cancelAt.Add(-3 * time.Hour)

	tests := []struct {
		name               string
		dropConnection     bool
		finalAlreadySynced bool
		assumeRoleErr      error
		attempts           int
		acceptOnAttempt    func(attempt int, ts time.Time) bool
		wantFailedIDs      []string
		wantSucceeded      int
		wantNilConnection  bool
		wantFinalRecordID  string
		wantAgreementCount int
		wantReason         types.MarketplaceFailureReason
		wantProviderCode   string
	}{
		{
			name:     "partial success across retries leaves only still-unreported billable records including zero amount",
			attempts: 2,
			acceptOnAttempt: func(attempt int, ts time.Time) bool {
				if attempt == 1 {
					return ts.Equal(backlog1End)
				}
				return ts.Equal(cancelAt.Add(-reportTimestampSafetyMargin))
			},
			wantFailedIDs:      []string{"ur_zero"},
			wantSucceeded:      1,
			wantFinalRecordID:  "ur_final",
			wantAgreementCount: 1,
			wantReason:         types.MarketplaceFailureReasonProviderError,
			wantProviderCode:   awsmarketplace.StatusDuplicateRecord,
		},
		{
			name:               "missing connection records marketplace agreement and every billable record as failed",
			dropConnection:     true,
			attempts:           1,
			wantFailedIDs:      []string{"ur_paid", "ur_zero", "ur_final"},
			wantNilConnection:  true,
			wantFinalRecordID:  "ur_final",
			wantAgreementCount: 1,
			wantReason:         types.MarketplaceFailureReasonConnectionUnavailable,
		},
		{
			name:               "tenant auth rejection classifies flush failure as auth_failed without exposing provider text",
			assumeRoleErr:      ierr.NewError("AccessDenied: not authorized").Mark(ierr.ErrValidation),
			attempts:           1,
			wantFailedIDs:      []string{"ur_paid", "ur_zero", "ur_final"},
			wantFinalRecordID:  "ur_final",
			wantAgreementCount: 1,
			wantReason:         types.MarketplaceFailureReasonAuthFailed,
		},
		{
			name:               "STS transport timeout classifies flush failure as provider_error, not auth_failed",
			assumeRoleErr:      ierr.NewError("context deadline exceeded").Mark(ierr.ErrHTTPClient),
			attempts:           1,
			wantFailedIDs:      []string{"ur_paid", "ur_zero", "ur_final"},
			wantFinalRecordID:  "ur_final",
			wantAgreementCount: 1,
			wantReason:         types.MarketplaceFailureReasonProviderError,
		},
		{
			name:               "flexprice platform ErrSystem classifies flush failure as flush_failed without leaking message",
			assumeRoleErr:      ierr.NewError("aws marketplace credentials are not configured").Mark(ierr.ErrSystem),
			attempts:           1,
			wantFailedIDs:      []string{"ur_paid", "ur_zero", "ur_final"},
			wantFinalRecordID:  "ur_final",
			wantAgreementCount: 1,
			wantReason:         types.MarketplaceFailureReasonFlushFailed,
		},
		{
			name:               "already synced final record is excluded from failed_usage_records on later connection failure",
			dropConnection:     true,
			finalAlreadySynced: true,
			attempts:           1,
			wantFailedIDs:      []string{"ur_paid", "ur_zero"},
			wantNilConnection:  true,
			wantFinalRecordID:  "ur_final",
			wantAgreementCount: 1,
			wantReason:         types.MarketplaceFailureReasonConnectionUnavailable,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			attempt := 0
			aws := &fakeAWSClient{
				assumeRoleErr: tt.assumeRoleErr,
				meterFn: func(in awsmarketplace.UsageRecordInput) (*awsmarketplace.BatchMeterUsageResult, error) {
					if tt.acceptOnAttempt != nil && tt.acceptOnAttempt(attempt, in.Timestamp) {
						return &awsmarketplace.BatchMeterUsageResult{Status: awsmarketplace.StatusSuccess, MeteringRecordID: "mr_ok"}, nil
					}
					return &awsmarketplace.BatchMeterUsageResult{Status: awsmarketplace.StatusDuplicateRecord}, nil
				},
			}
			f := newWebhookFixture(t, types.SecretProviderAWSMarketplace, aws, nil, nil)
			if tt.dropConnection {
				require.NoError(t, f.connStore.Delete(f.ctx, f.conn))
			}

			usageStore := testutil.NewInMemoryUsageRecordStore()
			for _, rec := range []*usagerecord.UsageRecord{
				{ID: "ur_paid", SubscriptionID: "subs_1", CustomerID: "cust_1", PlanID: "plan_1", Amount: decimal.NewFromFloat(10.00), Currency: "usd", PeriodStart: backlog1End.Add(-3 * time.Hour), PeriodEnd: backlog1End},
				{ID: "ur_zero", SubscriptionID: "subs_1", CustomerID: "cust_1", PlanID: "plan_1", Amount: decimal.Zero, Currency: "usd", PeriodStart: backlog2End.Add(-3 * time.Hour), PeriodEnd: backlog2End},
				{ID: "ur_final", SubscriptionID: "subs_1", CustomerID: "cust_1", PlanID: "plan_1", Amount: decimal.NewFromFloat(5.00), Currency: "usd", PeriodStart: backlog2End, PeriodEnd: cancelAt, ReportingTimestamp: cancelAt.Add(-reportTimestampSafetyMargin), Synced: tt.finalAlreadySynced},
			} {
				rec.EnvironmentID = "env_mkt"
				rec.BaseModel = types.GetDefaultBaseModel(f.ctx)
				require.NoError(t, usageStore.Create(f.ctx, rec))
			}

			flush := &FlushActivities{
				connectionRepo:               f.connStore,
				entityIntegrationMappingRepo: f.mappingStore,
				subscriptionRepo:             f.subStore,
				usageRecordRepo:              usageStore,
				mktplaceReporter:             f.reporter,
				logger:                       logger.NewNoopLogger(),
			}
			env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
			env.RegisterActivity(flush.MarketplaceSubscriptionFinalUsageFlushActivity)

			var lastErr error
			for attempt = 1; attempt <= tt.attempts; attempt++ {
				_, lastErr = env.ExecuteActivity(flush.MarketplaceSubscriptionFinalUsageFlushActivity, temporalModels.MarketplaceSubscriptionFinalUsageFlushActivityInput{
					SubscriptionID: "subs_1",
					CancelAt:       cancelAt,
					TenantID:       "tenant_mkt",
					EnvironmentID:  "env_mkt",
				})
				require.Error(t, lastErr)
			}

			var appErr *temporal.ApplicationError
			require.True(t, errors.As(lastErr, &appErr))
			var got temporalModels.MarketplaceSubscriptionFinalUsageFlushWorkflowResult
			var code string
			require.NoError(t, appErr.Details(&got, &code))

			assert.Equal(t, tt.wantFinalRecordID, got.FinalRecordID)
			assert.Equal(t, tt.wantSucceeded, got.RecordsSucceeded)
			assert.Equal(t, len(tt.wantFailedIDs), got.RecordsFailed)
			require.Len(t, got.Agreements, tt.wantAgreementCount)
			assert.Equal(t, types.SecretProviderAWSMarketplace, got.Agreements[0].Marketplace)
			assert.Equal(t, "agreement_1", got.Agreements[0].AgreementID)
			assert.Equal(t, tt.wantNilConnection, got.Agreements[0].ConnectionID == "")
			if tt.assumeRoleErr == nil || !ierr.IsValidation(tt.assumeRoleErr) {
				assert.Empty(t, f.publisher.Events(), "flush activity must not emit per-record, transport, or ErrSystem webhooks")
			}

			var gotFailedIDs []string
			for _, rec := range got.FailedUsageRecords {
				gotFailedIDs = append(gotFailedIDs, rec.ID)
				if rec.ID == "ur_final" {
					assert.True(t, cancelAt.Equal(rec.PeriodEnd), "failed final record keeps stored cancelAt")
				}
			}
			assert.Equal(t, tt.wantFailedIDs, gotFailedIDs)
			assert.Equal(t, string(tt.wantReason), appErr.Type())
			assert.Equal(t, tt.wantProviderCode, code)
			assert.Contains(t, appErr.Message(), "marketplace subscription flush failed")
		})
	}
}

type failingMarketplaceWebhookPublisher struct {
	*testutil.InMemoryWebhookPublisher
}

func (*failingMarketplaceWebhookPublisher) PublishWebhook(_ context.Context, _ *types.WebhookEvent) error {
	return ierr.NewError("publisher unavailable").Mark(ierr.ErrServiceUnavailable)
}

func TestPublishMarketplaceFlushWebhookActivityReturnsPublishError(t *testing.T) {
	f := newWebhookFixture(t, types.SecretProviderAWSMarketplace, &fakeAWSClient{}, nil, nil)
	f.reporter.marketplaceService = service.NewMarketplaceService(service.ServiceParams{
		WebhookPublisher: &failingMarketplaceWebhookPublisher{InMemoryWebhookPublisher: f.publisher},
		Logger:           logger.NewNoopLogger(),
	})
	flush := &FlushActivities{mktplaceReporter: f.reporter, logger: logger.NewNoopLogger()}
	input := temporalModels.MarketplaceFlushWebhookInput{
		TenantID: "tenant_mkt", EnvironmentID: "env_mkt", SubscriptionID: "subs_1", WorkflowRunID: "run_1",
		FailureReason: types.MarketplaceFailureReasonFlushFailed,
	}
	require.ErrorContains(t, flush.PublishMarketplaceFlushWebhookActivity(f.ctx, input), "publisher unavailable")

	input.FailureReason = ""
	input.Result.Agreements = []temporalModels.MarketplaceFlushAgreement{{
		Marketplace: types.SecretProviderAWSMarketplace, ConnectionID: "conn_mkt", AgreementID: "agreement_1",
	}}
	require.ErrorContains(t, flush.PublishMarketplaceFlushWebhookActivity(f.ctx, input), "publisher unavailable")

	f.reporter.marketplaceService = service.NewMarketplaceService(service.ServiceParams{Logger: logger.NewNoopLogger()})
	require.ErrorContains(t, flush.PublishMarketplaceFlushWebhookActivity(f.ctx, input), "publisher is not configured")
}
